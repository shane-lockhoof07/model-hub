package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"

	"model-hub/internal/queue"
	"model-hub/internal/store"
)

// MaxRequestBody caps a queued model request (prompt, images, context).
const MaxRequestBody = 4 << 20

// MaxSyncWait is how long the OpenAI-compatible endpoint holds a call open.
const MaxSyncWait = 60 * time.Minute

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

type requestIn struct {
	Model     string          `json:"model"`
	Endpoint  string          `json:"endpoint"`
	Priority  string          `json:"priority"`
	Kind      string          `json:"kind"`
	Ref       string          `json:"ref"`
	NotBefore *time.Time      `json:"not_before"`
	Deadline  *time.Time      `json:"deadline"`
	Body      json.RawMessage `json:"body"`
}

type RequestOut struct {
	ID         int64           `json:"id"`
	JobID      *int64          `json:"job_id"`
	State      string          `json:"state"`
	Model      string          `json:"model"`
	Endpoint   string          `json:"endpoint"`
	Priority   string          `json:"priority"`
	CreatedAt  time.Time       `json:"created_at"`
	StartedAt  *time.Time      `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	Position   *int            `json:"position,omitempty"`
	Held       string          `json:"held,omitempty"` // queued and not allowed to run yet: big_model_window | not_before | stand_in
	Error      string          `json:"error,omitempty"`
	StatusCode *int            `json:"status_code,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	ResultGone bool            `json:"result_gone,omitempty"`
}

func (s *Server) queueOff(w http.ResponseWriter) bool {
	if s.Queue == nil {
		writeErr(w, http.StatusServiceUnavailable, "queue_not_configured")
		return true
	}
	return false
}

// validate checks app's request against the queue's rules; it returns an
// error code for the client, or "".
func (s *Server) validate(in *requestIn, app string) string {
	in.Model = queue.Normalize(in.Model)
	if in.Priority == "" {
		in.Priority = "bulk"
	}
	if in.Kind == "" {
		in.Kind = in.Endpoint
		if in.Kind == "openai_chat" {
			in.Kind = "chat"
		}
	}
	var body map[string]json.RawMessage
	switch {
	case !s.Queue.Models.Accepts(app, in.Model):
		return "unknown_model"
	case !queue.ValidEndpoint(in.Endpoint):
		return "endpoint must be chat, generate, embed or openai_chat"
	case in.Priority != "interactive" && in.Priority != "deadline" && in.Priority != "bulk":
		return "priority must be interactive, deadline or bulk"
	case in.Priority == "deadline" && in.Deadline == nil:
		return "a deadline request needs deadline"
	case in.Deadline != nil && !in.Deadline.After(time.Now()):
		return "deadline is in the past"
	case !kindRe.MatchString(in.Kind):
		return "kind: lowercase letters, digits, - and _ (max 40)"
	case len(in.Ref) > 200:
		return "ref: at most 200 characters"
	case json.Unmarshal(in.Body, &body) != nil || body == nil:
		return "body must be the model server request, a JSON object"
	}
	if raw, ok := body["model"]; ok {
		var m string
		if json.Unmarshal(raw, &m) != nil || queue.Normalize(m) != in.Model {
			return "model_mismatch: body.model differs from model"
		}
	}
	return ""
}

func (s *Server) enqueue(ctx context.Context, appID int64, in requestIn, seal store.Seal) (store.Request, error) {
	q, err := s.Store.CreateRequest(ctx, appID, store.NewRequest{Model: in.Model, Endpoint: in.Endpoint,
		Priority: in.Priority, NotBefore: in.NotBefore, Deadline: in.Deadline, Kind: in.Kind, Ref: in.Ref},
		in.Body, seal)
	if err == nil {
		s.Queue.Kick()
	}
	return q, err
}

// POST /api/requests: queue a model request. 202 with the request.
func (s *Server) createRequest(w http.ResponseWriter, r *http.Request) {
	if s.queueOff(w) {
		return
	}
	var in requestIn
	if !readJSON(w, r, &in) {
		return
	}
	if code := s.validate(&in, client(r).Name); code != "" {
		writeErr(w, http.StatusBadRequest, code)
		return
	}
	q, err := s.enqueue(r.Context(), client(r).ID, in, queue.SealWith(s.Queue.Keys))
	if errors.Is(err, store.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.Log.Error("queue request", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeJSON(w, http.StatusAccepted, s.requestOut(r.Context(), q, false))
}

// GET /api/requests/{id}[?wait=N]: the request's state, and its result once
// finished (the result is deleted a few minutes after this returns it).
// wait=N (seconds, at most 120) holds the call until it finishes.
func (s *Server) getRequest(w http.ResponseWriter, r *http.Request) {
	if s.queueOff(w) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	// Listen before reading the state: a request that finished in between would
	// otherwise hold this call for the whole wait.
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	var ch <-chan struct{}
	if wait > 0 {
		ch = s.Queue.Done(id)
		defer s.Queue.Forget(id, ch)
	}
	q, err := s.Store.RequestByID(r.Context(), id)
	if err != nil || q.AppID != client(r).ID {
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	if wait > 0 && (q.State == "queued" || q.State == "running") {
		wait = min(wait, 120)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Duration(wait+10) * time.Second))
		select {
		case <-ch:
		case <-time.After(time.Duration(wait) * time.Second):
		case <-r.Context().Done():
			return
		}
		if q, err = s.Store.RequestByID(r.Context(), id); err != nil {
			writeErr(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
	}
	writeJSON(w, http.StatusOK, s.requestOut(r.Context(), q, true))
}

// DELETE /api/requests/{id}: withdraw a queued request.
func (s *Server) cancelRequest(w http.ResponseWriter, r *http.Request) {
	if s.queueOff(w) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	switch err := s.Store.CancelRequest(r.Context(), client(r).ID, id); {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found")
	case errors.Is(err, store.ErrNotQueued):
		writeErr(w, http.StatusConflict, "not_queued")
	case err != nil:
		s.Log.Error("cancel request", "err", err)
		writeErr(w, http.StatusServiceUnavailable, "unavailable")
	default:
		s.Queue.Kick()
		w.WriteHeader(http.StatusNoContent)
	}
}

// PUT /api/stand-in: keep a fast model in memory in the usual one's place, for
// some minutes from now. The app renews it while a person needs it.
func (s *Server) setStandIn(w http.ResponseWriter, r *http.Request) {
	if s.queueOff(w) {
		return
	}
	var in struct {
		Model   string `json:"model"`
		Minutes int    `json:"minutes"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Minutes < 1 || in.Minutes > int(queue.StandInMax.Minutes()) {
		writeErr(w, http.StatusBadRequest, "minutes must be 1 to 30")
		return
	}
	st, err := s.Queue.SetStandIn(client(r).Name, in.Model, time.Duration(in.Minutes)*time.Minute)
	switch {
	case errors.Is(err, queue.ErrNotFast):
		writeErr(w, http.StatusBadRequest, "not_a_fast_model")
	case errors.Is(err, queue.ErrStandIn):
		writeErr(w, http.StatusConflict, "taken")
	default:
		s.Queue.Kick()
		writeJSON(w, http.StatusOK, st)
	}
}

// DELETE /api/stand-in: the usual model may come back now.
func (s *Server) endStandIn(w http.ResponseWriter, r *http.Request) {
	if s.queueOff(w) {
		return
	}
	s.Queue.EndStandIn(client(r).Name)
	s.Queue.Kick()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) requestOut(ctx context.Context, q store.Request, withResult bool) RequestOut {
	out := RequestOut{ID: q.ID, JobID: q.JobID, State: q.State, Model: q.Model, Endpoint: q.Endpoint,
		Priority: q.Priority, CreatedAt: q.CreatedAt, StartedAt: q.StartedAt, FinishedAt: q.FinishedAt,
		Error: q.Error, StatusCode: q.StatusCode}
	if q.State == "queued" {
		if n, err := s.Store.Position(ctx, q.ID); err == nil {
			out.Position = &n
		}
		now := s.Queue.Clock()
		switch {
		case q.NotBefore != nil && q.NotBefore.After(now):
			out.Held = "not_before"
		case !s.Queue.Models.Allowed(q.Model, now):
			out.Held = "big_model_window"
		default:
			if st, ok := s.Queue.StandingIn(); ok && st.Waits(queue.Item{Model: q.Model, Priority: q.Priority, Deadline: q.Deadline, CreatedAt: q.CreatedAt}, now) {
				out.Held = "stand_in"
			}
		}
	}
	if withResult && (q.State == "done" || q.State == "failed") {
		sealed, err := s.Store.TakeResult(ctx, q.ID)
		switch {
		case err != nil:
			s.Log.Error("take result", "id", q.ID, "err", err)
		case sealed == "":
			out.ResultGone = q.State == "done" || q.StatusCode != nil
		default:
			if plain, err := queue.OpenResult(s.Queue.Keys, q.ID, sealed); err != nil {
				s.Log.Error("open result", "id", q.ID, "err", err)
				out.ResultGone = true
			} else if json.Valid(plain) {
				out.Result = json.RawMessage(plain)
			} else {
				b, _ := json.Marshal(string(plain))
				out.Result = b
			}
		}
	}
	return out
}

// ---- the OpenAI-compatible endpoint (for tools like aider)

func openAIErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": "model_hub", "code": status}})
}

// POST /v1/chat/completions: queues the call and answers when it has run.
// Priority and job kind come from the X-Model-Hub-Priority and
// X-Model-Hub-Kind headers (bulk and chat by default), and
// X-Model-Hub-Reasoning sets reasoning_effort for tools that can't. stream=true
// is answered with the whole reply as a single chunk.
func (s *Server) openAIChat(w http.ResponseWriter, r *http.Request) {
	if s.Queue == nil {
		openAIErr(w, http.StatusServiceUnavailable, "the model-hub queue is not configured")
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		openAIErr(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var head struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.Unmarshal(raw, &head) != nil {
		openAIErr(w, http.StatusBadRequest, "unreadable JSON")
		return
	}
	if effort := r.Header.Get("X-Model-Hub-Reasoning"); effort != "" {
		if !slices.Contains([]string{"none", "low", "medium", "high"}, effort) {
			openAIErr(w, http.StatusBadRequest, "X-Model-Hub-Reasoning must be none, low, medium or high")
			return
		}
		raw = withEffort(raw, effort)
	}
	in := requestIn{Model: head.Model, Endpoint: "openai_chat", Priority: r.Header.Get("X-Model-Hub-Priority"),
		Kind: r.Header.Get("X-Model-Hub-Kind"), Body: raw}
	if in.Priority == "deadline" {
		in.Priority = "bulk" // no way to pass a deadline here
	}
	if code := s.validate(&in, client(r).Name); code != "" {
		status := http.StatusBadRequest
		if code == "unknown_model" {
			status = http.StatusNotFound
			code = fmt.Sprintf("model %q is not served by model-hub", in.Model)
		}
		openAIErr(w, status, code)
		return
	}
	// Start listening as soon as the request has an id, before the queue can
	// see it: it may finish at once.
	var id int64
	var ch <-chan struct{}
	seal := queue.SealWith(s.Queue.Keys)
	q, err := s.enqueue(r.Context(), client(r).ID, in, func(rid int64, field string, plain []byte) (string, error) {
		id, ch = rid, s.Queue.Done(rid)
		return seal(rid, field, plain)
	})
	if err != nil {
		if ch != nil {
			s.Queue.Forget(id, ch)
		}
		s.Log.Error("queue openai request", "err", err)
		openAIErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(MaxSyncWait + time.Minute))
	select {
	case <-ch:
	case <-time.After(MaxSyncWait):
		s.Queue.Forget(q.ID, ch)
		s.withdraw(client(r).ID, q.ID)
		openAIErr(w, http.StatusGatewayTimeout, "not finished after 60 minutes; withdrawn")
		return
	case <-r.Context().Done():
		s.Queue.Forget(q.ID, ch)
		s.withdraw(client(r).ID, q.ID)
		return
	}
	q, err = s.Store.RequestByID(r.Context(), q.ID)
	if err != nil {
		openAIErr(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	out := s.requestOut(r.Context(), q, true)
	if q.State != "done" {
		status := http.StatusBadGateway
		if q.StatusCode != nil && *q.StatusCode >= 400 {
			status = *q.StatusCode
		}
		if out.Result != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write(out.Result)
			return
		}
		openAIErr(w, status, q.Error)
		return
	}
	if !head.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.Write(out.Result)
		return
	}
	writeAsStream(w, out.Result)
}

// withEffort sets reasoning_effort in a request that doesn't have its own.
func withEffort(raw []byte, effort string) []byte {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return raw // refused later, with a better message
	}
	if _, ok := body["reasoning_effort"]; ok {
		return raw
	}
	body["reasoning_effort"], _ = json.Marshal(effort)
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// withdraw drops a request nobody waits for any more. Its result could never
// be collected, so if it is already running it is stopped, which frees the
// GPU for the next one.
func (s *Server) withdraw(appID, id int64) {
	// Twice: a running request may have just gone back to the queue.
	for range 2 {
		if s.Store.CancelRequest(context.Background(), appID, id) == nil || s.Queue.Abort(id) {
			return
		}
	}
}

// writeAsStream sends a whole chat completion as one server-sent chunk.
func writeAsStream(w http.ResponseWriter, completion []byte) {
	var c struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Choices []struct {
			Index        int             `json:"index"`
			Message      json.RawMessage `json:"message"`
			FinishReason *string         `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage,omitempty"`
	}
	_ = json.Unmarshal(completion, &c)
	type choice struct {
		Index        int             `json:"index"`
		Delta        json.RawMessage `json:"delta"`
		FinishReason *string         `json:"finish_reason"`
	}
	chunk := struct {
		ID      string          `json:"id"`
		Object  string          `json:"object"`
		Created int64           `json:"created"`
		Model   string          `json:"model"`
		Choices []choice        `json:"choices"`
		Usage   json.RawMessage `json:"usage,omitempty"`
	}{ID: c.ID, Object: "chat.completion.chunk", Created: c.Created, Model: c.Model, Usage: c.Usage}
	for _, ch := range c.Choices {
		chunk.Choices = append(chunk.Choices, choice{Index: ch.Index, Delta: ch.Message, FinishReason: ch.FinishReason})
	}
	b, _ := json.Marshal(chunk)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

// GET /v1/models: the models the queue serves.
func (s *Server) openAIModels(w http.ResponseWriter, r *http.Request) {
	if s.Queue == nil {
		openAIErr(w, http.StatusServiceUnavailable, "the model-hub queue is not configured")
		return
	}
	type m struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	var data []m
	for _, set := range []map[string]bool{s.Queue.Models.Fast, s.Queue.Models.Big} {
		for name := range set {
			data = append(data, m{ID: name, Object: "model", OwnedBy: "model-hub"})
		}
	}
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// ---- summary

type QueueSummary struct {
	Waiting   int            `json:"waiting"`
	Models    []QueueModel   `json:"models"`
	Current   *queue.Current `json:"current"`
	Run       *QueueRun      `json:"run"`
	BigWindow QueueBigWindow `json:"big_window"`
}

type QueueModel struct {
	Model    string     `json:"model"`
	Size     string     `json:"size"` // fast | big
	Waiting  int        `json:"waiting"`
	OldestAt *time.Time `json:"oldest_at"`
	Held     string     `json:"held,omitempty"` // big_model_window when its requests can't run yet
}

type QueueRun struct {
	Model string    `json:"model"`
	Since time.Time `json:"since"`
	Count int       `json:"count"`
}

type QueueBigWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
	Open bool   `json:"open"`
}

func (s *Server) queueSummary(ctx context.Context, now time.Time) (*QueueSummary, error) {
	if s.Queue == nil {
		return nil, nil
	}
	now = s.Queue.Clock() // the queue's own time decides what is held
	queued, err := s.Store.QueuedByModel(ctx)
	if err != nil {
		return nil, err
	}
	m := s.Queue.Models
	loc := m.Loc
	if loc == nil {
		loc = time.Local
	}
	win := m.Window.String()
	out := &QueueSummary{Models: []QueueModel{},
		BigWindow: QueueBigWindow{From: win[:5], To: win[6:], Open: m.Window.Open(now.In(loc))}}
	for _, q := range queued {
		size := "fast"
		if m.IsBig(q.Model) {
			size = "big"
		}
		held := ""
		if !m.Allowed(q.Model, now) {
			held = "big_model_window"
		}
		out.Waiting += q.Waiting
		out.Models = append(out.Models, QueueModel{Model: q.Model, Size: size, Waiting: q.Waiting, OldestAt: &q.OldestAt, Held: held})
	}
	run, cur := s.Queue.Status()
	out.Current = cur
	if run.Model != "" {
		out.Run = &QueueRun{Model: run.Model, Since: run.Started.Truncate(time.Second), Count: run.Count}
	}
	return out, nil
}
