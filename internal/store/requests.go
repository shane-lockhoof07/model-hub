package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---- requests (the GPU queue)

var ErrNotQueued = errors.New("not_queued")

// Request is a queued model request, without its body and result.
type Request struct {
	ID         int64
	AppID      int64
	App        string
	JobID      *int64
	Model      string
	Endpoint   string
	Priority   string
	NotBefore  *time.Time
	Deadline   *time.Time
	State      string
	Attempts   int
	StatusCode *int
	Error      string
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	FetchedAt  *time.Time
	HasResult  bool
}

const reqCols = `r.id, r.app_id, a.name, r.job_id, r.model, r.endpoint, r.priority, r.not_before, r.deadline,
	r.state, r.attempts, r.status_code, r.error, r.created_at, r.started_at, r.finished_at, r.fetched_at,
	r.result IS NOT NULL`

func scanReq(row interface{ Scan(...any) error }) (Request, error) {
	var q Request
	err := row.Scan(&q.ID, &q.AppID, &q.App, &q.JobID, &q.Model, &q.Endpoint, &q.Priority, &q.NotBefore,
		&q.Deadline, &q.State, &q.Attempts, &q.StatusCode, &q.Error, &q.CreatedAt, &q.StartedAt,
		&q.FinishedAt, &q.FetchedAt, &q.HasResult)
	if errors.Is(err, sql.ErrNoRows) {
		return q, ErrNotFound
	}
	return q, err
}

type NewRequest struct {
	Model     string
	Endpoint  string
	Priority  string
	NotBefore *time.Time
	Deadline  *time.Time
	Kind      string // for the job log
	Ref       string
}

// Seal encrypts a body or result for one request; it is given the request
// id so the ciphertext is bound to its row.
type Seal func(id int64, field string, plaintext []byte) (string, error)

// CreateRequest queues a request and its job-log job, in one statement. The
// id is taken first, because the sealed body is bound to it.
func (s *Store) CreateRequest(ctx context.Context, appID int64, n NewRequest, body []byte, seal Seal) (Request, error) {
	q := Request{AppID: appID, Model: n.Model, Endpoint: n.Endpoint, Priority: n.Priority,
		NotBefore: n.NotBefore, Deadline: n.Deadline, State: "queued"}
	if err := s.db.QueryRowContext(ctx, `SELECT nextval(pg_get_serial_sequence('requests', 'id'))`).Scan(&q.ID); err != nil {
		return Request{}, err
	}
	sealed, err := seal(q.ID, "body", body)
	if err != nil {
		return Request{}, err
	}
	err = s.db.QueryRowContext(ctx, `WITH j AS (
			INSERT INTO jobs (app_id, ref, kind, provider, model, state)
			VALUES ($2, $3, $4, 'ollama', $5, 'queued') RETURNING id)
		INSERT INTO requests (id, app_id, job_id, model, endpoint, priority, not_before, deadline, body)
		SELECT $1, $2, j.id, $5, $6, $7, $8, $9, $10 FROM j
		RETURNING job_id, created_at, (SELECT name FROM apps WHERE id = $2)`,
		q.ID, appID, n.Ref, n.Kind, n.Model, n.Endpoint, n.Priority, n.NotBefore, n.Deadline, sealed).
		Scan(&q.JobID, &q.CreatedAt, &q.App)
	if isCheckViolation(err) {
		if strings.Contains(err.Error(), `relation "jobs"`) {
			return Request{}, fmt.Errorf("%w: kind, ref or model", ErrInvalid)
		}
		return Request{}, fmt.Errorf("%w: model, endpoint or priority", ErrInvalid)
	}
	if err != nil {
		return Request{}, err
	}
	return q, nil
}

func (s *Store) RequestByID(ctx context.Context, id int64) (Request, error) {
	return scanReq(s.db.QueryRowContext(ctx,
		`SELECT `+reqCols+` FROM requests r JOIN apps a ON a.id = r.app_id WHERE r.id = $1`, id))
}

// Queued lists every queued request, oldest first: what the scheduler needs
// to choose one and run it, not every field. The queue reads the whole list
// before each request it runs, so a column here costs a backlog squared.
func (s *Store) Queued(ctx context.Context) ([]Request, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, a.name, r.model, r.endpoint, r.priority, r.not_before,
			r.deadline, r.attempts, r.created_at
		FROM requests r JOIN apps a ON a.id = r.app_id
		WHERE r.state = 'queued' ORDER BY r.created_at, r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		q := Request{State: "queued"}
		if err := rows.Scan(&q.ID, &q.App, &q.Model, &q.Endpoint, &q.Priority, &q.NotBefore,
			&q.Deadline, &q.Attempts, &q.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// QueuedModel is how much is queued for one model.
type QueuedModel struct {
	Model    string
	Waiting  int
	OldestAt time.Time
}

// QueuedByModel counts the queued requests per model, the model with the
// oldest one first.
func (s *Store) QueuedByModel(ctx context.Context) ([]QueuedModel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, count(*), min(created_at) FROM requests
		WHERE state = 'queued' GROUP BY model ORDER BY min(created_at), min(id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueuedModel
	for rows.Next() {
		var m QueuedModel
		if err := rows.Scan(&m.Model, &m.Waiting, &m.OldestAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// noFlush makes the statement it starts commit without waiting for the disk.
// It is only for changes that may be lost if the database itself crashes in
// the next moment, because the row then simply reads as it did before. The
// statement must select FROM no_flush, or Postgres skips it.
const noFlush = `WITH no_flush AS MATERIALIZED (SELECT set_config('synchronous_commit', 'off', true)) `

// StartRequest moves a queued request and its job to running and returns the
// sealed body. ErrNotQueued if it was cancelled meanwhile. After a database
// crash the request may read as queued again, which is what start-up makes of
// a running one anyway.
func (s *Store) StartRequest(ctx context.Context, id int64) (string, error) {
	var body sql.NullString
	err := s.db.QueryRowContext(ctx, noFlush+`, r AS (
			UPDATE requests SET state = 'running', started_at = now(), attempts = attempts + 1
			FROM no_flush WHERE id = $1 AND state = 'queued' RETURNING body, job_id),
		j AS (
			UPDATE jobs SET state = 'running', started_at = COALESCE(started_at, now()), updated_at = now()
			WHERE id = (SELECT job_id FROM r) AND state = 'queued')
		SELECT body FROM r`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotQueued
	}
	return body.String, err
}

// RequeueRequest puts a running request back (the machine went away
// mid-call).
func (s *Store) RequeueRequest(ctx context.Context, id int64) error {
	return exec1(s.db.ExecContext(ctx, `UPDATE requests SET state = 'queued', started_at = NULL
		WHERE id = $1 AND state = 'running'`, id))
}

// FinishRequest records the outcome: done with a sealed result, or failed
// with a short error (and the model server's reply, if there was one). The
// body is dropped either way, and the job-log job follows.
func (s *Store) FinishRequest(ctx context.Context, id int64, ok bool, status int, sealedResult *string, errText string) error {
	state := "done"
	if !ok {
		state = "failed"
		errText = ShortError(errText)
		if errText == "" {
			errText = "failed"
		}
	} else {
		errText = ""
	}
	var st *int
	if status > 0 {
		st = &status
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `WITH r AS (
			UPDATE requests SET state = $2, status_code = $3, result = $4, error = $5, body = NULL, finished_at = now()
			WHERE id = $1 AND state IN ('queued', 'running') RETURNING job_id),
		j AS (
			UPDATE jobs SET state = $2, error = $5, started_at = COALESCE(started_at, now()),
				finished_at = now(), updated_at = now()
			WHERE id = (SELECT job_id FROM r) AND state IN ('queued', 'running'))
		SELECT true FROM r`, id, state, st, sealedResult, errText).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// CancelRequest withdraws one of the app's queued requests. Its job leaves
// the log: it never ran, so it is neither done nor a failure to rerun.
func (s *Store) CancelRequest(ctx context.Context, appID, id int64) error {
	q, err := s.RequestByID(ctx, id)
	if err != nil || q.AppID != appID {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE requests SET state = 'canceled', body = NULL, error = 'canceled',
		finished_at = now() WHERE id = $1 AND state = 'queued'`, id)
	if err := exec1(res, err); err != nil {
		return ErrNotQueued
	}
	if q.JobID != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = $1 AND state = 'queued'`, *q.JobID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TakeResult returns a finished request's sealed result and marks it
// fetched; it is deleted a few minutes later (a retried fetch still works).
// If a database crash loses the mark, the result goes after 24 h instead.
func (s *Store) TakeResult(ctx context.Context, id int64) (string, error) {
	var res sql.NullString
	err := s.db.QueryRowContext(ctx, noFlush+`UPDATE requests SET fetched_at = COALESCE(fetched_at, now())
		FROM no_flush WHERE id = $1 AND state IN ('done', 'failed') RETURNING result`, id).Scan(&res)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return res.String, err
}

// ResumeRequests runs at start-up: anything left running by a crash goes
// back to the queue.
func (s *Store) ResumeRequests(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE requests SET state = 'queued', started_at = NULL WHERE state = 'running'`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Position is how many queued requests would go before this one in plain
// arrival order: a rough guide, the scheduler groups by model.
func (s *Store) Position(ctx context.Context, id int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE state IN ('queued', 'running')
		AND (created_at, id) < (SELECT created_at, id FROM requests WHERE id = $1)`, id).Scan(&n)
	return n, err
}

// PruneRequests clears results 5 minutes after they were fetched or 24 h
// after they finished, and deletes request rows after a week.
func (s *Store) PruneRequests(ctx context.Context) error {
	for _, q := range []string{
		`UPDATE requests SET result = NULL WHERE result IS NOT NULL
			AND (fetched_at < now() - interval '5 minutes' OR finished_at < now() - interval '24 hours')`,
		`DELETE FROM requests WHERE state IN ('done', 'failed', 'canceled') AND finished_at < now() - interval '7 days'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
