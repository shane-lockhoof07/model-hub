// Package store is model-hub's Postgres: clients, the AI job log, and the
// actions viewers ask apps to take.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

var (
	ErrNotFound           = errors.New("not found")
	ErrInvalid            = errors.New("invalid")
	ErrBadTransition      = errors.New("job state can't change that way")
	ErrResolved           = errors.New("resolved")
	ErrAlreadyRerunning   = errors.New("already_rerunning")
	ErrCloudNotConfigured = errors.New("cloud_not_configured")
	ErrRerunsUnsupported  = errors.New("reruns_unsupported")
	ErrNothingWaiting     = errors.New("nothing_waiting")
)

// TooSoonError: a rerun for this job was asked for less than RerunGap ago.
type TooSoonError struct{ RetryAfter time.Duration }

func (e *TooSoonError) Error() string { return "too_soon" }

// RerunGap is the least time between two rerun requests for one job, so a
// screen anyone can tap can't run up a cloud bill.
const RerunGap = 10 * time.Minute

// HeartbeatFresh is how long an app's heartbeat counts (for the backlog and
// "Claude is set up").
const HeartbeatFresh = 10 * time.Minute

type Store struct{ db *sql.DB }

// Open connects and applies any pending migrations.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pq.NewConfig(url)
	if err != nil {
		return nil, err
	}
	// Send a query and its arguments together. Otherwise pq prepares every
	// query first, a round trip more for each.
	cfg.BinaryParameters = true
	conn, err := pq.NewConnectorConfig(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(8)
	// Keep what a burst opened for a while: a new connection costs the
	// database a process and both sides a password hash.
	db.SetMaxIdleConns(8)
	db.SetConnMaxIdleTime(2 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	if err := Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error                   { return s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ---- clients

type App struct {
	ID              int64
	Name            string
	Role            string // app | viewer | demo
	TokenHint       string
	CreatedAt       time.Time
	RevokedAt       *time.Time
	LastSeenAt      *time.Time
	HeartbeatAt     *time.Time
	Waiting         int
	WaitingOldestAt *time.Time
	Reruns          bool
	CloudConfigured bool
	CloudModel      string
}

const appCols = `id, name, role, token_hint, created_at, revoked_at, last_seen_at,
	heartbeat_at, waiting, waiting_oldest_at, reruns, cloud_configured, cloud_model`

func scanApp(row interface{ Scan(...any) error }) (App, error) {
	var a App
	err := row.Scan(&a.ID, &a.Name, &a.Role, &a.TokenHint, &a.CreatedAt, &a.RevokedAt, &a.LastSeenAt,
		&a.HeartbeatAt, &a.Waiting, &a.WaitingOldestAt, &a.Reruns, &a.CloudConfigured, &a.CloudModel)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) CreateApp(ctx context.Context, name, role string, tokenHash []byte, hint string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO apps (name, role, token_hash, token_hint) VALUES ($1, $2, $3, $4) RETURNING id`,
		name, role, tokenHash, hint).Scan(&id)
	return id, err
}

// AppByTokenHash finds an unrevoked client.
func (s *Store) AppByTokenHash(ctx context.Context, hash []byte) (App, error) {
	return scanApp(s.db.QueryRowContext(ctx,
		`SELECT `+appCols+` FROM apps WHERE token_hash = $1 AND revoked_at IS NULL`, hash))
}

func (s *Store) AppByID(ctx context.Context, id int64) (App, error) {
	return scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps WHERE id = $1`, id))
}

func (s *Store) Apps(ctx context.Context) ([]App, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+appCols+` FROM apps ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) RevokeApp(ctx context.Context, name string) error {
	return exec1(s.db.ExecContext(ctx,
		`UPDATE apps SET revoked_at = now() WHERE name = $1 AND revoked_at IS NULL`, name))
}

// Touch records that a client was seen, at most once a minute per client. a is
// the client as just read, so that most calls need no statement at all.
func (s *Store) Touch(ctx context.Context, a App) error {
	if a.LastSeenAt != nil && time.Since(*a.LastSeenAt).Abs() < time.Minute {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET last_seen_at = now()
		WHERE id = $1 AND (last_seen_at IS NULL OR last_seen_at < now() - interval '1 minute')`, a.ID)
	return err
}

type Heartbeat struct {
	Waiting         int
	WaitingOldestAt *time.Time
	Reruns          bool
	CloudConfigured bool
	CloudModel      string
}

func (s *Store) SetHeartbeat(ctx context.Context, appID int64, h Heartbeat) error {
	if h.Waiting < 0 || utf8.RuneCountInString(h.CloudModel) > 100 {
		return ErrInvalid
	}
	return exec1(s.db.ExecContext(ctx, `UPDATE apps SET heartbeat_at = now(), waiting = $2,
		waiting_oldest_at = $3, reruns = $4, cloud_configured = $5, cloud_model = $6
		WHERE id = $1 AND role = 'app'`,
		appID, h.Waiting, h.WaitingOldestAt, h.Reruns, h.CloudConfigured, h.CloudModel))
}

// ---- jobs

type Job struct {
	ID           int64
	AppID        int64
	App          string
	Ref          string
	Kind         string
	Provider     string
	Model        string
	State        string
	Error        string
	RerunOf      *int64
	SupersededBy *int64
	CreatedAt    time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
}

const jobCols = `j.id, j.app_id, a.name, j.ref, j.kind, j.provider, j.model, j.state, j.error,
	j.rerun_of, j.superseded_by, j.created_at, j.started_at, j.finished_at`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	err := row.Scan(&j.ID, &j.AppID, &j.App, &j.Ref, &j.Kind, &j.Provider, &j.Model, &j.State, &j.Error,
		&j.RerunOf, &j.SupersededBy, &j.CreatedAt, &j.StartedAt, &j.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	return j, err
}

func (s *Store) JobByID(ctx context.Context, id int64) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx,
		`SELECT `+jobCols+` FROM jobs j JOIN apps a ON a.id = j.app_id WHERE j.id = $1`, id))
}

type NewJob struct {
	Ref      string
	Kind     string
	Provider string
	Model    string
	State    string // queued | running
	RerunOf  *int64
}

// ShortError trims an error to what the log keeps: one line, 200 runes.
func ShortError(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 200 {
		r := []rune(s)
		s = string(r[:199]) + "…"
	}
	return s
}

func (s *Store) CreateJob(ctx context.Context, appID int64, n NewJob) (int64, error) {
	if n.State == "" {
		n.State = "queued"
	}
	if n.State != "queued" && n.State != "running" {
		return 0, fmt.Errorf("%w: a new job is queued or running", ErrInvalid)
	}
	if n.RerunOf != nil {
		var owner int64
		err := s.db.QueryRowContext(ctx, `SELECT app_id FROM jobs WHERE id = $1`, *n.RerunOf).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != appID) {
			return 0, fmt.Errorf("%w: rerun_of names no job of this app", ErrInvalid)
		}
		if err != nil {
			return 0, err
		}
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO jobs (app_id, ref, kind, provider, model, state, rerun_of, started_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $6 = 'running' THEN now() END) RETURNING id`,
		appID, n.Ref, n.Kind, n.Provider, n.Model, n.State, n.RerunOf).Scan(&id)
	if isCheckViolation(err) {
		return 0, fmt.Errorf("%w: %s", ErrInvalid, "kind, provider, ref or model")
	}
	return id, err
}

type JobUpdate struct {
	State string // running | done | failed
	Error string
	Model string // optional: the model actually used
}

// UpdateJob moves one of the app's jobs on. A finished rerun takes the job
// it retried off the unresolved list.
func (s *Store) UpdateJob(ctx context.Context, appID, id int64, u JobUpdate) error {
	from := map[string][]string{"running": {"queued"}, "done": {"queued", "running"}, "failed": {"queued", "running"}}[u.State]
	if from == nil {
		return fmt.Errorf("%w: state must be running, done or failed", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	var rerunOf *int64
	err = tx.QueryRowContext(ctx, `SELECT state, rerun_of FROM jobs WHERE id = $1 AND app_id = $2 FOR UPDATE`,
		id, appID).Scan(&state, &rerunOf)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	ok := false
	for _, f := range from {
		ok = ok || f == state
	}
	if !ok {
		return ErrBadTransition
	}
	errText := ""
	if u.State == "failed" {
		errText = ShortError(u.Error)
		if errText == "" {
			errText = "failed"
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = $3, error = $4,
		model = CASE WHEN $5 <> '' THEN $5 ELSE model END,
		started_at = COALESCE(started_at, now()),
		finished_at = CASE WHEN $3 IN ('done', 'failed') THEN now() END,
		updated_at = now()
		WHERE id = $1 AND app_id = $2`, id, appID, u.State, errText, ShortError(u.Model)); err != nil {
		return err
	}
	if rerunOf != nil && (u.State == "done" || u.State == "failed") {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET superseded_by = $1, updated_at = now()
			WHERE id = $2 AND superseded_by IS NULL`, id, *rerunOf); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- actions

type Action struct {
	ID          int64
	AppID       int64
	Kind        string
	JobID       *int64
	Target      string
	State       string
	RequestedAt time.Time
}

// RequestRerun asks the job's app to rerun a failed job, locally or in the
// cloud. The checks and the insert share a lock on the job, so two taps at
// once make one request.
func (s *Store) RequestRerun(ctx context.Context, viewerID, jobID int64, target string) (Action, error) {
	if target != "local" && target != "cloud" {
		return Action{}, fmt.Errorf("%w: where must be local or cloud", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Action{}, err
	}
	defer tx.Rollback()
	var appID int64
	var state string
	var superseded *int64
	err = tx.QueryRowContext(ctx, `SELECT app_id, state, superseded_by FROM jobs WHERE id = $1 FOR UPDATE`,
		jobID).Scan(&appID, &state, &superseded)
	if errors.Is(err, sql.ErrNoRows) {
		return Action{}, ErrNotFound
	}
	if err != nil {
		return Action{}, err
	}
	if state != "failed" || superseded != nil {
		return Action{}, ErrResolved
	}
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM actions WHERE job_id = $1 AND state IN ('pending', 'claimed'))
		OR EXISTS (SELECT 1 FROM jobs WHERE rerun_of = $1 AND state IN ('queued', 'running'))`,
		jobID).Scan(&open); err != nil {
		return Action{}, err
	}
	if open {
		return Action{}, ErrAlreadyRerunning
	}
	var since *float64
	if err := tx.QueryRowContext(ctx, `SELECT EXTRACT(EPOCH FROM now() - max(requested_at))::float8
		FROM actions WHERE job_id = $1`, jobID).Scan(&since); err != nil {
		return Action{}, err
	}
	if since != nil && *since < RerunGap.Seconds() {
		return Action{}, &TooSoonError{RetryAfter: RerunGap - time.Duration(*since*float64(time.Second))}
	}
	app, err := scanApp(tx.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps WHERE id = $1`, appID))
	if err != nil {
		return Action{}, err
	}
	if !app.Reruns {
		return Action{}, ErrRerunsUnsupported
	}
	if target == "cloud" && !app.CloudConfigured {
		return Action{}, ErrCloudNotConfigured
	}
	a := Action{AppID: appID, Kind: "rerun", JobID: &jobID, Target: target, State: "pending"}
	if err := tx.QueryRowContext(ctx, `INSERT INTO actions (app_id, kind, job_id, target, requested_by)
		VALUES ($1, 'rerun', $2, $3, $4) RETURNING id, requested_at`,
		appID, jobID, target, viewerID).Scan(&a.ID, &a.RequestedAt); err != nil {
		return Action{}, err
	}
	return a, tx.Commit()
}

// DismissJobs takes failed jobs off the unresolved list without a rerun, and
// returns how many it took off. Ids that aren't on the list (gone, resolved,
// dismissed before) are skipped, and so is a job whose rerun is under way:
// its outcome decides.
func (s *Store) DismissJobs(ctx context.Context, ids []int64) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs j SET dismissed_at = now(), updated_at = now()
		WHERE j.id = ANY($1) AND j.state = 'failed' AND j.superseded_by IS NULL AND j.dismissed_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM actions x WHERE x.job_id = j.id AND x.state IN ('pending', 'claimed'))
		  AND NOT EXISTS (SELECT 1 FROM jobs r WHERE r.rerun_of = j.id AND r.state IN ('queued', 'running'))`,
		pq.Array(ids))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// RunNow asks every app with a backlog to work through it now. It returns
// ErrNothingWaiting if no app reports one.
func (s *Store) RunNow(ctx context.Context, viewerID int64) (int, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO actions (app_id, kind, requested_by)
		SELECT a.id, 'run_now', $1 FROM apps a
		WHERE a.role = 'app' AND a.revoked_at IS NULL AND a.waiting > 0
		  AND a.heartbeat_at > now() - $2 * interval '1 second'
		  AND NOT EXISTS (SELECT 1 FROM actions x WHERE x.app_id = a.id AND x.kind = 'run_now'
		                  AND x.state IN ('pending', 'claimed'))`, viewerID, HeartbeatFresh.Seconds())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var pending bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM actions
			WHERE kind = 'run_now' AND state IN ('pending', 'claimed'))`).Scan(&pending); err != nil {
			return 0, err
		}
		if !pending {
			return 0, ErrNothingWaiting
		}
	}
	return int(n), nil
}

// ClaimedAction is what an app is handed to do.
type ClaimedAction struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	JobID   *int64 `json:"job_id,omitempty"`
	Ref     string `json:"ref,omitempty"`
	JobKind string `json:"job_kind,omitempty"`
	Where   string `json:"where,omitempty"`
}

// ClaimActions hands an app its pending actions (and any whose claim ran
// out), held for `hold`.
func (s *Store) ClaimActions(ctx context.Context, appID int64, hold time.Duration, limit int) ([]ClaimedAction, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE actions x SET state = 'claimed',
			claimed_until = now() + $2 * interval '1 second'
		WHERE x.id IN (SELECT id FROM actions
			WHERE app_id = $1 AND (state = 'pending' OR (state = 'claimed' AND claimed_until < now()))
			ORDER BY requested_at LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING x.id, x.kind, x.job_id, COALESCE(x.target, ''),
			COALESCE((SELECT ref FROM jobs WHERE id = x.job_id), ''),
			COALESCE((SELECT kind FROM jobs WHERE id = x.job_id), '')`,
		appID, hold.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClaimedAction{}
	for rows.Next() {
		var c ClaimedAction
		if err := rows.Scan(&c.ID, &c.Kind, &c.JobID, &c.Where, &c.Ref, &c.JobKind); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FinishAction closes an action the app claimed: done (with the job it
// started, if any) or failed with a reason.
func (s *Store) FinishAction(ctx context.Context, appID, id int64, resultJob *int64, errText string) error {
	if resultJob != nil {
		var owner int64
		err := s.db.QueryRowContext(ctx, `SELECT app_id FROM jobs WHERE id = $1`, *resultJob).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != appID) {
			return fmt.Errorf("%w: job_id names no job of this app", ErrInvalid)
		}
		if err != nil {
			return err
		}
	}
	state := "done"
	if errText != "" {
		state = "failed"
	}
	return exec1(s.db.ExecContext(ctx, `UPDATE actions SET state = $3, error = $4, result_job_id = $5,
		finished_at = now() WHERE id = $1 AND app_id = $2 AND state = 'claimed'`,
		id, appID, state, ShortError(errText), resultJob))
}

// ---- summary

type Counts struct {
	Ran     int `json:"ran"`
	Done    int `json:"done"`
	Failed  int `json:"failed"`
	Running int `json:"running"`
	Queued  int `json:"queued"`
}

type AppCount struct {
	App    string `json:"app"`
	Ran    int    `json:"ran"`
	Failed int    `json:"failed"`
}

// WindowCounts: jobs created in the window by outcome, in all and per app,
// plus what is queued or running right now.
func (s *Store) WindowCounts(ctx context.Context, window time.Duration) (Counts, []AppCount, error) {
	var c Counts
	by := []AppCount{}
	rows, err := s.db.QueryContext(ctx, `SELECT a.name, x.ran, x.done, x.failed, x.running, x.queued
		FROM (SELECT app_id,
				count(*) FILTER (WHERE created_at > now() - $1 * interval '1 second') AS ran,
				count(*) FILTER (WHERE created_at > now() - $1 * interval '1 second' AND state = 'done') AS done,
				count(*) FILTER (WHERE created_at > now() - $1 * interval '1 second' AND state = 'failed') AS failed,
				count(*) FILTER (WHERE state = 'running') AS running,
				count(*) FILTER (WHERE state = 'queued') AS queued
			FROM jobs WHERE created_at > now() - $1 * interval '1 second' OR state IN ('queued', 'running')
			GROUP BY app_id) x
		JOIN apps a ON a.id = x.app_id ORDER BY a.name`, window.Seconds())
	if err != nil {
		return c, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a AppCount
		var done, running, queued int
		if err := rows.Scan(&a.App, &a.Ran, &done, &a.Failed, &running, &queued); err != nil {
			return c, nil, err
		}
		c.Ran += a.Ran
		c.Done += done
		c.Failed += a.Failed
		c.Running += running
		c.Queued += queued
		if a.Ran > 0 { // an app with only older work still open isn't listed
			by = append(by, a)
		}
	}
	return c, by, rows.Err()
}

func (s *Store) ActiveJobs(ctx context.Context, limit int) ([]Job, error) {
	return s.jobs(ctx, `WHERE j.state IN ('queued', 'running') ORDER BY j.created_at LIMIT $1`, limit)
}

// RerunState is how far a rerun of a failed job has got.
type RerunState struct {
	State       string    `json:"state"` // queued | running
	Where       string    `json:"where"` // local | cloud
	RequestedAt time.Time `json:"requested_at"`
}

type FailedJob struct {
	Job
	Rerun      *RerunState
	CanLocal   bool
	CanCloud   bool
	AppReruns  bool
	RetryAfter time.Duration // until another rerun may be asked for; 0 = now
}

// Unresolved lists failed jobs from the last `since` that no finished rerun
// has replaced and nobody has dismissed, newest first, and how many more
// there are.
func (s *Store) Unresolved(ctx context.Context, since time.Duration, limit int) ([]FailedJob, int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs
		WHERE state = 'failed' AND superseded_by IS NULL AND dismissed_at IS NULL AND finished_at > now() - $1 * interval '1 second'`,
		since.Seconds()).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobCols+`, a.reruns, a.cloud_configured,
			act.state, act.target, act.requested_at,
			rj.state, rj.provider, rj.created_at,
			(SELECT EXTRACT(EPOCH FROM now() - max(requested_at))::float8 FROM actions WHERE job_id = j.id)
		FROM jobs j JOIN apps a ON a.id = j.app_id
		LEFT JOIN LATERAL (SELECT state, target, requested_at FROM actions
			WHERE job_id = j.id AND state IN ('pending', 'claimed')
			ORDER BY requested_at DESC LIMIT 1) act ON true
		LEFT JOIN LATERAL (SELECT state, provider, created_at FROM jobs
			WHERE rerun_of = j.id AND state IN ('queued', 'running')
			ORDER BY created_at DESC LIMIT 1) rj ON true
		WHERE j.state = 'failed' AND j.superseded_by IS NULL AND j.dismissed_at IS NULL
		  AND j.finished_at > now() - $1 * interval '1 second'
		ORDER BY j.finished_at DESC LIMIT $2`, since.Seconds(), limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []FailedJob
	for rows.Next() {
		var f FailedJob
		var aState, aTarget, rState, rProvider *string
		var aAt, rAt *time.Time
		var sinceAsked *float64
		err := rows.Scan(&f.ID, &f.AppID, &f.App, &f.Ref, &f.Kind, &f.Provider, &f.Model, &f.State, &f.Error,
			&f.RerunOf, &f.SupersededBy, &f.CreatedAt, &f.StartedAt, &f.FinishedAt,
			&f.AppReruns, &f.CanCloud, &aState, &aTarget, &aAt, &rState, &rProvider, &rAt, &sinceAsked)
		if err != nil {
			return nil, 0, err
		}
		if sinceAsked != nil && *sinceAsked < RerunGap.Seconds() {
			f.RetryAfter = RerunGap - time.Duration(*sinceAsked*float64(time.Second))
		}
		f.CanLocal = f.AppReruns
		f.CanCloud = f.AppReruns && f.CanCloud
		switch {
		case rState != nil:
			where := "local"
			if *rProvider == "claude" {
				where = "cloud"
			}
			at := *rAt
			if aAt != nil {
				at = *aAt
			}
			f.Rerun = &RerunState{State: "running", Where: where, RequestedAt: at}
		case aState != nil:
			st := "queued"
			if *aState == "claimed" {
				st = "running"
			}
			f.Rerun = &RerunState{State: st, Where: *aTarget, RequestedAt: *aAt}
		}
		out = append(out, f)
	}
	return out, max(total-len(out), 0), rows.Err()
}

// Backlog: captures (or other work) apps say are waiting, from fresh
// heartbeats only.
func (s *Store) Backlog(ctx context.Context) (int, *time.Time, error) {
	var n int
	var oldest *time.Time
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(sum(waiting), 0), min(waiting_oldest_at)
		FROM apps WHERE role = 'app' AND revoked_at IS NULL AND waiting > 0
		  AND heartbeat_at > now() - $1 * interval '1 second'`, HeartbeatFresh.Seconds()).Scan(&n, &oldest)
	return n, oldest, err
}

// RunRequestedAt is when "run now" was asked for, if that request is still
// open (not yet finished by every app it went to).
func (s *Store) RunRequestedAt(ctx context.Context) (*time.Time, error) {
	var at *time.Time
	err := s.db.QueryRowContext(ctx, `SELECT max(requested_at) FROM actions
		WHERE kind = 'run_now' AND state IN ('pending', 'claimed')`).Scan(&at)
	return at, err
}

// CloudStatus: whether any app with a fresh heartbeat has Claude set up,
// and which model it uses.
func (s *Store) CloudStatus(ctx context.Context) (configured bool, model string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(bool_or(cloud_configured), false),
			COALESCE(max(cloud_model) FILTER (WHERE cloud_configured), '')
		FROM apps WHERE role = 'app' AND revoked_at IS NULL
		  AND heartbeat_at > now() - $1 * interval '1 second'`, HeartbeatFresh.Seconds()).Scan(&configured, &model)
	return configured, model, err
}

func (s *Store) jobs(ctx context.Context, where string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs j JOIN apps a ON a.id = j.app_id `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Prune drops finished jobs after 90 days and closed actions after 30, and
// fails jobs an app left queued or running for a day (it crashed, or forgot).
func (s *Store) Prune(ctx context.Context) error {
	for _, q := range []string{
		`UPDATE jobs SET state = 'failed', error = 'abandoned: no update for a day', finished_at = now(), updated_at = now()
			WHERE state IN ('queued', 'running') AND updated_at < now() - interval '1 day'
			AND NOT EXISTS (SELECT 1 FROM requests r WHERE r.job_id = jobs.id AND r.state IN ('queued', 'running'))`,
		`DELETE FROM actions WHERE state IN ('done', 'failed') AND finished_at < now() - interval '30 days'`,
		`UPDATE actions SET state = 'failed', error = 'never picked up', finished_at = now()
			WHERE state = 'pending' AND requested_at < now() - interval '1 day'`,
		`DELETE FROM jobs WHERE state IN ('done', 'failed') AND finished_at < now() - interval '90 days'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func exec1(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func isCheckViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "violates check constraint")
}
