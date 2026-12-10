package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-hub/internal/crypto"
	"model-hub/internal/queue"
)

type call struct{ Path, Model, KeepAlive, Prompt string }

type fakeOllama struct {
	*httptest.Server
	mu    sync.Mutex
	calls []call
	fail  atomic.Int32 // HTTP status to answer with, 0 = OK
}

func newFakeOllama(t *testing.T) *fakeOllama {
	f := &fakeOllama{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		c := call{Path: r.URL.Path}
		c.Model, _ = b["model"].(string)
		switch v := b["keep_alive"].(type) {
		case string:
			c.KeepAlive = v
		case float64:
			c.KeepAlive = "0"
		}
		if msgs, ok := b["messages"].([]any); ok && len(msgs) > 0 {
			c.Prompt, _ = msgs[0].(map[string]any)["content"].(string)
		}
		if stream, _ := b["stream"].(bool); stream {
			t.Errorf("model-hub must not stream from the model server")
		}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		f.mu.Unlock()
		if st := f.fail.Load(); st != 0 {
			w.WriteHeader(int(st))
			io.WriteString(w, `{"error":"model \"x\" not found, try pulling it first"}`)
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"`+c.Model+
				`","choices":[{"index":0,"message":{"role":"assistant","content":"done: `+c.Prompt+`"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`)
			return
		}
		io.WriteString(w, `{"model":"`+c.Model+`","message":{"role":"assistant","content":"reply to `+c.Prompt+`"},"done":true}`)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeOllama) work() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.KeepAlive != "0" {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeOllama) unloads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c.KeepAlive == "0" {
			out = append(out, c.Model)
		}
	}
	return out
}

var denver, _ = time.LoadLocation("America/Denver")

// withQueue gives the env a queue worker on a fake model server, with a
// clock the test controls (2 pm Denver unless moved).
func withQueue(t *testing.T, e *env) (*fakeOllama, *queue.Worker, *time.Time) {
	f := newFakeOllama(t)
	keys, err := crypto.Parse("1:" + crypto.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	fast, big := queue.ParseModels("qwen3.5:4b,qwen3.5:9b,nomic-embed-text", "qwen3.5:35b")
	win, _ := queue.ParseWindow("23:00-06:00")
	w := queue.NewWorker(e.st, keys, queue.Models{Fast: fast, Big: big, Window: win, Loc: denver}, f.URL, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now().In(denver)
	now = time.Date(now.Year(), now.Month(), now.Day(), 14, 0, 0, 0, denver)
	w.Now = func() time.Time { return now }
	e.srv.Queue = w
	return f, w, &now
}

func chat(model, prio, prompt string) map[string]any {
	return map[string]any{"model": model, "endpoint": "chat", "priority": prio, "kind": "sort",
		"body": map[string]any{"messages": []any{map[string]any{"role": "user", "content": prompt}}}}
}

func (e *env) enqueue(body map[string]any) int64 {
	e.t.Helper()
	code, out := e.do(e.app, "POST", "/api/requests", body)
	if code != 202 || out["state"] != "queued" {
		e.t.Fatalf("enqueue: %d %v", code, out)
	}
	return int64(out["id"].(float64))
}

func reqPath(id int64) string { return "/api/requests/" + itoa(id) }
func itoa(n int64) string     { b, _ := json.Marshal(n); return string(b) }

func TestQueueRoundTrip(t *testing.T) {
	e := setup(t)
	if code, out := e.do(e.app, "POST", "/api/requests", chat("qwen3.5:4b", "", "x")); code != 503 || out["error"] != "queue_not_configured" {
		t.Fatalf("queue off: %d %v", code, out)
	}
	f, w, _ := withQueue(t, e)
	id := e.enqueue(chat("qwen3.5:4b", "interactive", "call the dentist"))

	// The body is sealed at rest: the prompt is nowhere in the table.
	var leaked bool
	if err := e.st.QueryRowForTests(context.Background(),
		`SELECT body LIKE '%dentist%' FROM requests WHERE id = $1`, []any{id}, &leaked); err != nil || leaked {
		t.Fatalf("body stored in the clear (%v)", err)
	}
	code, out := e.do(e.app, "GET", reqPath(id), nil)
	if code != 200 || out["state"] != "queued" || out["position"].(float64) != 0 {
		t.Fatalf("queued: %d %v", code, out)
	}
	if !w.Step(context.Background()) {
		t.Fatal("step ran nothing")
	}
	if c := f.work(); len(c) != 1 || c[0].Path != "/api/chat" || c[0].KeepAlive != "30m" || c[0].Model != "qwen3.5:4b" {
		t.Fatalf("model server call: %+v", c)
	}
	code, out = e.do(e.app, "GET", reqPath(id), nil)
	res, _ := out["result"].(map[string]any)
	if code != 200 || out["state"] != "done" || res["message"].(map[string]any)["content"] != "reply to call the dentist" {
		t.Fatalf("done: %d %v", code, out)
	}
	// The job log has the job, done; the body is gone from the table.
	if j := e.summary(e.viewer).Counts; j.Done != 1 {
		t.Fatalf("job log: %+v", j)
	}
	var bodyGone bool
	e.st.QueryRowForTests(context.Background(), `SELECT body IS NULL FROM requests WHERE id = $1`, []any{id}, &bodyGone)
	if !bodyGone {
		t.Fatal("body kept after the run")
	}
	// Another app can't read it.
	other := e.client("newspaper", "app")
	if code, _ := e.do(other, "GET", reqPath(id), nil); code != 404 {
		t.Fatalf("other app: %d", code)
	}
	// A viewer can't queue.
	if code, _ := e.do(e.viewer, "POST", "/api/requests", chat("qwen3.5:4b", "", "x")); code != 403 {
		t.Fatalf("viewer: %d", code)
	}
}

func TestQueueValidation(t *testing.T) {
	e := setup(t)
	withQueue(t, e)
	bad := []map[string]any{
		chat("llama3", "", "x"),
		chat("qwen3.5:4b", "urgent", "x"),
		chat("qwen3.5:4b", "deadline", "x"), // no deadline
		{"model": "qwen3.5:4b", "endpoint": "pull", "body": map[string]any{}},
		{"model": "qwen3.5:4b", "endpoint": "chat", "body": "text"},
		{"model": "qwen3.5:4b", "endpoint": "chat", "body": map[string]any{"model": "qwen3.5:9b"}},
	}
	for i, b := range bad {
		if code, out := e.do(e.app, "POST", "/api/requests", b); code != 400 {
			t.Errorf("case %d: %d %v", i, code, out)
		}
	}
	// "nomic-embed-text" means the :latest tag.
	ok := map[string]any{"model": "nomic-embed-text", "endpoint": "embed", "body": map[string]any{"input": "hi"}}
	if code, out := e.do(e.app, "POST", "/api/requests", ok); code != 202 || out["model"] != "nomic-embed-text:latest" {
		t.Fatalf("embed: %d %v", code, out)
	}
}

func TestQueueGroupsByModel(t *testing.T) {
	e := setup(t)
	f, w, _ := withQueue(t, e)
	e.enqueue(chat("qwen3.5:9b", "bulk", "a"))
	e.enqueue(chat("qwen3.5:4b", "bulk", "b"))
	e.enqueue(chat("qwen3.5:9b", "bulk", "c"))
	for w.Step(context.Background()) {
	}
	var order []string
	for _, c := range f.work() {
		order = append(order, c.Prompt)
	}
	if strings.Join(order, "") != "acb" {
		t.Fatalf("order %v: same-model requests should run together", order)
	}
}

func TestBigModelWaitsForWindow(t *testing.T) {
	e := setup(t)
	f, w, now := withQueue(t, e)
	id := e.enqueue(chat("qwen3.5:35b", "bulk", "deep"))
	if w.Step(context.Background()) {
		t.Fatal("big model ran at 2 pm")
	}
	_, out := e.do(e.app, "GET", reqPath(id), nil)
	if out["held"] != "big_model_window" {
		t.Fatalf("held: %v", out)
	}
	q := e.summary(e.viewer).Queue
	if q == nil || q.Waiting != 1 || q.Models[0].Held != "big_model_window" || q.Models[0].Size != "big" || q.BigWindow.From != "23:00" {
		t.Fatalf("summary queue: %+v", q)
	}
	*now = now.Add(9*time.Hour + 30*time.Minute) // 23:30
	if !w.Step(context.Background()) {
		t.Fatal("big model should run at night")
	}
	if c := f.work(); len(c) != 1 || c[0].KeepAlive != "15m" {
		t.Fatalf("big call: %+v", c)
	}
	// Nothing left for it: it is unloaded straight away.
	w.Step(context.Background())
	if u := f.unloads(); len(u) != 1 || u[0] != "qwen3.5:35b" {
		t.Fatalf("unloads: %v", u)
	}
}

func TestQueueFailuresAndCancel(t *testing.T) {
	e := setup(t)
	f, w, _ := withQueue(t, e)
	f.fail.Store(404)
	id := e.enqueue(chat("qwen3.5:9b", "bulk", "x"))
	w.Step(context.Background())
	_, out := e.do(e.app, "GET", reqPath(id), nil)
	if out["state"] != "failed" || !strings.HasPrefix(out["error"].(string), "404: model") || out["result"] == nil {
		t.Fatalf("failed: %v", out)
	}
	if s := e.summary(e.viewer); s.Counts.Failed != 1 || s.Failed[0].Error == "" {
		t.Fatalf("job log: %+v", s.Counts)
	}
	f.fail.Store(0)

	id = e.enqueue(chat("qwen3.5:9b", "bulk", "y"))
	if code, _ := e.do(e.app, "DELETE", reqPath(id), nil); code != 204 {
		t.Fatalf("cancel: %d", code)
	}
	if code, _ := e.do(e.app, "DELETE", reqPath(id), nil); code != 409 {
		t.Fatalf("second cancel: %d", code)
	}
	if s := e.summary(e.viewer); s.Counts.Failed != 1 || s.Counts.Queued != 0 {
		t.Fatalf("a cancelled request must leave the job log: %+v", s.Counts)
	}
	if w.Step(context.Background()) {
		t.Fatal("a cancelled request ran")
	}

	// The model server goes away: requeued, then failed after 3 tries.
	id = e.enqueue(chat("qwen3.5:9b", "bulk", "z"))
	w.OllamaURL = "http://127.0.0.1:1"
	for i := 0; i < 3; i++ {
		w.Step(context.Background())
	}
	_, out = e.do(e.app, "GET", reqPath(id), nil)
	if out["state"] != "failed" || out["error"] != "model server unreachable" {
		t.Fatalf("unreachable: %v", out)
	}
}

func TestQueueResumesAfterRestart(t *testing.T) {
	e := setup(t)
	_, w, _ := withQueue(t, e)
	id := e.enqueue(chat("qwen3.5:4b", "bulk", "x"))
	if err := e.st.ExecForTests(context.Background(), `UPDATE requests SET state = 'running' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := e.st.ResumeRequests(context.Background()); err != nil || n != 1 {
		t.Fatalf("resume: %d %v", n, err)
	}
	if !w.Step(context.Background()) {
		t.Fatal("resumed request did not run")
	}
}

func TestOpenAICompatible(t *testing.T) {
	e := setup(t)
	_, w, _ := withQueue(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	h := e.srv.Handler()
	send := func(stream bool) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"model": "qwen3.5:9b", "stream": stream,
			"messages": []any{map[string]any{"role": "user", "content": "fix it"}}})
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+e.app)
		r.Header.Set("X-Model-Hub-Kind", "repair")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	rec := send(false)
	var c map[string]any
	json.Unmarshal(rec.Body.Bytes(), &c)
	if rec.Code != 200 || c["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"] != "done: fix it" {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body)
	}
	rec = send(true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `"object":"chat.completion.chunk"`) ||
		!strings.Contains(body, `"delta":{"role":"assistant","content":"done: fix it"}`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream: %d %s", rec.Code, body)
	}
	code, out := e.do(e.app, "GET", "/v1/models", nil)
	if code != 200 || len(out["data"].([]any)) != 4 {
		t.Fatalf("models: %d %v", code, out)
	}
	if by := e.summary(e.viewer).ByApp; len(by) != 1 || by[0].Ran != 2 {
		t.Fatalf("by app: %+v", by)
	}
}
