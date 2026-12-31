package api

import (
	"context"
	"testing"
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
