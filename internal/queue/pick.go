// Package queue is the GPU queue: it runs apps' model requests on the local
// model server one at a time, keeping requests for the same model together
// so the machine swaps models as rarely as it can.
//
// The scheduling rules (pick.go) are a pure function, so they can be read
// and tested on their own:
//
//   - Priority classes: interactive (a person is waiting) > deadline (has to
//     be done by a time) > bulk (whenever).
//   - Once a model is loaded, its queued requests run back to back, new
//     arrivals included, before anything switches models. A run ends after
//     RunMaxCount requests or RunMaxTime.
//   - A run is interrupted for another model only by an overdue request of a
//     higher class: interactive after InteractiveWait, deadline when its
//     deadline is within DeadlineSoon.
//   - Big models run only inside the big-model window (23:00-06:00 by
//     default); outside it their requests wait.
package queue

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	InteractiveWait = 2 * time.Minute
	DeadlineSoon    = 30 * time.Minute
	RunMaxCount     = 40
	RunMaxTime      = 30 * time.Minute
)

var rank = map[string]int{"interactive": 0, "deadline": 1, "bulk": 2}

// Item is what the scheduler needs to know about a queued request.
type Item struct {
	ID        int64
	Model     string
	Priority  string
	NotBefore *time.Time
	Deadline  *time.Time
	CreatedAt time.Time
}

// Run is the model currently being worked through.
type Run struct {
	Model   string
	Started time.Time
	Count   int
}

// Models says which models may be queued, and which are big.
type Models struct {
	Fast   map[string]bool
	Big    map[string]bool
	Window Window
	Loc    *time.Location
	// Trial: apps (by client name) that may also queue models on neither
	// list, to try them out. Such a model is treated as a big one.
	Trial map[string]bool
}

// TrialName is what a trial model's name may look like, e.g.
// hf.co/org/Model-GGUF:Q4_K_M.
var TrialName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]{0,199}$`)

// Accepts reports whether app may queue model.
func (m Models) Accepts(app, model string) bool {
	return m.Known(model) || (m.Trial[app] && TrialName.MatchString(model))
}

// Window is a daily time range in minutes after midnight; it may wrap
// midnight (23:00-06:00).
type Window struct{ From, To int }

func ParseWindow(s string) (Window, error) {
	a, b, ok := strings.Cut(s, "-")
	var w Window
	var err1, err2 error
	w.From, err1 = hm(a)
	w.To, err2 = hm(b)
	if !ok || err1 != nil || err2 != nil {
		return w, fmt.Errorf("window must look like 23:00-06:00, not %q", s)
	}
	return w, nil
}

func hm(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (w Window) String() string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.From/60, w.From%60, w.To/60, w.To%60)
}

// Open reports whether t (in the window's zone) is inside it.
func (w Window) Open(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	if w.From <= w.To {
		return m >= w.From && m < w.To
	}
	return m >= w.From || m < w.To
}

// Normalize gives a model its tag, as Ollama names it: "x" is "x:latest".
func Normalize(model string) string {
	model = strings.TrimSpace(model)
	if model != "" && !strings.Contains(model, ":") {
		model += ":latest"
	}
	return model
}

func ParseModels(fast, big string) (map[string]bool, map[string]bool) {
	set := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, x := range strings.Split(s, ",") {
			if x = Normalize(x); x != "" {
				m[x] = true
			}
		}
		return m
	}
	return set(fast), set(big)
}

func (m Models) Known(model string) bool { return m.Fast[model] || m.Big[model] }

// IsBig: a big model, or a trial one (only fast models are known small).
func (m Models) IsBig(model string) bool { return !m.Fast[model] }

// Allowed reports whether a model may run now: fast ones at any time, the
// others in the big-model window.
func (m Models) Allowed(model string, now time.Time) bool {
	if m.Fast[model] {
		return true
	}
	loc := m.Loc
	if loc == nil {
		loc = time.Local
	}
	return m.Window.Open(now.In(loc))
}

// effRank is the item's class, with a deadline that is close treated as
// interactive.
func effRank(it Item, now time.Time) int {
	r, ok := rank[it.Priority]
	if !ok {
		r = 2
	}
	if it.Priority == "deadline" && it.Deadline != nil && it.Deadline.Sub(now) <= DeadlineSoon {
		r = 0
	}
	return r
}

// overdue: this request has waited as long as it should for another model's
// run to finish.
func overdue(it Item, now time.Time) bool {
	switch it.Priority {
	case "interactive":
		return now.Sub(it.CreatedAt) >= InteractiveWait
	case "deadline":
		return it.Deadline != nil && it.Deadline.Sub(now) <= DeadlineSoon
	}
	return false
}

func less(a, b Item, now time.Time) bool {
	ra, rb := effRank(a, now), effRank(b, now)
	if ra != rb {
		return ra < rb
	}
	da, db := a.Deadline, b.Deadline
	if (da == nil) != (db == nil) {
		return da != nil
	}
	if da != nil && !da.Equal(*db) {
		return da.Before(*db)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.ID < b.ID
}

// Eligible filters the requests that may run now.
func Eligible(items []Item, m Models, now time.Time) []Item {
	var out []Item
	for _, it := range items {
		if it.NotBefore != nil && it.NotBefore.After(now) {
			continue
		}
		if !m.Allowed(it.Model, now) {
			continue
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j], now) })
	return out
}

// Pick chooses the next request, or false when nothing can run now.
func Pick(items []Item, cur Run, m Models, now time.Time) (Item, bool) {
	el := Eligible(items, m, now)
	if len(el) == 0 {
		return Item{}, false
	}
	best := el[0]
	if cur.Model == "" || cur.Count >= RunMaxCount || now.Sub(cur.Started) >= RunMaxTime {
		return best, true
	}
	for _, it := range el { // el is sorted: the first match is the most urgent
		if it.Model != cur.Model {
			continue
		}
		if best.Model != cur.Model && effRank(best, now) < effRank(it, now) && overdue(best, now) {
			return best, true
		}
		return it, true
	}
	return best, true
}
