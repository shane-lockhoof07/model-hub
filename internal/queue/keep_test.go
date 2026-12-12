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

func TestKeepBody(t *testing.T) {
	k := Keep{Model: "big:26b", Context: 16384}
	for in, want := range map[string]float64{
		`{}`:                            16384,
		`{"options":null}`:              16384,
		`{"options":{"num_ctx":4096}}`:  16384,
		`{"options":{"num_ctx":32768}}`: 32768,
	} {
		var body map[string]json.RawMessage
		_ = json.Unmarshal([]byte(in), &body)
		k.keepBody(body)
		var opts map[string]float64
		if err := json.Unmarshal(body["options"], &opts); err != nil || opts["num_ctx"] != want {
			t.Errorf("%s: options %s, want num_ctx %v", in, body["options"], want)
		}
		if string(body["keep_alive"]) != "-1" {
			t.Errorf("%s: keep_alive %s", in, body["keep_alive"])
		}
	}
	body := map[string]json.RawMessage{"options": json.RawMessage(`{"temperature":0}`)}
	k.keepBody(body)
	if string(body["options"]) != `{"num_ctx":16384,"temperature":0}` {
		t.Errorf("other options must stay: %s", body["options"])
	}
}

func TestNewKeepNeedsAFastModel(t *testing.T) {
	m := Models{Fast: map[string]bool{"a:1b": true}, Big: map[string]bool{"b:30b": true}}
	if _, err := NewKeep("b:30b", 16384, m); err == nil {
		t.Error("a night-only model was accepted")
	}
	if k, err := NewKeep("a:1b", 16384, m); err != nil || k.Model != "a:1b" {
		t.Errorf("%+v %v", k, err)
	}
}

func TestKeepLoaded(t *testing.T) {
	loaded, loads := []string{}, 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			ms := []map[string]any{}
			for _, n := range loaded {
				ms = append(ms, map[string]any{"name": n})
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"models": ms})
			return
		}
		loads++
		loaded = []string{"keep:26b"}
		_, _ = rw.Write([]byte("{}"))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	w := &Worker{OllamaURL: srv.URL, Probe: probe.NewOllama(srv.URL), HTTP: srv.Client(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		Keep: Keep{Model: "keep:26b", Context: 16384}}
	step := func(name string, want int) {
		t.Helper()
		w.keepLoaded(ctx)
		if loads != want {
			t.Fatalf("%s: %d loads, want %d", name, loads, want)
		}
	}

	step("machine not seen up yet", 0)
	w.Probe.Check(ctx)
	step("nothing in memory", 1)
	step("already held", 1)

	w.ran("keep:26b", "openai_chat")
	step("held again after an OpenAI-style call", 2)

	w.ran("other:9b", "chat")
	loaded = []string{"other:9b"}
	w.Probe.Check(ctx)
	step("another model just ran", 2)
	now = now.Add(KeepIdle)
	step("the queue has been idle", 3)

	loaded = []string{"stranger:4b"}
	w.Probe.Check(ctx)
	now = now.Add(time.Hour)
	step("someone else's model is left alone", 3)
}
