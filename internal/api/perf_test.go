package api

import (
	"context"
	"fmt"
	"testing"
	"time"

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
