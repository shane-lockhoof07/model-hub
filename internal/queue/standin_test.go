package queue

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"model-hub/internal/probe"
)

func TestWhatWaitsForAStandIn(t *testing.T) {
	now := at(18, 0)
	s := StandIn{Model: "small:4b", App: "cook", Until: now.Add(10 * time.Minute)}
	far, near := now.Add(3*time.Hour), now.Add(20*time.Minute)
	for name, c := range map[string]struct {
		it   Item
		want bool
	}{
		"its own":           {item(1, "small:4b", "bulk", now), false},
		"bulk":              {item(1, "keep:26b", "bulk", now.Add(-time.Hour)), true},
		"a person":          {item(1, "keep:26b", "interactive", now), true},
		"a person, by now":  {item(1, "keep:26b", "interactive", now.Add(-InteractiveWait)), false},
		"a far deadline":    {Item{Model: "keep:26b", Priority: "deadline", Deadline: &far, CreatedAt: now}, true},
		"a deadline nearby": {Item{Model: "keep:26b", Priority: "deadline", Deadline: &near, CreatedAt: now}, false},
	} {
		if got := s.Waits(c.it, now); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if s.Waits(item(1, "keep:26b", "bulk", now), s.Until) || (StandIn{}).Waits(item(1, "keep:26b", "bulk", now), now) {
		t.Error("nothing waits once it is over")
	}
}

func TestAStandInComesAndGoes(t *testing.T) {
	type load struct {
		Model     string
		KeepAlive any `json:"keep_alive"`
		Options   struct {
			NumCtx int `json:"num_ctx"`
		}
	}
	var loads []load
	loaded := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			ms := []map[string]any{}
			for _, n := range loaded {
				ms = append(ms, map[string]any{"name": n})
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"models": ms})
			return
		}
		var l load
		_ = json.NewDecoder(r.Body).Decode(&l)
		loads, loaded = append(loads, l), []string{l.Model}
		_, _ = rw.Write([]byte("{}"))
	}))
	defer srv.Close()
	now := at(18, 0)
	ctx := context.Background()
	w := &Worker{OllamaURL: srv.URL, Probe: probe.NewOllama(srv.URL), HTTP: srv.Client(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		Models: Models{Fast: map[string]bool{"keep:26b": true, "small:4b": true}},
		Keep:   Keep{Model: "keep:26b", Context: 16384}}
	w.Probe.Check(ctx)
	// What an idle queue does.
	idle := func(name, last string, want int) {
		t.Helper()
		if s, ok := w.StandingIn(); ok {
			w.loadStandIn(ctx, s)
		} else {
			w.keepLoaded(ctx)
		}
		if len(loads) != want || loads[want-1].Model != last {
			t.Fatalf("%s: %+v, want %d and %s last", name, loads, want, last)
		}
	}
	idle("the usual", "keep:26b", 1)

	if _, err := w.SetStandIn("cook", "other:9b", time.Minute); err != ErrNotFast {
		t.Error(err)
	}
	if s, err := w.SetStandIn("cook", "small:4b", 10*time.Minute); err != nil || !s.Until.Equal(now.Add(10*time.Minute)) {
		t.Fatal(s, err)
	}
	if _, err := w.SetStandIn("else", "small:4b", time.Minute); err != ErrStandIn {
		t.Error(err)
	}
	idle("it is loaded at once", "small:4b", 2)
	if l := loads[1]; l.KeepAlive != FastKeep || l.Options.NumCtx != 16384 {
		t.Errorf("%+v", l)
	}
	idle("once", "small:4b", 2)

	// Somebody else's request pushed it out: back after a moment.
	w.ran("keep:26b", "chat")
	loaded = []string{"keep:26b"}
	w.Probe.Check(ctx)
	idle("another may follow", "small:4b", 2)
	now = now.Add(standInIdle)
	idle("back", "small:4b", 3)

	// Renewed while the person is there, and told to stay before Ollama drops it.
	now = now.Add(9 * time.Minute)
	if _, err := w.SetStandIn("cook", "small:4b", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	idle("told to stay", "small:4b", 4)

	now = now.Add(8 * time.Minute) // ten since the last renewal
	idle("the usual one again", "keep:26b", 5)
	if loads[4].KeepAlive != float64(-1) {
		t.Errorf("%+v", loads[4])
	}

	if _, err := w.SetStandIn("cook", "small:4b", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	idle("again", "small:4b", 6)
	w.EndStandIn("else")
	idle("not theirs to end", "small:4b", 6)
	w.EndStandIn("cook")
	idle("ended", "keep:26b", 7)
}
