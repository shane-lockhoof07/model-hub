# Integrating an app with model-hub

model-hub is the one place that knows what a home's AI models are doing.
Every app that runs AI jobs reports them here, so a screen can show:

- how many jobs ran and failed in the last 24 hours;
- whether the GPU machine is awake and what it has loaded;
- a rerun button for each failed job, locally or in the cloud.

This document is the contract for apps. Screens use the same API from the
viewer side (`GET /api/summary`, rerun, run-now). Field names and status codes
here are stable: additions are backwards compatible, and anything else is
changed in this document first.

## What an app does

1. **Reports each AI job.** Create it when you start (`POST /api/jobs`) and
   finish it (`PATCH /api/jobs/{id}`).
2. **Sends a heartbeat** every minute or so (`PUT /api/heartbeat`). It covers:
   - its backlog (work waiting for the model);
   - whether it can rerun jobs;
   - whether it has a cloud model set up.
3. **Polls for actions** every 15–30 s (`POST /api/actions/claim`):
   - rerun requests for its failed jobs;
   - "run now" for its backlog.

   It does them, then closes each one (`POST /api/actions/{id}/done`).

Only step 1 is required. Without a heartbeat and polling, your failed jobs
still show, but `can_rerun` is false for them.

**model-hub must never break your app.** Treat every call as best effort:
- use a short timeout (2–3 s);
- log and carry on if model-hub is down;
- never make a user wait on it.

A job that never got reported is a missing line on a dashboard. A user
waiting on a dashboard is a bug.

## Getting connected

- **Token:** an admin runs `model-hub client-add <your-app> --role app` and
  puts the printed token into your app's secrets. Send it as
  `Authorization: Bearer mh_…`.
- **URL inside the cluster:** `http://api.model-hub.svc.cluster.local:8080`.
- **Network:** model-hub only accepts traffic from namespaces labelled
  `model-hub.client: "true"`, plus the node. You need two things:
  - the label on your Namespace;
  - an egress rule on your pods:

    ```yaml
    egress:
      - to:
          - namespaceSelector:
              matchLabels: { kubernetes.io/metadata.name: model-hub }
            podSelector:
              matchLabels: { app: model-hub }
        ports:
          - { protocol: TCP, port: 8080 }
    ```

## API for apps

All bodies are JSON. Unknown fields are rejected (400), so a typo fails
loudly.

### Report a job

`POST /api/jobs`

```json
{ "ref": "capture:1234", "kind": "sort", "provider": "ollama",
  "model": "qwen3.5:4b", "state": "running", "rerun_of": null }
```

| Field | Rules |
|---|---|
| `ref` | your own id for the thing the job worked on, ≤200 chars. **Never the content itself.** It comes back to you in rerun actions. |
| `kind` | what the job does, lowercase `[a-z][a-z0-9_-]*` (`sort`, `summarise`, `write`, `ocr`…). A rerun keeps the original's kind. |
| `provider` | `ollama` (local) or `claude` (cloud). |
| `model` | the model name, ≤100 chars. |
| `state` | `queued` or `running` (default `queued`). |
| `rerun_of` | for a rerun: the id of the failed job it retries (must be yours). |

201 `{"id": 412}`. Keep the id to finish the job.

`PATCH /api/jobs/{id}`

```json
{ "state": "failed", "error": "model timeout", "model": "qwen3.5:4b" }
```

- `state` is `running`, `done` or `failed`. You can go queued → running →
  done/failed, or straight from queued to done/failed. Anything else is 409.
- `error` (for `failed`) is a **short reason, at most about 40 characters**,
  shown on small screens. It must **never contain user content**. Good
  examples: `model timeout`, `PC asleep`, `bad JSON from model`,
  `cloud rate limited`. It is cut at 200 characters.
- `model` is optional, if the model changed on the way (a fallback).

A job left queued or running for a day is marked failed ("abandoned").

### Heartbeat

`PUT /api/heartbeat`, about once a minute:

```json
{ "waiting": 3, "oldest_at": "2026-12-09T22:10:00-07:00",
  "reruns": true,
  "cloud": { "configured": true, "model": "claude-opus-5-5" } }
```

- `waiting` / `oldest_at`: work waiting for a model, for example captures
  held for the overnight run. Screens show "N waiting" with a Run now button.
- `reruns`: you handle rerun actions. Without it, no rerun buttons are shown
  for your jobs.
- `cloud`: you can run in the cloud. It enables the "cloud" button, and the
  summary shows the cloud endpoint as ready.

A heartbeat older than 10 minutes counts as none.

### Actions

`POST /api/actions/claim` (no body) hands you your pending actions and holds
them for 5 minutes:

```json
{ "actions": [
    { "id": 9, "kind": "rerun", "job_id": 412, "ref": "capture:1234",
      "job_kind": "sort", "where": "cloud" },
    { "id": 10, "kind": "run_now" } ],
  "hold_s": 300 }
```

- **`rerun`:**
  - find your work by `ref`;
  - run it on `where`: `local` is your local model, `cloud` your cloud model;
  - report the new job with `rerun_of: job_id`;
  - then close the action.
- **`run_now`:** start on your backlog now instead of waiting for its
  schedule. Close the action when you've started; the jobs report themselves.

If you don't close an action within the hold, it is handed out again. So
check that a rerun isn't already running before starting another.

`POST /api/actions/{id}/done` takes `{"job_id": 415}` when it worked, or
`{"error": "PC asleep"}` when it couldn't.

How a failed rerun shows: when your rerun job finishes, the original job
leaves the failed list. If the rerun failed, it takes the original's place,
with its own buttons. There is one line per piece of work, never two.

### Wake the GPU machine

`POST /api/wake` (no body) makes sure the machine with the local models is
on before you use it:

- **200** `{"state": "up"}`: its model server answers. Go ahead.
- **202** `{"state": "waking"}`: a Wake-on-LAN packet went out, or one did
  less than a minute ago.
  - Poll `GET /api/summary` every 5–10 s until `pc-ollama.state` is `up`.
    It shows `waking` meanwhile.
  - It is usually under a minute; give up after 3 minutes and fail the job
    with `PC asleep`.
- **503** `{"error": "wake_not_configured" | "wake_failed"}`: no wake is
  possible. Fail the job with `PC asleep`.

model-hub already wakes the machine itself when a **local** rerun or
**run now** is requested. Your app still has to wait for `up` before calling
the model.

The machine holds itself awake while a model is loaded. Once nothing is
loaded it goes back to sleep on its own, so set `keep_alive` sensibly (0
after a batch).

### Read the summary (optional for apps)

`GET /api/summary` is the same as screens see. It's useful before heavy work:
`endpoints[]` has `pc-ollama` with `state` `up` | `waking` | `asleep` |
`down` and the models in memory (`loaded`, `[]` when none).

## A minimal client (Go)

```go
type Hub struct{ URL, Token string; HTTP *http.Client } // HTTP with a 3 s timeout

func (h *Hub) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.URL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("model-hub %s %s: %s", method, path, resp.Status)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// Around each model call: start, run, finish. A model-hub error is logged, never returned.
func (h *Hub) Track(ctx context.Context, ref, kind, provider, model string, rerunOf *int64,
	run func() error) error {
	var job struct{ ID int64 `json:"id"` }
	if err := h.call(ctx, "POST", "/api/jobs", map[string]any{"ref": ref, "kind": kind,
		"provider": provider, "model": model, "state": "running", "rerun_of": rerunOf}, &job); err != nil {
		slog.Warn("model-hub: job not reported", "err", err)
	}
	err := run()
	if job.ID != 0 {
		upd := map[string]any{"state": "done"}
		if err != nil {
			upd = map[string]any{"state": "failed", "error": shortReason(err)} // never user content
		}
		if e := h.call(context.WithoutCancel(ctx), "PATCH", fmt.Sprintf("/api/jobs/%d", job.ID), upd, nil); e != nil {
			slog.Warn("model-hub: job not finished", "job", job.ID, "err", e)
		}
	}
	return err
}
```

The same in Python is a dozen lines with `httpx` and a 3 s timeout. Keep
the "log and carry on" shape.

## Roadmap

Today model-hub watches and records. Next it **hands out the GPU**:
- apps will ask model-hub for a turn on the local model instead of calling it
  directly;
- model-hub will load models in a sensible order and keep big overnight jobs
  from colliding with quick daytime ones.

The job record stays the same. An app that reports jobs today only swaps
"call Ollama" for "ask model-hub, then call".
