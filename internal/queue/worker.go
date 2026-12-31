package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"model-hub/internal/crypto"
	"model-hub/internal/probe"
	"model-hub/internal/store"
)

const (
	MaxAttempts = 3
	MaxWait     = 36 * time.Hour // a request still queued after this fails
	MaxResult   = 32 << 20
	FastTimeout = 10 * time.Minute
	BigTimeout  = 45 * time.Minute
	FastKeep    = "30m" // keep_alive for fast models
	BigKeep     = "15m" // big models are unloaded explicitly when their run ends

	// BigLinger is how long a big model stays in memory after its last
	// request when nothing else is queued. An app that sends one call at a
	// time (an agent's next turn) needs a moment to send the next one, and
	// loading the model again takes minutes.
	BigLinger = time.Minute
)

var paths = map[string]string{
	"chat":        "/api/chat",
	"generate":    "/api/generate",
	"embed":       "/api/embed",
	"openai_chat": "/v1/chat/completions",
}

// ValidEndpoint reports whether an endpoint name can be queued.
func ValidEndpoint(e string) bool { _, ok := paths[e]; return ok }

// Current is the request running right now.
type Current struct {
	ID      int64     `json:"id"`
	App     string    `json:"app"`
	Model   string    `json:"model"`
	Started time.Time `json:"started_at"`
}

type Worker struct {
	Store     *store.Store
	Keys      *crypto.Keyring
	Models    Models
	OllamaURL string
	Probe     *probe.Ollama
	Waker     *probe.Waker // nil: wait for the machine to come back by itself
	HTTP      *http.Client
	Log       *slog.Logger
	Now       func() time.Time
	Keep      Keep // the model to leave in memory, if any

	// Only the queue's own goroutine uses these.
	keepHeld    bool      // the kept model was last told to stay
	keepNext    time.Time // no new attempt to load it before this
	lastOther   string    // the last other model this queue ran
	lastOtherAt time.Time
	stood       string    // the last stand-in this queue loaded
	stoodAt     time.Time // when it was last told to stay
	pushedAt    time.Time // when another model's request last ran during one
	standNext   time.Time // no new attempt to load it before this

	mu      sync.Mutex
	standIn StandIn
	run     Run
	current *Current
	active  *active // the request being run, from just before it starts
	waiters map[int64][]chan struct{}
	kick    chan struct{}
}

// active lets Abort reach the request in progress.
type active struct {
	id      int64
	cancel  context.CancelFunc
	aborted bool
}

func NewWorker(st *store.Store, keys *crypto.Keyring, m Models, ollamaURL string, p *probe.Ollama, wk *probe.Waker, log *slog.Logger) *Worker {
	return &Worker{Store: st, Keys: keys, Models: m, OllamaURL: strings.TrimRight(ollamaURL, "/"), Probe: p, Waker: wk,
		HTTP: &http.Client{}, Log: log, waiters: map[int64][]chan struct{}{}, kick: make(chan struct{}, 1)}
}

// Clock is the worker's time (its Now hook, or the real time): what the
// API must use to say whether a request is held by the big-model window.
func (w *Worker) Clock() time.Time { return w.now() }

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Kick wakes the loop: a request arrived or was cancelled.
func (w *Worker) Kick() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// Done returns a channel closed when the request finishes (or now, if the
// worker can't know: the caller re-reads the store anyway).
func (w *Worker) Done(id int64) <-chan struct{} {
	ch := make(chan struct{})
	w.mu.Lock()
	w.waiters[id] = append(w.waiters[id], ch)
	w.mu.Unlock()
	return ch
}

// Forget drops a waiter that gave up.
func (w *Worker) Forget(id int64, ch <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	list := w.waiters[id]
	for i, c := range list {
		if c == ch {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(w.waiters, id)
	} else {
		w.waiters[id] = list
	}
}

// Abort stops the request if it is the one running, because its client has
// gone. False if it isn't running.
func (w *Worker) Abort(id int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil || w.active.id != id {
		return false
	}
	w.active.aborted = true
	w.active.cancel()
	return true
}

func (w *Worker) aborted(id int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active != nil && w.active.id == id && w.active.aborted
}

func (w *Worker) notify(id int64) {
	w.mu.Lock()
	for _, ch := range w.waiters[id] {
		close(ch)
	}
	delete(w.waiters, id)
	w.mu.Unlock()
}

// Status is the run in progress and the request on the GPU, for the summary.
func (w *Worker) Status() (Run, *Current) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var c *Current
	if w.current != nil {
		cc := *w.current
		c = &cc
	}
	return w.run, c
}

// Run works the queue until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	if n, err := w.Store.ResumeRequests(ctx); err != nil {
		w.Log.Error("queue: resume", "err", err)
	} else if n > 0 {
		w.Log.Info("queue: resumed requests left running", "count", n)
	}
	for ctx.Err() == nil {
		if w.Step(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-w.kick:
		case <-time.After(5 * time.Second):
		}
	}
}

// Step runs at most one request; false when there was nothing it could run.
func (w *Worker) Step(ctx context.Context) bool {
	now := w.now()
	queued, err := w.Store.Queued(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.Log.Error("queue: list", "err", err)
		}
		return false
	}
	items := make([]Item, 0, len(queued))
	for _, q := range queued {
		switch {
		case q.Deadline != nil && now.After(*q.Deadline):
			w.finish(ctx, q.ID, false, 0, nil, "missed its deadline")
			continue
		case now.Sub(q.CreatedAt) > MaxWait:
			w.finish(ctx, q.ID, false, 0, nil, "expired: queued for 36 h")
			continue
		}
		items = append(items, Item{ID: q.ID, Model: q.Model, Priority: q.Priority, NotBefore: q.NotBefore,
			Deadline: q.Deadline, CreatedAt: q.CreatedAt})
	}

	w.mu.Lock()
	run := w.run
	w.mu.Unlock()
	if run.Model == "" && w.Probe != nil {
		// After a restart: keep using whatever is already in memory.
		for _, l := range w.Probe.Last().Loaded {
			if w.Models.Fast[l.Model] { // a leftover big model times out by itself
				run = Run{Model: l.Model, Started: now}
				break
			}
		}
	}

	stand, standing := w.StandingIn()
	pick, ok := Pick(stand.withoutWaiting(items, now), run, w.Models, now)
	if !ok {
		if w.lingers(run, now) {
			return false // Run looks again within seconds
		}
		if run.Model != "" && w.Models.IsBig(run.Model) {
			w.unload(ctx, run.Model)
		}
		w.setRun(Run{})
		if standing {
			w.loadStandIn(ctx, stand)
		} else {
			w.keepLoaded(ctx)
		}
		return false
	}
	if !w.machineUp(ctx) {
		return false
	}
	if pick.Model != run.Model || run.Count >= RunMaxCount || now.Sub(run.Started) >= RunMaxTime {
		if run.Model != "" && run.Model != pick.Model && w.Models.IsBig(run.Model) {
			w.unload(ctx, run.Model)
		}
		if pick.Model != run.Model {
			w.Log.Info("queue: switching model", "from", run.Model, "to", pick.Model)
		}
		run = Run{Model: pick.Model, Started: now}
	}
	run.Count++
	w.setRun(run)
	w.exec(ctx, queued[slices.IndexFunc(queued, func(q store.Request) bool { return q.ID == pick.ID })])
	return true
}

// lingers reports whether an idle queue should leave the run's big model in
// memory a little longer. Not once its window has closed: then no request
// for it could run anyway.
func (w *Worker) lingers(run Run, now time.Time) bool {
	return w.Models.IsBig(run.Model) && w.Models.Allowed(run.Model, now) &&
		w.lastOther == run.Model && now.Sub(w.lastOtherAt) < BigLinger
}

func (w *Worker) setRun(r Run) {
	w.mu.Lock()
	w.run = r
	w.mu.Unlock()
}

// machineUp checks the model server, waking the machine if it sleeps.
func (w *Worker) machineUp(ctx context.Context) bool {
	if w.Probe == nil {
		return true
	}
	if w.Probe.Last().State == "up" {
		return true
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	st := w.Probe.Check(cctx)
	cancel()
	if st.State == "up" {
		return true
	}
	if w.Waker != nil {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if s, err := w.Waker.Wake(wctx); err != nil {
			w.Log.Error("queue: wake", "err", err)
		} else if s == "waking" {
			w.Log.Info("queue: waking the GPU machine for queued work")
		}
		cancel()
	}
	return false
}

func sealCtx(id int64, field string) string { return fmt.Sprintf("request:%d:%s", id, field) }

// Seal is the store's seal function for this keyring.
func SealWith(keys *crypto.Keyring) store.Seal {
	return func(id int64, field string, plaintext []byte) (string, error) {
		return keys.Seal(sealCtx(id, field), plaintext)
	}
}

// OpenResult decrypts a fetched result.
func OpenResult(keys *crypto.Keyring, id int64, sealed string) ([]byte, error) {
	return keys.Open(sealCtx(id, "result"), sealed)
}

func (w *Worker) exec(ctx context.Context, q store.Request) {
	timeout := FastTimeout
	if w.Models.IsBig(q.Model) {
		timeout = BigTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Before it is marked running, so that Abort can't miss it.
	w.mu.Lock()
	w.active = &active{id: q.ID, cancel: cancel}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.active = nil
		w.mu.Unlock()
	}()

	sealed, err := w.Store.StartRequest(ctx, q.ID)
	if errors.Is(err, store.ErrNotQueued) {
		return
	}
	if err != nil {
		w.Log.Error("queue: start", "id", q.ID, "err", err)
		return
	}
	w.mu.Lock()
	w.current = &Current{ID: q.ID, App: q.App, Model: q.Model, Started: w.now()}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.current = nil
		w.mu.Unlock()
	}()

	plain, err := w.Keys.Open(sealCtx(q.ID, "body"), sealed)
	if err != nil {
		w.finish(ctx, q.ID, false, 0, nil, "can't read the queued request: "+err.Error())
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(plain, &body); err != nil {
		w.finish(ctx, q.ID, false, 0, nil, "the queued request is not a JSON object")
		return
	}
	model, _ := json.Marshal(q.Model)
	body["model"] = model
	body["stream"] = json.RawMessage("false")
	switch {
	case q.Endpoint == "openai_chat":
	case q.Model == w.Keep.Model:
		w.Keep.keepBody(body)
	default:
		if stand, ok := w.StandingIn(); ok && q.Model == stand.Model && w.Keep.Context > 0 {
			w.Keep.keepBody(body) // the size it was loaded with: another means a reload
		}
		keep := FastKeep
		if w.Models.IsBig(q.Model) {
			keep = BigKeep
		}
		body["keep_alive"] = json.RawMessage(`"` + keep + `"`)
	}
	out, _ := json.Marshal(body)

	req, _ := http.NewRequestWithContext(cctx, http.MethodPost, w.OllamaURL+paths[q.Endpoint], bytes.NewReader(out))
	req.Header.Set("Content-Type", "application/json")
	start := w.now()
	resp, err := w.HTTP.Do(req)
	w.ran(q.Model, q.Endpoint)
	if err != nil {
		switch {
		case ctx.Err() != nil: // shutting down: the request resumes on restart
			_ = w.Store.RequeueRequest(context.Background(), q.ID)
		case w.aborted(q.ID):
			w.finish(ctx, q.ID, false, 0, nil, abandoned(q))
		case errors.Is(cctx.Err(), context.DeadlineExceeded):
			w.finish(ctx, q.ID, false, 0, nil, fmt.Sprintf("timed out after %s", timeout))
		case q.Attempts+1 < MaxAttempts:
			// The machine went away (asleep, rebooting): try again when it's back.
			w.Log.Warn("queue: model server unreachable, requeued", "id", q.ID, "err", err)
			if w.Probe != nil {
				w.Probe.Check(ctx)
			}
			_ = w.Store.RequeueRequest(ctx, q.ID)
		default:
			w.finish(ctx, q.ID, false, 0, nil, "model server unreachable")
		}
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResult+1))
	if err != nil && w.aborted(q.ID) {
		w.finish(ctx, q.ID, false, 0, nil, abandoned(q))
		return
	}
	if err != nil {
		w.finish(ctx, q.ID, false, resp.StatusCode, nil, "reading the reply: "+err.Error())
		return
	}
	if len(data) > MaxResult {
		w.finish(ctx, q.ID, false, resp.StatusCode, nil, "the reply is over 32 MiB")
		return
	}
	res, err := w.Keys.Seal(sealCtx(q.ID, "result"), data)
	if err != nil {
		w.finish(ctx, q.ID, false, resp.StatusCode, nil, "sealing the reply failed")
		return
	}
	if resp.StatusCode != http.StatusOK {
		w.finish(ctx, q.ID, false, resp.StatusCode, &res, ollamaError(resp.StatusCode, data))
		return
	}
	w.Log.Info("queue: done", "id", q.ID, "app", q.App, "model", q.Model, "took", w.now().Sub(start).Round(time.Millisecond))
	w.finish(ctx, q.ID, true, resp.StatusCode, &res, "")
}

// abandoned says how long the app waited, in the queue and while it ran:
// usually the app's own timeout.
func abandoned(q store.Request) string {
	return fmt.Sprintf("app stopped waiting after %s", time.Since(q.CreatedAt).Round(time.Second))
}

// ollamaError is the short form of a model server error, e.g.
// `400: model "x" not found`.
func ollamaError(status int, data []byte) string {
	var e struct {
		Error any `json:"error"`
	}
	msg := ""
	if json.Unmarshal(data, &e) == nil && e.Error != nil {
		switch v := e.Error.(type) {
		case string:
			msg = v
		case map[string]any:
			msg, _ = v["message"].(string)
		}
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Sprintf("%d: %s", status, msg)
}

func (w *Worker) finish(ctx context.Context, id int64, ok bool, status int, res *string, errText string) {
	if err := w.Store.FinishRequest(ctx, id, ok, status, res, errText); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.Log.Error("queue: finish", "id", id, "err", err)
	}
	if !ok {
		w.Log.Warn("queue: failed", "id", id, "error", store.ShortError(errText))
	}
	w.notify(id)
}

// unload asks the model server to drop a big model from memory now.
func (w *Worker) unload(ctx context.Context, model string) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]any{"model": model, "keep_alive": 0})
	req, _ := http.NewRequestWithContext(cctx, http.MethodPost, w.OllamaURL+"/api/generate", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.HTTP.Do(req)
	if err != nil {
		w.Log.Warn("queue: unload", "model", model, "err", err)
		return
	}
	resp.Body.Close()
	w.Log.Info("queue: unloaded big model", "model", model)
}
