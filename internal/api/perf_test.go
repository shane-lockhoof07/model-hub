package api

import (
	"context"
	"testing"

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
