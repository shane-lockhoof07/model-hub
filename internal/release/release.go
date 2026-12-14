// Package release says which version of the app runs, and whether app-updater
// (github.com/shane-lockhoof07/updater) knows a newer one. It only reads: this
// app has no sign-in, so it offers no button, just how to update by hand.
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Notice is what people see.
type Notice struct {
	Version string `json:"version"`
	// Latest is the newer version, empty when there is none (or no updater).
	Latest string `json:"latest,omitempty"`
	// Command is this install's way to get it.
	Command string `json:"command,omitempty"`
	// Notes links to what changed, or to all releases.
	Notes string `json:"notes_url"`
	// Guide links to how to update.
	Guide string `json:"guide_url"`
}

// Checker keeps a Notice up to date. Without a URL and token it only knows the
// version.
type Checker struct {
	Version    string // the version of this build
	Repo       string // https://github.com/owner/name
	URL, Token string
	Command    string // {version} is filled in

	mu     sync.Mutex
	latest string
	notes  string
}

var version = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func (c *Checker) Notice() Notice {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := Notice{Version: c.Version, Latest: c.latest, Notes: c.Repo + "/releases", Guide: c.Repo + "#update"}
	if c.latest != "" {
		n.Command = strings.ReplaceAll(c.Command, "{version}", c.latest)
		if c.notes != "" {
			n.Notes = c.notes
		}
	}
	return n
}

// Run asks the updater now and then, until ctx ends. failed hears why it
// couldn't; the last answer stays.
func (c *Checker) Run(ctx context.Context, failed func(error)) {
	if c.URL == "" || c.Token == "" {
		return
	}
	for {
		wait := 10 * time.Minute
		if err := c.check(ctx); err != nil && ctx.Err() == nil {
			failed(err)
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

var client = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Checker) check(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.URL, "/")+"/v1/app", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the updater answered %s", resp.Status)
	}
	var st struct {
		Latest    string `json:"latest"`
		Available bool   `json:"update_available"`
		URL       string `json:"release_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&st); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.latest, c.notes = "", ""
	// Both are shown, one as a command to copy and one as a link.
	if st.Available && version.MatchString(st.Latest) {
		c.latest = st.Latest
		if strings.HasPrefix(st.URL, "https://") {
			c.notes = st.URL
		}
	}
	return nil
}
