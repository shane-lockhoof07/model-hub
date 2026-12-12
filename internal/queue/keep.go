package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Keep is the model that stays in memory between requests, so the next one
// answers at once. Ollama reloads a model whenever the context size it is
// asked for changes, and for a large model on a small GPU that takes
// minutes, so every call to it uses one size.
type Keep struct {
	Model   string // "" keeps none
	Context int    // the size every call gets; a request may ask for more
}

const (
	// KeepIdle is how long the queue waits after another model's last
	// request before bringing the kept one back: a few requests for that
	// model in a row should not each pay for a reload.
	KeepIdle  = 2 * time.Minute
	keepRetry = 5 * time.Minute // after a failed load
)

// NewKeep checks the settings. The kept model must be one the queue serves
// at any time: a night-only model would be held while it sat in memory.
func NewKeep(model string, size int, m Models) (Keep, error) {
	if model == "" {
		return Keep{}, nil
	}
	model = Normalize(model)
	if !m.Fast[model] {
		return Keep{}, fmt.Errorf("%s is not one of the fast models", model)
	}
	if size < 2048 {
		return Keep{}, fmt.Errorf("context %d is too small", size)
	}
	return Keep{Model: model, Context: size}, nil
}

// keepBody holds a native call to the kept model to the shared context size
// and leaves it in memory afterwards.
func (k Keep) keepBody(body map[string]json.RawMessage) {
	body["keep_alive"] = json.RawMessage("-1")
	opts := map[string]json.RawMessage{}
	if raw, ok := body["options"]; ok && json.Unmarshal(raw, &opts) != nil {
		return // not an object: let the model server refuse it
	}
	if opts == nil { // "options": null
		opts = map[string]json.RawMessage{}
	}
	var asked int
	_ = json.Unmarshal(opts["num_ctx"], &asked)
	opts["num_ctx"], _ = json.Marshal(max(asked, k.Context))
	body["options"], _ = json.Marshal(opts)
}

// ran notes what a request did to the model server's memory.
func (w *Worker) ran(model, endpoint string) {
	if model == w.Keep.Model {
		// The OpenAI-style endpoint takes no keep_alive, so the model would
		// go after Ollama's own default: ask again when the queue is idle.
		w.keepHeld = endpoint != "openai_chat"
		return
	}
	w.keepHeld = false
	w.lastOther, w.lastOtherAt = model, w.now()
}

// keepLoaded brings the kept model back when the queue has nothing to do.
// It never wakes the machine, and leaves alone a model that something other
// than this queue has loaded.
func (w *Worker) keepLoaded(ctx context.Context) {
	if w.Keep.Model == "" || w.Probe == nil || w.now().Before(w.keepNext) {
		return
	}
	st := w.Probe.Last()
	if st.State != "up" {
		return
	}
	loaded := false
	for _, l := range st.Loaded {
		switch l.Model {
		case w.Keep.Model:
			loaded = true
		case w.lastOther:
		default:
			return
		}
	}
	if loaded && w.keepHeld {
		return
	}
	if !loaded && w.lastOther != "" && w.now().Sub(w.lastOtherAt) < KeepIdle {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, FastTimeout)
	defer cancel()
	b, _ := json.Marshal(map[string]any{"model": w.Keep.Model, "keep_alive": -1,
		"options": map[string]any{"num_ctx": w.Keep.Context}})
	req, _ := http.NewRequestWithContext(cctx, http.MethodPost, w.OllamaURL+"/api/generate", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	start := w.now()
	resp, err := w.HTTP.Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	}
	if err != nil {
		w.keepNext = w.now().Add(keepRetry)
		w.Log.Warn("queue: loading the kept model", "model", w.Keep.Model, "err", err)
		return
	}
	w.keepHeld = true
	w.Log.Info("queue: kept model in memory", "model", w.Keep.Model, "took", w.now().Sub(start).Round(time.Millisecond))
	w.Probe.Check(ctx)
}
