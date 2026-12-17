package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"model-hub/internal/probe"
	"model-hub/internal/release"
	"model-hub/internal/store"
)

type env struct {
	t      *testing.T
	st     *store.Store
	srv    *Server
	app    string // capture's token
	viewer string // the desk display's
	demo   string
}

func setup(t *testing.T) *env {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := store.ResetForTests(ctx, st); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: st, srv: &Server{Store: st, Demo: NewDemo(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	e.app = e.client("capture", "app")
	e.viewer = e.client("desk", "viewer")
	e.demo = e.client("desk-demo", "demo")
	return e
}

func (e *env) client(name, role string) string {
	tok, hash, hint := NewToken()
	if _, err := e.st.CreateApp(context.Background(), name, role, hash, hint); err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// do sends a request and decodes the JSON reply into a map.
func (e *env) do(token, method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (e *env) summary(token string) Summary {
	e.t.Helper()
	r := httptest.NewRequest("GET", "/api/summary", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		e.t.Fatalf("summary: %d %s", w.Code, w.Body)
	}
	var s Summary
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) job(state string, extra map[string]any) int64 {
	e.t.Helper()
	body := map[string]any{"ref": "capture:1", "kind": "sort", "provider": "ollama", "model": "qwen3.5:4b", "state": "running"}
	for k, v := range extra {
		body[k] = v
	}
	code, out := e.do(e.app, "POST", "/api/jobs", body)
	if code != 201 {
		e.t.Fatalf("create job: %d %v", code, out)
	}
	id := int64(out["id"].(float64))
	if state != "running" {
		upd := map[string]any{"state": state}
		if state == "failed" {
			upd["error"] = "model timeout"
		}
		if code, out := e.do(e.app, "PATCH", path("/api/jobs/%d", id), upd); code != 200 {
			e.t.Fatalf("update: %d %v", code, out)
		}
	}
	return id
}

func path(f string, id int64) string { return fmt.Sprintf(f, id) }

func TestAuthAndRoles(t *testing.T) {
	e := setup(t)
	if code, _ := e.do("", "GET", "/api/summary", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := e.do("mh_nonsense", "GET", "/api/summary", nil); code != 401 {
		t.Fatalf("junk token: %d", code)
	}
	if code, _ := e.do(e.viewer, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "ollama"}); code != 403 {
		t.Fatalf("viewer creating a job: %d", code)
	}
	if code, _ := e.do(e.app, "POST", "/api/jobs/1/rerun", map[string]any{"where": "local"}); code != 403 {
		t.Fatalf("app asking for a rerun: %d", code)
	}
	if err := e.st.RevokeApp(context.Background(), "desk"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do(e.viewer, "GET", "/api/summary", nil); code != 401 {
		t.Fatalf("revoked: %d", code)
	}
}

func TestCountsAndLists(t *testing.T) {
	e := setup(t)
	e.job("done", nil)
	e.job("done", nil)
	failed := e.job("failed", nil)
	running := e.job("running", nil)
	// An old job outside the window counts nowhere but stays unresolved.
	old := e.job("failed", nil)
	e.st.ExecForTests(context.Background(), `UPDATE jobs SET created_at = now() - interval '2 days',
		finished_at = now() - interval '2 days' WHERE id = $1`, old)

	s := e.summary(e.viewer)
	if s.Counts != (store.Counts{Ran: 4, Done: 2, Failed: 1, Running: 1}) {
		t.Fatalf("counts %+v", s.Counts)
	}
	if len(s.ByApp) != 1 || s.ByApp[0] != (store.AppCount{App: "capture", Ran: 4, Failed: 1}) {
		t.Fatalf("by app %+v", s.ByApp)
	}
	if len(s.Running) != 1 || s.Running[0].ID != running {
		t.Fatalf("running %+v", s.Running)
	}
	if len(s.Failed) != 2 || s.Failed[0].ID != failed || s.Failed[1].ID != old || s.Failed[0].Error != "model timeout" {
		t.Fatalf("failed %+v", s.Failed)
	}
	// No heartbeat yet: the app hasn't said it can rerun, nor that Claude is set up.
	if s.Failed[0].CanRerun != (CanRerun{}) {
		t.Fatalf("can rerun %+v", s.Failed[0].CanRerun)
	}
	if len(s.Endpoints) != 1 || s.Endpoints[0].ID != "claude" || s.Endpoints[0].State != "not_configured" {
		t.Fatalf("endpoints %+v", s.Endpoints)
	}
	// An app may read the summary too.
	if code, _ := e.do(e.app, "GET", "/api/summary", nil); code != 200 {
		t.Fatalf("app summary: %d", code)
	}
}

func TestJobTransitions(t *testing.T) {
	e := setup(t)
	id := e.job("done", nil)
	if code, _ := e.do(e.app, "PATCH", path("/api/jobs/%d", id), map[string]any{"state": "running"}); code != 409 {
		t.Fatalf("done -> running: %d", code)
	}
	if code, _ := e.do(e.app, "POST", "/api/jobs", map[string]any{"kind": "Sort!", "provider": "ollama"}); code != 400 {
		t.Fatalf("bad kind: %d", code)
	}
	if code, _ := e.do(e.app, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "openai"}); code != 400 {
		t.Fatalf("bad provider: %d", code)
	}
	if code, _ := e.do(e.app, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "ollama", "text": "x"}); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}
	// Another app can't touch or rerun capture's jobs.
	other := e.client("newspaper", "app")
	if code, _ := e.do(other, "PATCH", path("/api/jobs/%d", id), map[string]any{"state": "failed"}); code != 404 {
		t.Fatalf("other app's job: %d", code)
	}
	if code, _ := e.do(other, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "ollama", "rerun_of": id}); code != 400 {
		t.Fatalf("rerun_of another app's job: %d", code)
	}
}

func TestRerunLifecycle(t *testing.T) {
	e := setup(t)
	failed := e.job("failed", nil)
	rerun := func(where string) (int, map[string]any) {
		return e.do(e.viewer, "POST", path("/api/jobs/%d/rerun", failed), map[string]any{"where": where})
	}
	if code, out := rerun("local"); code != 503 || out["error"] != "reruns_unsupported" {
		t.Fatalf("before heartbeat: %d %v", code, out)
	}
	if code, _ := e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"reruns": true}); code != 200 {
		t.Fatal("heartbeat")
	}
	if code, out := rerun("cloud"); code != 503 || out["error"] != "cloud_not_configured" {
		t.Fatalf("cloud off: %d %v", code, out)
	}
	e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"reruns": true, "cloud": map[string]any{"configured": true, "model": "claude-opus-5-5"}})
	s := e.summary(e.viewer)
	if s.Failed[0].CanRerun != (CanRerun{Local: true, Cloud: true}) || s.Endpoints[0].State != "ready" || s.Endpoints[0].Model != "claude-opus-5-5" {
		t.Fatalf("after heartbeat %+v %+v", s.Failed[0].CanRerun, s.Endpoints)
	}

	code, out := rerun("cloud")
	if code != 202 || out["rerun"].(map[string]any)["state"] != "queued" {
		t.Fatalf("rerun: %d %v", code, out)
	}
	if code, out := rerun("local"); code != 409 || out["error"] != "already_rerunning" {
		t.Fatalf("second tap: %d %v", code, out)
	}
	if r := e.summary(e.viewer).Failed[0].Rerun; r == nil || r.State != "queued" || r.Where != "cloud" {
		t.Fatalf("listed rerun %+v", r)
	}

	// The app picks it up ...
	code, out = e.do(e.app, "POST", "/api/actions/claim", nil)
	acts := out["actions"].([]any)
	if code != 200 || len(acts) != 1 {
		t.Fatalf("claim: %d %v", code, out)
	}
	act := acts[0].(map[string]any)
	if act["kind"] != "rerun" || act["where"] != "cloud" || act["ref"] != "capture:1" || int64(act["job_id"].(float64)) != failed {
		t.Fatalf("action %v", act)
	}
	if _, out := e.do(e.app, "POST", "/api/actions/claim", nil); len(out["actions"].([]any)) != 0 {
		t.Fatal("claimed twice")
	}
	// ... starts the rerun job (listed as running) ...
	again := e.job("running", map[string]any{"provider": "claude", "model": "claude-opus-5-5", "rerun_of": failed})
	actID := int64(act["id"].(float64))
	if code, _ := e.do(e.app, "POST", path("/api/actions/%d/done", actID), map[string]any{"job_id": again}); code != 200 {
		t.Fatal("action done")
	}
	if r := e.summary(e.viewer).Failed[0].Rerun; r == nil || r.State != "running" || r.Where != "cloud" {
		t.Fatalf("running rerun %+v", r)
	}
	// ... and when it succeeds the original is resolved.
	e.do(e.app, "PATCH", path("/api/jobs/%d", again), map[string]any{"state": "done"})
	if s := e.summary(e.viewer); len(s.Failed) != 0 {
		t.Fatalf("still unresolved: %+v", s.Failed)
	}
	if code, out := rerun("local"); code != 409 || out["error"] != "resolved" {
		t.Fatalf("rerun a resolved job: %d %v", code, out)
	}
}

func TestFailedRerunReplacesTheOriginal(t *testing.T) {
	e := setup(t)
	e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"reruns": true})
	first := e.job("failed", nil)
	second := e.job("failed", map[string]any{"rerun_of": first})
	s := e.summary(e.viewer)
	if len(s.Failed) != 1 || s.Failed[0].ID != second {
		t.Fatalf("failed list %+v", s.Failed)
	}
}

func TestRerunTooSoon(t *testing.T) {
	e := setup(t)
	e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"reruns": true})
	failed := e.job("failed", nil)
	e.do(e.viewer, "POST", path("/api/jobs/%d/rerun", failed), map[string]any{"where": "local"})
	_, out := e.do(e.app, "POST", "/api/actions/claim", nil)
	actID := int64(out["actions"].([]any)[0].(map[string]any)["id"].(float64))
	// The app couldn't do it (say the PC is asleep).
	e.do(e.app, "POST", path("/api/actions/%d/done", actID), map[string]any{"error": "PC asleep"})
	code, out := e.do(e.viewer, "POST", path("/api/jobs/%d/rerun", failed), map[string]any{"where": "local"})
	if code != 429 || out["error"] != "too_soon" || out["retry_after_s"].(float64) < 500 {
		t.Fatalf("too soon: %d %v", code, out)
	}
	if ra := e.summary(e.viewer).Failed[0].CanRerun.RetryAfterS; ra < 500 || ra > 600 {
		t.Fatalf("listed retry_after_s %d", ra)
	}
	e.st.ExecForTests(context.Background(), `UPDATE actions SET requested_at = now() - interval '11 minutes'`)
	if code, _ := e.do(e.viewer, "POST", path("/api/jobs/%d/rerun", failed), map[string]any{"where": "local"}); code != 202 {
		t.Fatalf("after the gap: %d", code)
	}
	if code, _ := e.do(e.viewer, "POST", "/api/jobs/999/rerun", map[string]any{"where": "local"}); code != 404 {
		t.Fatalf("unknown job: %d", code)
	}
}

func TestRunNow(t *testing.T) {
	e := setup(t)
	if code, out := e.do(e.viewer, "POST", "/api/run-now", nil); code != 409 || out["error"] != "nothing_waiting" {
		t.Fatalf("empty backlog: %d %v", code, out)
	}
	oldest := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"waiting": 2, "oldest_at": oldest})
	s := e.summary(e.viewer)
	if s.Waiting.Captures != 2 || s.Waiting.OldestAt == nil || !s.Waiting.OldestAt.Equal(oldest) {
		t.Fatalf("waiting %+v", s.Waiting)
	}
	if code, _ := e.do(e.viewer, "POST", "/api/run-now", nil); code != 202 {
		t.Fatalf("run now: %d", code)
	}
	if e.summary(e.viewer).Waiting.RunRequestedAt == nil {
		t.Fatal("run_requested_at not set")
	}
	// A second tap while it's pending is fine, and makes no second action.
	if code, _ := e.do(e.viewer, "POST", "/api/run-now", nil); code != 202 {
		t.Fatalf("second tap: %d", code)
	}
	_, out := e.do(e.app, "POST", "/api/actions/claim", nil)
	if acts := out["actions"].([]any); len(acts) != 1 || acts[0].(map[string]any)["kind"] != "run_now" {
		t.Fatalf("actions %v", out)
	}
}

func TestPruneAbandonsStaleJobs(t *testing.T) {
	e := setup(t)
	id := e.job("running", nil)
	e.st.ExecForTests(context.Background(), `UPDATE jobs SET updated_at = now() - interval '25 hours' WHERE id = $1`, id)
	if err := e.st.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := e.st.JobByID(context.Background(), id)
	if j.State != "failed" || j.Error == "" {
		t.Fatalf("job %+v", j)
	}
}

func TestEndpointFromProbe(t *testing.T) {
	e := setup(t)
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"models":[{"name":"qwen3.5:4b","size_vram":3900000000}]}`)
	}))
	defer ollama.Close()
	e.srv.Ollama = probe.NewOllama(ollama.URL)
	e.srv.Ollama.Check(context.Background())
	s := e.summary(e.viewer)
	pc := s.Endpoints[0]
	if pc.ID != "pc-ollama" || pc.State != "up" || pc.Loaded == nil || len(*pc.Loaded) != 1 || (*pc.Loaded)[0].VRAMGB != 3.9 {
		t.Fatalf("pc %+v", pc)
	}
	ollama.Close()
	if st := e.srv.Ollama.Check(context.Background()); st.State != "down" {
		t.Fatalf("closed server: %+v", st)
	}
	// Nothing loaded is an empty list, not a missing field.
	_, out := e.do(e.viewer, "GET", "/api/summary", nil)
	if l, ok := out["endpoints"].([]any)[0].(map[string]any)["loaded"].([]any); !ok || len(l) != 0 {
		t.Fatalf("loaded when empty: %v", out["endpoints"])
	}
}

func TestWake(t *testing.T) {
	e := setup(t)
	if code, out := e.do(e.viewer, "POST", "/api/wake", nil); code != 503 || out["error"] != "wake_not_configured" {
		t.Fatalf("no waker: %d %v", code, out)
	}
	var up atomic.Bool
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			// Asleep: no answer before the probe gives up.
			time.Sleep(300 * time.Millisecond)
		}
		io.WriteString(w, `{"models":[]}`)
	}))
	defer ollama.Close()
	var sent atomic.Int32
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-token" || r.URL.Path != "/wake" {
			w.WriteHeader(401)
			return
		}
		sent.Add(1)
		w.WriteHeader(202)
	}))
	defer helper.Close()
	o := probe.NewOllama(ollama.URL)
	o.Timeout = 100 * time.Millisecond
	e.srv.Ollama = o
	e.srv.Waker = probe.NewWaker(helper.URL+"/wake", "secret-token", o)

	code, out := e.do(e.viewer, "POST", "/api/wake", nil)
	if code != 202 || out["state"] != "waking" || sent.Load() != 1 {
		t.Fatalf("asleep: %d %v, %d packets", code, out, sent.Load())
	}
	if st := e.summary(e.viewer).Endpoints[0].State; st != "waking" {
		t.Fatalf("summary while waking: %s", st)
	}
	// A second request within the minute sends nothing new.
	if code, _ := e.do(e.app, "POST", "/api/wake", nil); code != 202 || sent.Load() != 1 {
		t.Fatalf("second wake: %d, %d packets", code, sent.Load())
	}
	up.Store(true)
	if code, out := e.do(e.viewer, "POST", "/api/wake", nil); code != 200 || out["state"] != "up" {
		t.Fatalf("awake: %d %v", code, out)
	}
}

func TestSummaryNamesNewRelease(t *testing.T) {
	e := setup(t)
	viewer := e.viewer
	if e.summary(viewer).Release != nil {
		t.Error("a release without anyone to say so")
	}
	e.srv.Release = func() release.Notice { return release.Notice{Version: "v1.0.0", Latest: "v1.1.0"} }
	if r := e.summary(viewer).Release; r == nil || r.Version != "v1.0.0" || r.Latest != "v1.1.0" {
		t.Errorf("%+v", r)
	}
}

func TestDemo(t *testing.T) {
	e := setup(t)
	s := e.summary(e.demo)
	if len(s.Failed) != 4 || s.Waiting.Captures != 3 {
		t.Fatalf("demo %+v", s)
	}
	if code, out := e.do(e.demo, "POST", "/api/jobs/412/rerun", map[string]any{"where": "cloud"}); code != 202 {
		t.Fatalf("demo rerun %d %v", code, out)
	}
	if code, _ := e.do(e.demo, "POST", "/api/jobs/412/rerun", map[string]any{"where": "cloud"}); code != 409 {
		t.Fatal("demo second tap")
	}
	d := e.srv.Demo
	now := time.Now()
	if f := d.Summary(now.Add(6 * time.Second)).Failed[0]; f.Rerun == nil || f.Rerun.State != "running" {
		t.Fatalf("after 6 s %+v", f.Rerun)
	}
	if s := d.Summary(now.Add(21 * time.Second)); len(s.Failed) != 3 {
		t.Fatalf("after 21 s: %d failed", len(s.Failed))
	}
	if code, _ := e.do(e.demo, "POST", "/api/run-now", nil); code != 202 {
		t.Fatal("demo run now")
	}
	if w := d.Summary(time.Now().Add(21 * time.Second)).Waiting; w.Captures != 0 {
		t.Fatalf("backlog after run now %+v", w)
	}
	// Demo clients see none of the real log, and real viewers none of the demo.
	e.job("failed", nil)
	if s := e.summary(e.demo); s.Failed[0].ID == 1 {
		t.Fatal("demo saw a real job")
	}
}

func TestDismiss(t *testing.T) {
	e := setup(t)
	if code, _ := e.do(e.app, "PUT", "/api/heartbeat", map[string]any{"waiting": 0, "reruns": true}); code >= 300 {
		t.Fatalf("heartbeat: %d", code)
	}
	a, b, c, ok := e.job("failed", nil), e.job("failed", nil), e.job("failed", nil), e.job("done", nil)
	if code, _ := e.do(e.viewer, "POST", path("/api/jobs/%d/rerun", c), map[string]any{"where": "local"}); code != 202 {
		t.Fatalf("rerun: %d", code)
	}
	dismiss := func(token string, ids ...int64) (int, any) {
		code, out := e.do(token, "POST", "/api/jobs/dismiss", map[string]any{"ids": ids})
		return code, out["dismissed"]
	}
	if code, _ := dismiss(e.app, a); code != 403 {
		t.Errorf("an app dismissing: %d", code)
	}
	if code, _ := dismiss(e.viewer); code != 400 {
		t.Errorf("no ids: %d", code)
	}
	// The job being rerun stays; one that didn't fail and an unknown id are skipped.
	if code, n := dismiss(e.viewer, a, c, ok, 9999); code != 200 || n != 1.0 {
		t.Fatalf("dismiss: %d %v", code, n)
	}
	s := e.summary(e.viewer)
	if len(s.Failed) != 2 || s.FailedMore != 0 || s.Failed[0].ID != c || s.Failed[1].ID != b {
		t.Fatalf("left: %+v", s.Failed)
	}
	if s.Counts.Failed != 3 {
		t.Errorf("the counts are history and stay: %+v", s.Counts)
	}
	if code, n := dismiss(e.viewer, a); code != 200 || n != 0.0 {
		t.Errorf("again: %d %v", code, n)
	}
	if code, n := dismiss(e.demo, 412); code != 200 || n != 1.0 || len(e.summary(e.demo).Failed) != 3 {
		t.Errorf("demo: %d %v", code, n)
	}
}
