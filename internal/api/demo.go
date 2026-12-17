package api

import (
	"slices"
	"sync"
	"time"

	"model-hub/internal/probe"
	"model-hub/internal/queue"
	"model-hub/internal/store"
)

// Demo serves a synthetic summary to "demo" clients, so a screen can be
// built and its buttons tried without real jobs. A rerun goes queued ->
// running (5 s) -> done (20 s) and drops off the list; Run now empties the
// backlog after 20 s. Everything resets after 10 minutes without a request.
type Demo struct {
	mu      sync.Mutex
	reruns  map[int64]demoRerun
	gone    map[int64]bool // dismissed
	runNow  time.Time
	lastHit time.Time
}

type demoRerun struct {
	where string
	at    time.Time
}

func NewDemo() *Demo { return &Demo{reruns: map[int64]demoRerun{}, gone: map[int64]bool{}} }

type demoFailure struct {
	id       int64
	kind     string
	provider string
	model    string
	err      string
	ago      time.Duration
}

var demoFailures = []demoFailure{
	{412, "sort", "ollama", "qwen3.5:4b", "model timeout", 16 * time.Minute},
	{371, "sort", "ollama", "gemma4:26b", "PC asleep", 19 * time.Hour},
	{358, "sort", "claude", "claude-opus-5-5", "cloud rate limited", 2 * 24 * time.Hour},
	{344, "sort", "ollama", "qwen3.5:4b", "bad JSON from the model", 3 * 24 * time.Hour},
}

func (d *Demo) touch(now time.Time) {
	if now.Sub(d.lastHit) > 10*time.Minute {
		d.reruns = map[int64]demoRerun{}
		d.gone = map[int64]bool{}
		d.runNow = time.Time{}
	}
	d.lastHit = now
}

func (d *Demo) Summary(now time.Time) Summary {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.touch(now)
	now = now.Truncate(time.Second)
	sum := Summary{GeneratedAt: now, WindowHours: 24,
		Counts:  store.Counts{Ran: 37, Done: 34, Failed: 2, Running: 1},
		ByApp:   []store.AppCount{{App: "capture", Ran: 31, Failed: 2}, {App: "newspaper", Ran: 6}},
		Running: []RunningJob{}, Failed: []FailedJob{},
	}
	started := now.Add(-7 * time.Second)
	sum.Running = append(sum.Running, RunningJob{ID: 415, App: "capture", Kind: "sort", Provider: "ollama",
		Model: "qwen3.5:4b", State: "running", StartedAt: &started})
	for _, f := range demoFailures {
		if d.gone[f.id] {
			continue
		}
		at := now.Add(-f.ago)
		fj := FailedJob{ID: f.id, App: "capture", Kind: f.kind, Provider: f.provider, Model: f.model,
			Error: f.err, FailedAt: &at, CanRerun: CanRerun{Local: true, Cloud: true}}
		if r, ok := d.reruns[f.id]; ok {
			age := now.Sub(r.at)
			if age >= 20*time.Second {
				sum.Counts.Ran++
				sum.Counts.Done++
				continue // resolved
			}
			st := "queued"
			if age >= 5*time.Second {
				st = "running"
				sum.Counts.Running++
			}
			fj.Rerun = &store.RerunState{State: st, Where: r.where, RequestedAt: r.at}
		}
		sum.Failed = append(sum.Failed, fj)
	}
	sum.Endpoints = []Endpoint{
		{ID: "pc-ollama", Name: "PC GPU", Provider: "ollama", State: "up",
			Loaded: &[]probe.Loaded{{Model: "qwen3.5:4b", VRAMGB: 3.9}}, CheckedAt: now},
		{ID: "claude", Name: "Claude", Provider: "claude", State: "ready", Model: "claude-opus-5-5", CheckedAt: now},
	}
	oldest := now.Add(-5 * time.Hour)
	sum.Waiting = Waiting{Captures: 3, OldestAt: &oldest}
	if !d.runNow.IsZero() {
		if now.Sub(d.runNow) >= 20*time.Second {
			sum.Waiting = Waiting{}
		} else {
			at := d.runNow.Truncate(time.Second)
			sum.Waiting.RunRequestedAt = &at
		}
	}
	// The GPU queue: the fast model working through a run, two big-model
	// requests held for the night.
	q1, q2 := now.Add(-40*time.Second), now.Add(-3*time.Hour)
	sum.Queue = &QueueSummary{Waiting: 4,
		Models: []QueueModel{
			{Model: "qwen3.5:4b", Size: "fast", Waiting: 2, OldestAt: &q1},
			{Model: "qwen3.5:35b", Size: "big", Waiting: 2, OldestAt: &q2, Held: "big_model_window"},
		},
		Current:   &queue.Current{ID: 9001, App: "capture", Model: "qwen3.5:4b", Started: now.Add(-4 * time.Second)},
		Run:       &QueueRun{Model: "qwen3.5:4b", Since: now.Add(-3 * time.Minute), Count: 5},
		BigWindow: QueueBigWindow{From: "23:00", To: "06:00", Open: false},
	}
	return sum
}

func (d *Demo) Rerun(now time.Time, id int64, where string) (store.RerunState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.touch(now)
	known := false
	for _, f := range demoFailures {
		known = known || f.id == id
	}
	if !known {
		return store.RerunState{}, store.ErrNotFound
	}
	if r, ok := d.reruns[id]; ok {
		if now.Sub(r.at) >= 20*time.Second {
			return store.RerunState{}, store.ErrResolved
		}
		return store.RerunState{}, store.ErrAlreadyRerunning
	}
	d.reruns[id] = demoRerun{where: where, at: now}
	return store.RerunState{State: "queued", Where: where, RequestedAt: now.Truncate(time.Second)}, nil
}

// Dismiss takes the jobs off the list, except one that is being rerun.
func (d *Demo) Dismiss(now time.Time, ids []int64) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.touch(now)
	n := 0
	for _, f := range demoFailures {
		if _, rerun := d.reruns[f.id]; !rerun && !d.gone[f.id] && slices.Contains(ids, f.id) {
			d.gone[f.id] = true
			n++
		}
	}
	return n
}

func (d *Demo) RunNow(now time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.touch(now)
	if !d.runNow.IsZero() {
		if now.Sub(d.runNow) >= 20*time.Second {
			return store.ErrNothingWaiting
		}
		return nil
	}
	d.runNow = now
	return nil
}
