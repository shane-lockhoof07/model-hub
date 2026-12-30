package queue

import (
	"context"
	"errors"
	"time"
)

// StandIn is a fast model that an app has kept in memory for a while in the
// kept model's place, because a person is about to use it: a small one
// answers sooner, once it is loaded. The app renews it while the person is
// there. When it runs out the kept model comes back, so an app that
// disappears leaves nothing behind.
type StandIn struct {
	Model string    `json:"model"`
	App   string    `json:"app"`
	Until time.Time `json:"until"`
}

const (
	StandInMax = 30 * time.Minute // at a time; an app may renew it
	// standInIdle is how long the queue is idle before a stand-in that
	// another request pushed out is loaded again.
	standInIdle = 20 * time.Second
	// standInHeld: its keep_alive is FastKeep and not for ever, so that it
	// also goes when this service isn't there to see to it. It is told to
	// stay again well before that.
	standInHeld = 10 * time.Minute
)

var (
	ErrNotFast = errors.New("only a fast model can stand in")
	ErrStandIn = errors.New("another app has a stand-in")
)

// SetStandIn has a model stand in for d, or for d from now if it does already.
func (w *Worker) SetStandIn(app, model string, d time.Duration) (StandIn, error) {
	model = Normalize(model)
	if !w.Models.Fast[model] {
		return StandIn{}, ErrNotFast
	}
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.standIn.App != app && now.Before(w.standIn.Until) {
		return w.standIn, ErrStandIn
	}
	w.standIn = StandIn{Model: model, App: app, Until: now.Add(min(d, StandInMax))}
	return w.standIn, nil
}

// EndStandIn ends an app's stand-in before its time.
func (w *Worker) EndStandIn(app string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.standIn.App == app {
		w.standIn = StandIn{}
	}
}

// StandingIn is the stand-in, if there is one now.
func (w *Worker) StandingIn() (StandIn, bool) {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.standIn, now.Before(w.standIn.Until)
}

// Waits reports whether a request waits for the stand-in to end. Bulk work
// does, and work with a deadline until that is near. A person waits as long
// as for any other model's run.
func (s StandIn) Waits(it Item, now time.Time) bool {
	return now.Before(s.Until) && it.Model != s.Model && !overdue(it, now)
}

// withoutWaiting drops the requests that wait for the stand-in to end.
func (s StandIn) withoutWaiting(items []Item, now time.Time) []Item {
	out := items[:0:0]
	for _, it := range items {
		if !s.Waits(it, now) {
			out = append(out, it)
		}
	}
	return out
}

// loadStandIn loads the stand-in, or tells it to stay, when the queue has
// nothing to do. Somebody is waiting for it, so it wakes the machine.
func (w *Worker) loadStandIn(ctx context.Context, s StandIn) {
	now := w.now()
	if w.Probe == nil || now.Before(w.standNext) || !w.machineUp(ctx) {
		return
	}
	loaded := false
	for _, l := range w.Probe.Last().Loaded {
		switch l.Model {
		case s.Model:
			loaded = true
		case w.Keep.Model, w.lastOther, w.stood:
		default:
			return // not this queue's: leave it alone
		}
	}
	if loaded && w.stood == s.Model && now.Sub(w.stoodAt) < standInHeld {
		return
	}
	if !loaded && now.Sub(w.pushedAt) < standInIdle {
		return
	}
	w.stood = s.Model
	if err := w.load(ctx, Keep{Model: s.Model, Context: w.Keep.Context}, FastKeep); err != nil {
		w.standNext = now.Add(time.Minute)
		return
	}
	w.stoodAt, w.keepHeld = w.now(), false
}
