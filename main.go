// model-hub: one place that knows what the home's AI models are doing.
//
// Apps report their AI jobs here; screens read a summary (ran, failed,
// what's loaded on the GPU) and ask for failed jobs to be rerun, locally or
// in the cloud. It grows into the queue that hands out the GPU.
//
// Settings (environment):
//
//	MODELHUB_DATABASE_URL  postgres://user:pass@host:5432/db?sslmode=disable   (required)
//	MODELHUB_ADDR          listen address (default :8080). Cluster-internal: never publish it.
//	MODELHUB_OLLAMA_URL    the local model server to watch, e.g. http://192.168.1.20:11434 (optional)
//	MODELHUB_WAKE_URL      the node's wake helper, e.g. http://10.42.0.1:9099/wake (optional; host/)
//	MODELHUB_WAKE_TOKEN    its token (set by host/install-wake-helper.sh)
//	MODELHUB_BODY_KEYS     "1:<base64 32 bytes>": seals queued requests; with
//	                       MODELHUB_OLLAMA_URL, turns the GPU queue on
//	MODELHUB_FAST_MODELS   models the queue serves at any time, e.g. qwen3.5:4b,qwen3.5:9b
//	MODELHUB_BIG_MODELS    models it serves only in the big-model window
//	MODELHUB_BIG_WINDOW    that window, local time (default 23:00-06:00)
//	MODELHUB_TRIAL_APPS    clients (by name) that may also queue models on neither
//	                       list, to try them out, e.g. model-bench; such a model
//	                       is treated as a big one (optional)
//	MODELHUB_KEEP_MODEL    a fast model to keep in memory all the time; the machine
//	                       stays awake while it is (optional)
//	MODELHUB_KEEP_CONTEXT  the context size every call to it gets (default 16384). Set
//	                       OLLAMA_CONTEXT_LENGTH to the same on the machine: calls through
//	                       /v1 can't carry a size, and a different one means a reload.
//	MODELHUB_UPDATER_URL, MODELHUB_UPDATER_TOKEN
//	                       an app-updater to ask about new releases (optional)
//	MODELHUB_UPDATE_COMMAND
//	                       how to update this install, shown with a new release;
//	                       {version} is filled in
//	TZ                     time zone for timestamps (default: the system's)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"model-hub/internal/api"
	"model-hub/internal/crypto"
	"model-hub/internal/probe"
	"model-hub/internal/queue"
	"model-hub/internal/release"
	"model-hub/internal/store"
)

// version is set when a release is built (-ldflags "-X main.version=v1.2.3").
var version = "dev"

const usage = `model-hub: the home's AI job log

  model-hub serve                                   run the service
  model-hub migrate                                 apply database migrations and exit
  model-hub client-add <name> --role app|viewer|demo
                                                    make a client token (shown once)
        app     an app that runs AI jobs: reports them, picks up reruns
        viewer  a screen: reads the summary, asks for reruns and "run now"
        demo    a viewer that gets synthetic data (for building screens)
  model-hub clients                                 list clients
  model-hub client-revoke <name>
  model-hub version
`

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Print(usage)
		return
	}
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	url := os.Getenv("MODELHUB_DATABASE_URL")
	if url == "" {
		fail(errors.New("MODELHUB_DATABASE_URL is not set"))
	}
	st, err := store.Open(ctx, url)
	if err != nil {
		fail(err)
	}
	defer st.Close()

	switch cmd {
	case "migrate":
		fmt.Println("schema up to date")
	case "serve":
		err = serve(ctx, log, st)
	case "client-add":
		err = clientAdd(ctx, st, args)
	case "clients":
		err = clients(ctx, st)
	case "client-revoke":
		if len(args) != 1 {
			err = errors.New("usage: model-hub client-revoke <name>")
		} else if err = st.RevokeApp(ctx, args[0]); err == nil {
			fmt.Println("revoked", args[0])
		}
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fail(err)
	}
}

func serve(ctx context.Context, log *slog.Logger, st *store.Store) error {
	rel := &release.Checker{Version: version, Repo: "https://github.com/shane-lockhoof07/model-hub",
		URL: os.Getenv("MODELHUB_UPDATER_URL"), Token: os.Getenv("MODELHUB_UPDATER_TOKEN"),
		Command: os.Getenv("MODELHUB_UPDATE_COMMAND")}
	go rel.Run(ctx, func(err error) { log.Warn("asking the updater", "err", err) })
	srv := &api.Server{Store: st, Demo: api.NewDemo(), Log: log, Release: rel.Notice}
	if u := os.Getenv("MODELHUB_OLLAMA_URL"); u != "" {
		srv.Ollama = probe.NewOllama(u)
		go srv.Ollama.Run(ctx, 30*time.Second)
		if wu, wt := os.Getenv("MODELHUB_WAKE_URL"), os.Getenv("MODELHUB_WAKE_TOKEN"); wu != "" && wt != "" {
			srv.Waker = probe.NewWaker(wu, wt, srv.Ollama)
			log.Info("wake-on-LAN enabled", "helper", wu)
		}
		w, err := newQueue(st, srv, u, log)
		if err != nil {
			return err
		}
		if w != nil {
			srv.Queue = w
			go w.Run(ctx)
		}
	}
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if err := st.Prune(ctx); err != nil && ctx.Err() == nil {
				log.Error("prune", "err", err)
			}
			if err := st.PruneRequests(ctx); err != nil && ctx.Err() == nil {
				log.Error("prune requests", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	addr := os.Getenv("MODELHUB_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "version", version, "addr", addr)
		errc <- hs.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

// newQueue builds the GPU queue from the environment; nil when it is off.
func newQueue(st *store.Store, srv *api.Server, ollamaURL string, log *slog.Logger) (*queue.Worker, error) {
	spec := os.Getenv("MODELHUB_BODY_KEYS")
	if spec == "" {
		log.Info("GPU queue off: MODELHUB_BODY_KEYS is not set")
		return nil, nil
	}
	keys, err := crypto.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("MODELHUB_BODY_KEYS: %w", err)
	}
	fast, big := queue.ParseModels(os.Getenv("MODELHUB_FAST_MODELS"), os.Getenv("MODELHUB_BIG_MODELS"))
	if len(fast)+len(big) == 0 {
		return nil, errors.New("the GPU queue needs MODELHUB_FAST_MODELS and/or MODELHUB_BIG_MODELS")
	}
	win := os.Getenv("MODELHUB_BIG_WINDOW")
	if win == "" {
		win = "23:00-06:00"
	}
	w, err := queue.ParseWindow(win)
	if err != nil {
		return nil, fmt.Errorf("MODELHUB_BIG_WINDOW: %w", err)
	}
	m := queue.Models{Fast: fast, Big: big, Window: w, Loc: time.Local, Trial: map[string]bool{}}
	for _, a := range strings.Split(os.Getenv("MODELHUB_TRIAL_APPS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			m.Trial[a] = true
		}
	}
	size := 16384
	if v := os.Getenv("MODELHUB_KEEP_CONTEXT"); v != "" {
		if size, err = strconv.Atoi(v); err != nil {
			return nil, fmt.Errorf("MODELHUB_KEEP_CONTEXT: %w", err)
		}
	}
	keep, err := queue.NewKeep(os.Getenv("MODELHUB_KEEP_MODEL"), size, m)
	if err != nil {
		return nil, fmt.Errorf("MODELHUB_KEEP_MODEL: %w", err)
	}
	log.Info("GPU queue on", "fast", len(fast), "big", len(big), "big_window", w.String(), "keep", keep.Model, "trial_apps", len(m.Trial))
	q := queue.NewWorker(st, keys, m, ollamaURL, srv.Ollama, srv.Waker, log)
	q.Keep = keep
	return q, nil
}

func clientAdd(ctx context.Context, st *store.Store, args []string) error {
	if len(args) != 3 || args[1] != "--role" {
		return errors.New("usage: model-hub client-add <name> --role app|viewer|demo")
	}
	name, role := args[0], args[2]
	if role != "app" && role != "viewer" && role != "demo" {
		return errors.New("role must be app, viewer or demo")
	}
	tok, hash, hint := api.NewToken()
	if _, err := st.CreateApp(ctx, name, role, hash, hint); err != nil {
		return fmt.Errorf("adding %q (names are lowercase letters, digits and dashes): %w", name, err)
	}
	fmt.Fprintf(os.Stderr, "Client %q (%s) added. Its token, shown only this once:\n", name, role)
	fmt.Println(tok)
	return nil
}

func clients(ctx context.Context, st *store.Store) error {
	as, err := st.Apps(ctx)
	if err != nil {
		return err
	}
	for _, a := range as {
		state := "active"
		if a.RevokedAt != nil {
			state = "revoked " + a.RevokedAt.Local().Format("2006-01-02")
		}
		seen := "never seen"
		if a.LastSeenAt != nil {
			seen = "seen " + a.LastSeenAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Printf("%-20s %-7s …%s  %s, %s\n", a.Name, a.Role, a.TokenHint, state, seen)
	}
	return nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "model-hub:", err)
	os.Exit(1)
}
