// Package probe watches the local model server (Ollama): is the machine
// awake, is Ollama answering, and which models are in memory.
package probe

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Loaded struct {
	Model  string  `json:"model"`
	VRAMGB float64 `json:"vram_gb"`
}

type Status struct {
	State     string    `json:"state"` // up | asleep | down
	Loaded    []Loaded  `json:"loaded"`
	CheckedAt time.Time `json:"checked_at"`
	Detail    string    `json:"-"`
}

type Ollama struct {
	URL     string
	Client  *http.Client
	Timeout time.Duration

	mu   sync.RWMutex
	last Status
}

func NewOllama(url string) *Ollama {
	return &Ollama{URL: strings.TrimRight(url, "/"), Client: &http.Client{}, Timeout: 3 * time.Second,
		last: Status{State: "down", Loaded: []Loaded{}, Detail: "not checked yet"}}
}

// Last is the most recent check.
func (o *Ollama) Last() Status {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.last
}

// Run checks every `every` until ctx ends.
func (o *Ollama) Run(ctx context.Context, every time.Duration) {
	o.Check(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.Check(ctx)
		}
	}
}

// Check asks Ollama what it has loaded. No answer at all means the machine
// is asleep (or off); a refusal or an error means it's awake but Ollama
// isn't serving.
func (o *Ollama) Check(ctx context.Context) Status {
	s := o.check(ctx)
	s.CheckedAt = time.Now()
	o.mu.Lock()
	o.last = s
	o.mu.Unlock()
	return s
}

func (o *Ollama) check(ctx context.Context) Status {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.URL+"/api/ps", nil)
	if err != nil {
		return Status{State: "down", Loaded: []Loaded{}, Detail: err.Error()}
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return Status{State: classify(err), Loaded: []Loaded{}, Detail: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Status{State: "down", Loaded: []Loaded{}, Detail: resp.Status}
	}
	var ps struct {
		Models []struct {
			Name     string `json:"name"`
			SizeVRAM int64  `json:"size_vram"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ps); err != nil {
		return Status{State: "down", Loaded: []Loaded{}, Detail: "unreadable /api/ps: " + err.Error()}
	}
	out := Status{State: "up", Loaded: []Loaded{}}
	for _, m := range ps.Models {
		out.Loaded = append(out.Loaded, Loaded{Model: m.Name, VRAMGB: math.Round(float64(m.SizeVRAM)/1e8) / 10})
	}
	return out
}

func classify(err error) string {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "down" // the machine answered: Ollama isn't listening
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "asleep"
	}
	return "down"
}
