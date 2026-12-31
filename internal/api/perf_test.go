package api

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"model-hub/internal/queue"
	"model-hub/internal/store"
)

// Deleting a job checks every column that points at it. One without an index
// makes the clean-up scan a whole table per deleted job.
func TestEveryForeignKeyToJobsHasAnIndex(t *testing.T) {
	e := setup(t)
	var missing string
	err := e.st.QueryRowForTests(context.Background(), `SELECT COALESCE(string_agg(c.conname, ', '), '')
		FROM pg_constraint c
		WHERE c.contype = 'f' AND c.confrelid = 'jobs'::regclass AND NOT EXISTS (
			SELECT 1 FROM pg_index i WHERE i.indrelid = c.conrelid AND i.indkey[0] = c.conkey[1])`, nil, &missing)
	if err != nil || missing != "" {
		t.Fatalf("no index for: %s (%v)", missing, err)
	}
}

// What CreateRequest returns is what was stored, and a request it refuses
// leaves nothing behind.
func TestCreateRequestStoresWhatItReturns(t *testing.T) {
	e := setup(t)
	_, w, _ := withQueue(t, e)
	ctx := context.Background()
	at, by := time.Now().Add(time.Hour).Truncate(time.Second), time.Now().Add(2*time.Hour).Truncate(time.Second)
	seal := queue.SealWith(w.Keys)
	got, err := e.st.CreateRequest(ctx, 1, store.NewRequest{Model: "qwen3.5:4b", Endpoint: "chat", Priority: "deadline",
		NotBefore: &at, Deadline: &by, Kind: "sort", Ref: "r"}, []byte(`{}`), seal)
	if err != nil {
		t.Fatal(err)
	}
	want, err := e.st.RequestByID(ctx, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got.App, *got.JobID, got.State, got.CreatedAt.UnixMicro(), got.NotBefore.Unix(), got.Deadline.Unix(), got.Priority) !=
		fmt.Sprint(want.App, *want.JobID, want.State, want.CreatedAt.UnixMicro(), want.NotBefore.Unix(), want.Deadline.Unix(), want.Priority) {
		t.Fatalf("returned %+v\nstored   %+v", got, want)
	}
	for field, n := range map[string]store.NewRequest{
		"kind":     {Model: "m", Endpoint: "chat", Priority: "bulk", Kind: "Not A Kind"},
		"endpoint": {Model: "m", Endpoint: "nope", Priority: "bulk", Kind: "sort"},
	} {
		_, err := e.st.CreateRequest(ctx, 1, n, []byte(`{}`), seal)
		if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
	var jobs int
	if err := e.st.QueryRowForTests(ctx, `SELECT count(*) FROM jobs`, nil, &jobs); err != nil || jobs != 1 {
		t.Fatalf("%d jobs, want 1 (%v)", jobs, err)
	}
}

// The job follows its request through every step.
func TestStartAndFinishMoveTheJobToo(t *testing.T) {
	e := setup(t)
	_, w, _ := withQueue(t, e)
	ctx := context.Background()
	q, err := e.st.CreateRequest(ctx, 1, store.NewRequest{Model: "qwen3.5:4b", Endpoint: "chat", Priority: "bulk", Kind: "sort"},
		[]byte(`{"a":1}`), queue.SealWith(w.Keys))
	if err != nil {
		t.Fatal(err)
	}
	states := func() (r, j string, body bool) {
		t.Helper()
		if err := e.st.QueryRowForTests(ctx, `SELECT r.state, j.state, r.body IS NOT NULL FROM requests r
			JOIN jobs j ON j.id = r.job_id WHERE r.id = $1`, []any{q.ID}, &r, &j, &body); err != nil {
			t.Fatal(err)
		}
		return
	}
	if sealed, err := e.st.StartRequest(ctx, q.ID); err != nil || sealed == "" {
		t.Fatalf("%q, %v", sealed, err)
	}
	if r, j, body := states(); r != "running" || j != "running" || !body {
		t.Fatal(r, j, body)
	}
	if _, err := e.st.StartRequest(ctx, q.ID); !errors.Is(err, store.ErrNotQueued) {
		t.Fatalf("started twice: %v", err)
	}
	res := "sealed"
	if err := e.st.FinishRequest(ctx, q.ID, true, 200, &res, ""); err != nil {
		t.Fatal(err)
	}
	if r, j, body := states(); r != "done" || j != "done" || body {
		t.Fatal(r, j, body)
	}
	if err := e.st.FinishRequest(ctx, q.ID, true, 200, &res, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("finished twice: %v", err)
	}
	// Only its own statement skips the wait for the disk, not the connection's
	// next ones.
	var sync string
	if err := e.st.QueryRowForTests(ctx, `SELECT current_setting('synchronous_commit')`, nil, &sync); err != nil || sync != "on" {
		t.Fatalf("synchronous_commit is %q afterwards (%v)", sync, err)
	}
}

// An app whose only open job is older than the window counts as running, but
// isn't in the list of apps that ran something.
func TestSummaryCountsOlderOpenJobs(t *testing.T) {
	e := setup(t)
	other := e.client("other", "app")
	e.do(other, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "ollama", "state": "running"})
	if err := e.st.ExecForTests(context.Background(), `UPDATE jobs SET created_at = now() - interval '2 days'`); err != nil {
		t.Fatal(err)
	}
	e.do(e.app, "POST", "/api/jobs", map[string]any{"kind": "sort", "provider": "ollama"})
	s := e.summary(e.viewer)
	if s.Counts != (store.Counts{Ran: 1, Running: 1, Queued: 1}) || len(s.ByApp) != 1 || s.ByApp[0].App != "capture" {
		t.Fatalf("%+v %+v", s.Counts, s.ByApp)
	}
}

// A request that finishes just as its app starts to wait answers at once, not
// after the whole wait.
func TestWaitDoesNotMissTheEnd(t *testing.T) {
	e := setup(t)
	_, w, _ := withQueue(t, e)
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { w.Run(ctx); close(stopped) }()
	defer func() { stop(); <-stopped }()
	for i := range 300 {
		_, q := e.do(e.app, "POST", "/api/requests", map[string]any{"model": "qwen3.5:4b", "endpoint": "chat", "body": map[string]any{}})
		start := time.Now()
		code, q := e.do(e.app, "GET", fmt.Sprintf("/api/requests/%v?wait=20", q["id"]), nil)
		if code != 200 || q["state"] != "done" {
			t.Fatalf("%d: %d %v", i, code, q)
		}
		if d := time.Since(start); d > 15*time.Second {
			t.Fatalf("%d: waited %s for a finished request", i, d)
		}
	}
}

// What the hub itself adds to one call: the model server answers at once.
func BenchmarkChat(b *testing.B) {
	e := setup(b)
	_, w, _ := withQueue(b, e)
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { w.Run(ctx); close(stopped) }()
	defer func() { stop(); <-stopped }()
	h := e.srv.Handler()
	body := `{"model":"qwen3.5:4b","messages":[{"role":"user","content":"` + strings.Repeat("word ", 800) + `"}]}`
	b.ReportAllocs()
	for b.Loop() {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+e.app)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 200 {
			b.Fatal(rec.Code, rec.Body)
		}
	}
}
