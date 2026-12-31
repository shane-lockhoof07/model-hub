package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// CreateRequest queues a request and its job-log job, in one transaction.
func (s *Store) CreateRequest(ctx context.Context, appID int64, n NewRequest, body []byte, seal Seal) (Request, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, err
	}
	defer tx.Rollback()
	var jobID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO jobs (app_id, ref, kind, provider, model, state)
		VALUES ($1, $2, $3, 'ollama', $4, 'queued') RETURNING id`, appID, n.Ref, n.Kind, n.Model).Scan(&jobID)
	if isCheckViolation(err) {
		return Request{}, fmt.Errorf("%w: kind, ref or model", ErrInvalid)
	}
	if err != nil {
		return Request{}, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO requests (app_id, job_id, model, endpoint, priority, not_before, deadline)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		appID, jobID, n.Model, n.Endpoint, n.Priority, n.NotBefore, n.Deadline).Scan(&id)
	if isCheckViolation(err) {
		return Request{}, fmt.Errorf("%w: model, endpoint or priority", ErrInvalid)
	}
	if err != nil {
		return Request{}, err
	}
	sealed, err := seal(id, "body", body)
	if err != nil {
		return Request{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE requests SET body = $2 WHERE id = $1`, id, sealed); err != nil {
		return Request{}, err
	}
	if err := tx.Commit(); err != nil {
		return Request{}, err
	}
	return s.RequestByID(ctx, id)
}

func (s *Store) RequestByID(ctx context.Context, id int64) (Request, error) {
	return scanReq(s.db.QueryRowContext(ctx,
		`SELECT `+reqCols+` FROM requests r JOIN apps a ON a.id = r.app_id WHERE r.id = $1`, id))
}

// Queued lists every queued request, oldest first.
func (s *Store) Queued(ctx context.Context) ([]Request, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reqCols+` FROM requests r JOIN apps a ON a.id = r.app_id
		WHERE r.state = 'queued' ORDER BY r.created_at, r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		q, err := scanReq(rows)
		if err != nil {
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

// StartRequest moves a queued request to running and returns its sealed
// body. ErrNotQueued if it was cancelled meanwhile.
func (s *Store) StartRequest(ctx context.Context, id int64) (string, error) {
	var body sql.NullString
	var jobID *int64
	err := s.db.QueryRowContext(ctx, `UPDATE requests SET state = 'running', started_at = now(), attempts = attempts + 1
		WHERE id = $1 AND state = 'queued' RETURNING body, job_id`, id).Scan(&body, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotQueued
	}
	if err != nil {
		return "", err
	}
	if jobID != nil {
		if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = 'running', started_at = COALESCE(started_at, now()),
			updated_at = now() WHERE id = $1 AND state = 'queued'`, *jobID); err != nil {
			return "", err
		}
	}
	return body.String, nil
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var jobID *int64
	var st *int
	if status > 0 {
		st = &status
	}
	err = tx.QueryRowContext(ctx, `UPDATE requests SET state = $2, status_code = $3, result = $4, error = $5,
		body = NULL, finished_at = now() WHERE id = $1 AND state IN ('queued', 'running') RETURNING job_id`,
		id, state, st, sealedResult, errText).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if jobID != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = $2, error = $3, started_at = COALESCE(started_at, now()),
			finished_at = now(), updated_at = now() WHERE id = $1 AND state IN ('queued', 'running')`,
			*jobID, state, errText); err != nil {
			return err
		}
	}
	return tx.Commit()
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
func (s *Store) TakeResult(ctx context.Context, id int64) (string, error) {
	var res sql.NullString
	err := s.db.QueryRowContext(ctx, `UPDATE requests SET fetched_at = COALESCE(fetched_at, now())
		WHERE id = $1 AND state IN ('done', 'failed') RETURNING result`, id).Scan(&res)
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
