// Package api is model-hub's HTTP API: apps report their AI jobs and pick up
// requested actions; screens read a summary and ask for reruns.
//
// The contract (field names, status codes) is documented in
// docs/INTEGRATION.md; screens built elsewhere depend on it, so change the
// document first.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"model-hub/internal/probe"
	"model-hub/internal/queue"
	"model-hub/internal/release"
	"model-hub/internal/store"
)

const (
	MaxBody        = 8 << 10
	Window         = 24 * time.Hour
	UnresolvedDays = 7
	MaxFailedList  = 20
	MaxDismiss     = 100
	ClaimHold      = 5 * time.Minute
)

type Server struct {
	Store  *store.Store
	Ollama *probe.Ollama // nil: no local model server is watched
	Waker  *probe.Waker  // nil: no Wake-on-LAN
	Queue  *queue.Worker // nil: no GPU queue
	Demo   *Demo
	Log    *slog.Logger
	// Release gives the version and whether there is a newer one.
	Release func() release.Notice
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", s.health)
	m.HandleFunc("GET /api/summary", s.auth(s.summary, "app", "viewer", "demo"))
	m.HandleFunc("POST /api/jobs/{id}/rerun", s.auth(s.rerun, "viewer", "demo"))
	m.HandleFunc("POST /api/jobs/dismiss", s.auth(s.dismiss, "viewer", "demo"))
	m.HandleFunc("POST /api/run-now", s.auth(s.runNow, "viewer", "demo"))
	m.HandleFunc("POST /api/wake", s.auth(s.wake, "app", "viewer", "demo"))
	m.HandleFunc("POST /api/requests", s.authLimit(MaxRequestBody, s.createRequest, "app"))
	m.HandleFunc("GET /api/requests/{id}", s.auth(s.getRequest, "app"))
	m.HandleFunc("DELETE /api/requests/{id}", s.auth(s.cancelRequest, "app"))
	m.HandleFunc("PUT /api/stand-in", s.auth(s.setStandIn, "app"))
	m.HandleFunc("DELETE /api/stand-in", s.auth(s.endStandIn, "app"))
	m.HandleFunc("POST /v1/chat/completions", s.authLimit(MaxRequestBody, s.openAIChat, "app"))
	m.HandleFunc("GET /v1/models", s.auth(s.openAIModels, "app"))
	m.HandleFunc("POST /api/jobs", s.auth(s.createJob, "app"))
	m.HandleFunc("PATCH /api/jobs/{id}", s.auth(s.updateJob, "app"))
	m.HandleFunc("PUT /api/heartbeat", s.auth(s.heartbeat, "app"))
	m.HandleFunc("POST /api/actions/claim", s.auth(s.claim, "app"))
	m.HandleFunc("POST /api/actions/{id}/done", s.auth(s.actionDone, "app"))
	return m
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok"))
}

type ctxKey struct{}

func client(r *http.Request) store.App { return r.Context().Value(ctxKey{}).(store.App) }

func (s *Server) auth(next http.HandlerFunc, roles ...string) http.HandlerFunc {
	return s.authLimit(MaxBody, next, roles...)
}

func (s *Server) authLimit(limit int64, next http.HandlerFunc, roles ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !wellFormed(tok) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		app, err := s.Store.AppByTokenHash(r.Context(), HashToken(tok))
		if errors.Is(err, store.ErrNotFound) {
			s.Log.Warn("refused token", "remote", r.RemoteAddr)
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if err != nil {
			s.Log.Error("client lookup", "err", err)
			writeErr(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		allowed := false
		for _, role := range roles {
			allowed = allowed || role == app.Role
		}
		if !allowed {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		if err := s.Store.Touch(r.Context(), app.ID); err != nil {
			s.Log.Warn("touch", "client", app.Name, "err", err)
		}
		if limit > MaxBody {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(60 * time.Second))
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, app)))
	}
}

// ---- summary

type Summary struct {
	GeneratedAt time.Time        `json:"generated_at"`
	WindowHours int              `json:"window_hours"`
	Counts      store.Counts     `json:"counts"`
	ByApp       []store.AppCount `json:"by_app"`
	Running     []RunningJob     `json:"running"`
	Failed      []FailedJob      `json:"failed"`
	FailedMore  int              `json:"failed_more"`
	Endpoints   []Endpoint       `json:"endpoints"`
	Waiting     Waiting          `json:"waiting"`
	// The GPU queue; absent when the queue is off.
	Queue *QueueSummary `json:"queue,omitempty"`
	// model-hub's own version, and a newer one if there is.
	Release *release.Notice `json:"release,omitempty"`
}

type RunningJob struct {
	ID        int64      `json:"id"`
	App       string     `json:"app"`
	Kind      string     `json:"kind"`
	Provider  string     `json:"provider"`
	Model     string     `json:"model"`
	State     string     `json:"state"`
	StartedAt *time.Time `json:"started_at"`
}

type FailedJob struct {
	ID       int64             `json:"id"`
	App      string            `json:"app"`
	Kind     string            `json:"kind"`
	Provider string            `json:"provider"`
	Model    string            `json:"model"`
	Error    string            `json:"error"`
	FailedAt *time.Time        `json:"failed_at"`
	Rerun    *store.RerunState `json:"rerun"`
	CanRerun CanRerun          `json:"can_rerun"`
}

type CanRerun struct {
	Local bool `json:"local"`
	Cloud bool `json:"cloud"`
	// Seconds until a rerun may be asked for again (one request per job per
	// 10 minutes); 0 when it can be asked for now.
	RetryAfterS int `json:"retry_after_s"`
}

type Endpoint struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Provider  string          `json:"provider"`
	State     string          `json:"state"`
	Loaded    *[]probe.Loaded `json:"loaded,omitempty"` // local endpoints only; [] when nothing is loaded
	Model     string          `json:"model,omitempty"`
	CheckedAt time.Time       `json:"checked_at"`
}

type Waiting struct {
	Captures int        `json:"captures"`
	OldestAt *time.Time `json:"oldest_at"`
	// When "run now" was asked for, while that request is still open.
	RunRequestedAt *time.Time `json:"run_requested_at"`
}

func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	if client(r).Role == "demo" {
		writeJSON(w, http.StatusOK, s.Demo.Summary(time.Now()))
		return
	}
	sum, err := s.Build(r.Context())
	if err != nil {
		s.Log.Error("summary", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// Build assembles the summary from the job log and the endpoint checks.
func (s *Server) Build(ctx context.Context) (Summary, error) {
	now := time.Now()
	sum := Summary{GeneratedAt: now.Truncate(time.Second), WindowHours: int(Window.Hours()),
		Running: []RunningJob{}, Failed: []FailedJob{}, Endpoints: []Endpoint{}}
	var err error
	if sum.Counts, sum.ByApp, err = s.Store.WindowCounts(ctx, Window); err != nil {
		return sum, err
	}
	active, err := s.Store.ActiveJobs(ctx, 20)
	if err != nil {
		return sum, err
	}
	for _, j := range active {
		sum.Running = append(sum.Running, RunningJob{ID: j.ID, App: j.App, Kind: j.Kind, Provider: j.Provider,
			Model: j.Model, State: j.State, StartedAt: j.StartedAt})
	}
	failed, more, err := s.Store.Unresolved(ctx, UnresolvedDays*24*time.Hour, MaxFailedList)
	if err != nil {
		return sum, err
	}
	sum.FailedMore = more
	for _, f := range failed {
		sum.Failed = append(sum.Failed, FailedJob{ID: f.ID, App: f.App, Kind: f.Kind, Provider: f.Provider,
			Model: f.Model, Error: f.Error, FailedAt: f.FinishedAt, Rerun: f.Rerun,
			CanRerun: CanRerun{Local: f.CanLocal, Cloud: f.CanCloud, RetryAfterS: int(math.Ceil(f.RetryAfter.Seconds()))}})
	}
	if s.Ollama != nil {
		st := s.Ollama.Last()
		if st.State != "up" && s.Waker.Waking(now) {
			st.State = "waking"
		}
		sum.Endpoints = append(sum.Endpoints, Endpoint{ID: "pc-ollama", Name: "PC GPU", Provider: "ollama",
			State: st.State, Loaded: &st.Loaded, CheckedAt: st.CheckedAt.Truncate(time.Second)})
	}
	configured, model, err := s.Store.CloudStatus(ctx)
	if err != nil {
		return sum, err
	}
	cloud := Endpoint{ID: "claude", Name: "Claude", Provider: "claude", State: "not_configured", CheckedAt: sum.GeneratedAt}
	if configured {
		cloud.State, cloud.Model = "ready", model
	}
	sum.Endpoints = append(sum.Endpoints, cloud)
	if sum.Waiting.Captures, sum.Waiting.OldestAt, err = s.Store.Backlog(ctx); err != nil {
		return sum, err
	}
	if sum.Waiting.RunRequestedAt, err = s.Store.RunRequestedAt(ctx); err != nil {
		return sum, err
	}
	if sum.Queue, err = s.queueSummary(ctx, now); err != nil {
		return sum, err
	}
	if s.Release != nil {
		n := s.Release()
		sum.Release = &n
	}
	return sum, nil
}

// ---- viewer actions

func (s *Server) rerun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Where string `json:"where"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Where != "local" && in.Where != "cloud" {
		writeErr(w, http.StatusBadRequest, "where must be local or cloud")
		return
	}
	if client(r).Role == "demo" {
		st, err := s.Demo.Rerun(time.Now(), id, in.Where)
		if err != nil {
			s.rerunErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"rerun": st})
		return
	}
	a, err := s.Store.RequestRerun(r.Context(), client(r).ID, id, in.Where)
	if err != nil {
		s.rerunErr(w, err)
		return
	}
	s.Log.Info("rerun requested", "job", id, "where", in.Where, "by", client(r).Name)
	if in.Where == "local" {
		s.wakeInBackground("local rerun")
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"rerun": store.RerunState{
		State: "queued", Where: a.Target, RequestedAt: a.RequestedAt}})
}

// dismiss takes failed jobs off the unresolved list: {"ids": [412, 371]}.
func (s *Server) dismiss(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []int64 `json:"ids"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.IDs) == 0 || len(in.IDs) > MaxDismiss {
		writeErr(w, http.StatusBadRequest, "ids must list 1 to 100 jobs")
		return
	}
	if client(r).Role == "demo" {
		writeJSON(w, http.StatusOK, map[string]any{"dismissed": s.Demo.Dismiss(time.Now(), in.IDs)})
		return
	}
	n, err := s.Store.DismissJobs(r.Context(), in.IDs)
	if err != nil {
		s.Log.Error("dismiss", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	s.Log.Info("failures dismissed", "count", n, "by", client(r).Name)
	writeJSON(w, http.StatusOK, map[string]any{"dismissed": n})
}

func (s *Server) rerunErr(w http.ResponseWriter, err error) {
	var soon *store.TooSoonError
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found")
	case errors.Is(err, store.ErrResolved), errors.Is(err, store.ErrAlreadyRerunning):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.As(err, &soon):
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too_soon",
			"retry_after_s": int(math.Ceil(soon.RetryAfter.Seconds()))})
	case errors.Is(err, store.ErrCloudNotConfigured), errors.Is(err, store.ErrRerunsUnsupported):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, store.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		s.Log.Error("rerun", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
	}
}

func (s *Server) runNow(w http.ResponseWriter, r *http.Request) {
	var err error
	if client(r).Role == "demo" {
		err = s.Demo.RunNow(time.Now())
	} else {
		_, err = s.Store.RunNow(r.Context(), client(r).ID)
	}
	switch {
	case errors.Is(err, store.ErrNothingWaiting):
		writeErr(w, http.StatusConflict, "nothing_waiting")
	case err != nil:
		s.Log.Error("run now", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
	default:
		s.Log.Info("run now requested", "by", client(r).Name)
		if client(r).Role != "demo" {
			s.wakeInBackground("run now")
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"started": true})
	}
}

// wake: make sure the GPU machine is on. 200 {"state":"up"} if its model
// server answers, 202 {"state":"waking"} if a wake packet went out (or one
// did less than a minute ago); poll the summary until pc-ollama is "up".
func (s *Server) wake(w http.ResponseWriter, r *http.Request) {
	if client(r).Role == "demo" {
		writeJSON(w, http.StatusOK, map[string]string{"state": "up"})
		return
	}
	if s.Waker == nil {
		writeErr(w, http.StatusServiceUnavailable, "wake_not_configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	st, err := s.Waker.Wake(ctx)
	if err != nil {
		s.Log.Error("wake", "err", err, "by", client(r).Name)
		writeErr(w, http.StatusServiceUnavailable, "wake_failed")
		return
	}
	if st == "waking" {
		s.Log.Info("waking the GPU machine", "by", client(r).Name)
		writeJSON(w, http.StatusAccepted, map[string]string{"state": st})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": st})
}

// wakeInBackground wakes the machine for work that will need it soon (a
// local rerun, the backlog), without holding up the request.
func (s *Server) wakeInBackground(why string) {
	if s.Waker == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if st, err := s.Waker.Wake(ctx); err != nil {
			s.Log.Error("wake", "for", why, "err", err)
		} else if st == "waking" {
			s.Log.Info("waking the GPU machine", "for", why)
		}
	}()
}

// ---- app endpoints

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Ref      string `json:"ref"`
		Kind     string `json:"kind"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		State    string `json:"state"`
		RerunOf  *int64 `json:"rerun_of"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	id, err := s.Store.CreateJob(r.Context(), client(r).ID, store.NewJob{Ref: in.Ref, Kind: in.Kind,
		Provider: in.Provider, Model: in.Model, State: in.State, RerunOf: in.RerunOf})
	if errors.Is(err, store.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.Log.Error("create job", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) updateJob(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		State string `json:"state"`
		Error string `json:"error"`
		Model string `json:"model"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	err := s.Store.UpdateJob(r.Context(), client(r).ID, id, store.JobUpdate{State: in.State, Error: in.Error, Model: in.Model})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found")
	case errors.Is(err, store.ErrBadTransition):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case err != nil:
		s.Log.Error("update job", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Waiting  int        `json:"waiting"`
		OldestAt *time.Time `json:"oldest_at"`
		Reruns   bool       `json:"reruns"`
		Cloud    struct {
			Configured bool   `json:"configured"`
			Model      string `json:"model"`
		} `json:"cloud"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	err := s.Store.SetHeartbeat(r.Context(), client(r).ID, store.Heartbeat{Waiting: in.Waiting,
		WaitingOldestAt: in.OldestAt, Reruns: in.Reruns, CloudConfigured: in.Cloud.Configured, CloudModel: in.Cloud.Model})
	if errors.Is(err, store.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.Log.Error("heartbeat", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request) {
	acts, err := s.Store.ClaimActions(r.Context(), client(r).ID, ClaimHold, 10)
	if err != nil {
		s.Log.Error("claim", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"actions": acts, "hold_s": int(ClaimHold.Seconds())})
}

func (s *Server) actionDone(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		JobID *int64 `json:"job_id"`
		Error string `json:"error"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	err := s.Store.FinishAction(r.Context(), client(r).ID, id, in.JobID, in.Error)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found")
	case errors.Is(err, store.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case err != nil:
		s.Log.Error("finish action", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// ---- helpers

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found")
		return 0, false
	}
	return id, true
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}
