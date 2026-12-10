package probe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// WakeWindow is how long the machine is reported "waking" after a packet:
// resuming from sleep and Ollama answering again takes well under a minute
// on a desktop; three is generous.
const WakeWindow = 3 * time.Minute

// Waker asks the node's wake helper to send a Wake-on-LAN packet, and
// watches the model server closely until it answers.
type Waker struct {
	URL    string // e.g. http://10.42.0.1:9099/wake
	Token  string
	HTTP   *http.Client
	Ollama *Ollama

	mu       sync.Mutex
	sentAt   time.Time
	watching bool
}

var ErrWakeFailed = errors.New("wake_failed")

func NewWaker(url, token string, o *Ollama) *Waker {
	return &Waker{URL: url, Token: token, HTTP: &http.Client{Timeout: 5 * time.Second}, Ollama: o}
}

// Waking reports whether a packet went out recently and the machine hasn't
// answered since.
func (w *Waker) Waking(now time.Time) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.sentAt.IsZero() && now.Sub(w.sentAt) < WakeWindow
}

// Wake returns "up" if the model server already answers; otherwise it sends
// a packet (at most one a minute) and returns "waking".
func (w *Waker) Wake(ctx context.Context) (string, error) {
	if w.Ollama.Last().State == "up" {
		return "up", nil
	}
	// A fresh look first: the last check may be 30 s old.
	if w.Ollama.Check(ctx).State == "up" {
		return "up", nil
	}
	w.mu.Lock()
	recent := !w.sentAt.IsZero() && time.Since(w.sentAt) < time.Minute
	w.mu.Unlock()
	if recent {
		return "waking", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrWakeFailed, err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("%w: helper said %s", ErrWakeFailed, resp.Status)
	}
	w.mu.Lock()
	w.sentAt = time.Now()
	start := !w.watching
	w.watching = true
	w.mu.Unlock()
	if start {
		go w.watch()
	}
	return "waking", nil
}

// watch checks every 5 s until the machine answers or the window closes,
// so "waking" turns into "up" quickly.
func (w *Waker) watch() {
	defer func() { w.mu.Lock(); w.watching = false; w.mu.Unlock() }()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		st := w.Ollama.Check(ctx)
		cancel()
		if st.State == "up" {
			w.mu.Lock()
			w.sentAt = time.Time{}
			w.mu.Unlock()
			return
		}
		if !w.Waking(time.Now()) {
			return
		}
	}
}
