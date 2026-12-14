package release

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChecker(t *testing.T) {
	answer, code := "", 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/app" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.WriteHeader(code)
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	ctx := context.Background()

	c := &Checker{Version: "v1.0.0", Repo: "https://github.com/x/y", Command: "update.sh --version {version}"}
	c.Run(ctx, nil) // returns: there is nobody to ask
	if n := c.Notice(); n.Version != "v1.0.0" || n.Latest != "" || n.Command != "" || n.Notes != "https://github.com/x/y/releases" {
		t.Fatalf("no updater: %+v", n)
	}

	c.URL, c.Token = srv.URL+"/", "tok"
	ask := func(a string, status int) (Notice, error) {
		answer, code = a, status
		err := c.check(ctx)
		return c.Notice(), err
	}
	newer := `{"latest":"v1.1.0","update_available":true,"release_url":"https://github.com/x/y/releases/tag/v1.1.0"}`
	if n, err := ask(newer, 200); err != nil || n.Latest != "v1.1.0" || n.Command != "update.sh --version v1.1.0" || n.Notes != "https://github.com/x/y/releases/tag/v1.1.0" {
		t.Fatalf("%+v %v", n, err)
	}
	if n, err := ask("", 502); err == nil || n.Latest != "v1.1.0" {
		t.Fatalf("a failed check must keep the last answer: %+v %v", n, err)
	}
	if n, err := ask(`{"latest":"v1.0.0","update_available":false}`, 200); err != nil || n.Latest != "" || n.Command != "" {
		t.Fatalf("up to date: %+v %v", n, err)
	}
	if n, _ := ask(`{"latest":"v2; rm -rf /","update_available":true}`, 200); n.Latest != "" || n.Command != "" {
		t.Fatalf("not a version: %+v", n)
	}
	if n, _ := ask(`{"latest":"v1.1.0","update_available":true,"release_url":"javascript:alert(1)"}`, 200); n.Notes != "https://github.com/x/y/releases" {
		t.Fatalf("not a web link: %+v", n)
	}
}
