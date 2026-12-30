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

0. **Sends its local model calls through the GPU queue** (`POST /api/requests`,
   below) instead of calling Ollama directly. Each queued request is reported
   as a job automatically, so step 1 is only for work that doesn't go through
   the queue (cloud calls, a chain of steps you want logged as one job).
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

## The GPU queue

Apps hand their local model calls to model-hub, which runs them on the GPU
machine **one at a time**. It keeps requests for the same model together, so
the machine swaps models as rarely as it can, and it controls loading,
`keep_alive` and waking the machine. An app never calls Ollama directly.

### Queue a request

`POST /api/requests` (app token, body up to 4 MiB):

```json
{
  "model": "qwen3.5:9b",
  "endpoint": "chat",
  "priority": "interactive",
  "kind": "sort",
  "ref": "capture-1234",
  "not_before": null,
  "deadline": null,
  "body": { "messages": [{"role": "user", "content": "…"}], "format": {…}, "options": {"temperature": 0} }
}
```

- **`model`**: one the queue serves (`GET /v1/models`). `nomic-embed-text`
  means `nomic-embed-text:latest`. Unknown models get 400 `unknown_model`.
- **`endpoint`**: `chat` | `generate` | `embed` (Ollama's `/api/…`) or
  `openai_chat` (Ollama's `/v1/chat/completions`).
  A client named in `MODELHUB_TRIAL_APPS` (model-bench) may also queue a
  model on neither list, to try it out, e.g. `hf.co/org/Model-GGUF:Q4_K_M`.
  It is treated as a big model: night window only, unloaded after use. If it
  isn't downloaded, the request fails with the model server's 404.
- **`body`**: the request exactly as Ollama takes it. model-hub overrides
  three fields:
  - `model` is set to the request's model (a different `body.model` is a 400);
  - `stream` is always `false`;
  - `keep_alive` is model-hub's: 30 min for fast models, and big models are
    unloaded when their run ends. The kept model (`MODELHUB_KEEP_MODEL`)
    stays in memory, and its `options.num_ctx` is raised to the shared size
    (16384): asking for a larger one works, but costs a reload both ways.
- **`priority`**:
  - `interactive`: a person is waiting, e.g. capture's first pass or a
    desk rerun;
  - `deadline`: must be done by `deadline`, e.g. the newspaper by 06:00;
  - `bulk` (the default): whenever, e.g. overnight reruns, repairs, evals.
- **`kind`** and **`ref`**: for the job log, as in "Report a job" (`kind`
  defaults to the endpoint name).
- **`not_before`**: don't run before this time.
- **`deadline`**: required for `deadline`. A request still queued at its
  deadline fails with `missed its deadline`.

Reply: **202** with the request (below), `state: "queued"`.

### Get the result

`GET /api/requests/{id}` (your own requests only), optionally `?wait=60`: hold
the call up to that many seconds (max 120) until the request finishes.

```json
{
  "id": 41, "job_id": 977, "state": "done",
  "model": "qwen3.5:9b", "endpoint": "chat", "priority": "interactive",
  "created_at": "…", "started_at": "…", "finished_at": "…",
  "position": 3,
  "held": "big_model_window",
  "error": "404: model \"x\" not found",
  "status_code": 200,
  "result": { …Ollama's reply… },
  "result_gone": false
}
```

- **`state`**: `queued` | `running` | `done` | `failed` | `canceled`.
- **`position`** (queued only): how many requests arrived before it. This is
  only a guide, since the queue groups by model.
- **`held`** (queued only): why it can't run yet, `big_model_window`,
  `not_before` or `stand_in`.
- **`result`**: the model server's reply.
  - It is returned when `done`, and when `failed` with a reply from the model
    server.
  - It is deleted 5 minutes after the first fetch, and 24 h after finishing
    in any case. After that you get `result_gone: true`, so fetch it promptly.
- **`error`**: a short reason when `failed`, for example:
  - `404: model "x" not found`;
  - `timed out after 10m0s`;
  - `model server unreachable` (after 3 tries);
  - `app stopped waiting after 5m0s` (OpenAI endpoint only);
  - `expired: queued for 36 h`.

`DELETE /api/requests/{id}` withdraws a queued request: 204, or 409
`not_queued` once it has started. Its job leaves the log, since it never ran.

### Have a smaller model stand in

A person is about to ask a few things and wants quick answers, for example
while cooking. `PUT /api/stand-in` (app token) loads a small model ahead of the
first question:

```json
{ "model": "qwen3.5:4b", "minutes": 10 }
```

- It keeps that model in memory in the kept one's place, for so many minutes
  (1–30) **from now**. Send it again while the person is there, e.g. every
  minute. When it runs out, model-hub loads the kept model again, so an app that
  crashes needs no cleaning up. `DELETE /api/stand-in` ends it at once.
- It answers at once with `model`, `app` and `until`. The model loads as soon as
  the queue is idle, and the machine is woken if it sleeps.
- Only a fast model can stand in (400 `not_a_fast_model`), for one app at a time
  (409 `taken`). It isn't kept over a restart of model-hub; the next renewal
  brings it back.
- **Meanwhile, other models' requests wait**, with `held` `stand_in`: `bulk`
  until it ends, `deadline` until 30 minutes before the deadline, and
  `interactive` for 2 minutes. Then they run, and the stand-in is loaded again.
  Bulk calls to `/v1/chat/completions` wait too, so mind their timeout.
- Its calls get the shared context size (16384), like the kept model's.

**Thinking models** (qwen3.5, gemma4): they think before answering by default, and
thinking counts against the token limit. For short answers turn it off:
`"think": false` in an Ollama body, `"reasoning_effort": "none"` on the
OpenAI endpoint. Otherwise allow enough tokens.

### How the queue decides

- **Grouping:** it takes the most urgent request, then runs every queued request
  for the same model, new arrivals included, before it switches. A run ends
  after 40 requests or 30 minutes.
- **Priority:**
  - Only an `interactive` request that has waited 2 minutes interrupts a run
    for another model. So does a `deadline` request within 30 minutes of its
    deadline.
  - `bulk` never interrupts.
- **Big models** (qwen3.5:35b on the home setup) run only in the
  big-model window, 23:00–06:00. Outside it their requests wait, with `held`
  set. Each is unloaded a minute after its last request, or at once when
  another model is queued or the window closes. So an app that sends one
  call at a time doesn't pay for a reload on every call.
- **Asleep:** if the GPU machine is asleep, the queue wakes it and waits.
  - A request in flight when the machine disappears is tried again, up to 3
    times.
  - A model-hub restart picks the queue up where it left off.
- **Privacy:**
  - Queued bodies and results are encrypted in the database with a key that
    lives only in the cluster.
  - Bodies are deleted when the request runs; results are deleted as
    described above.
  - Only the metadata (model, times, short error) stays, for a week.
- **Timeouts:** 10 minutes per call for fast models, 45 for big ones,
  including the cold load.

### For tools that speak the OpenAI API (aider and the like)

`POST /v1/chat/completions` with `Authorization: Bearer <app token>`. It
queues the call and **answers when it has run**, holding the connection up to
60 minutes. If the client gives up, a request that hasn't started is
withdrawn, and one that is running is stopped: its job fails with
`app stopped waiting after 5m0s`.

- Priority: header `X-Model-Hub-Priority` (`interactive` or `bulk`, the
  default).
- Job kind: header `X-Model-Hub-Kind` (default `chat`).
- Thinking: header `X-Model-Hub-Reasoning` (`none`, `low`, `medium` or `high`)
  sets `reasoning_effort`, for tools that can only send headers. A request's
  own `reasoning_effort` wins. Without either, a thinking model thinks, which
  can take ten times as long.
- `stream: true` works, but the whole reply arrives as one chunk.
- Set the client's timeout to at least the wait you'll accept. A bulk call at
  night may queue behind a big-model run. Calls sent at the same time run one
  after the other, so the last one waits for all of them.
- `GET /v1/models` lists the models.

For example, aider: `OPENAI_API_BASE=http://<model-hub>:8080/v1`,
`OPENAI_API_KEY=<app token>`, `--model openai/qwen3.5:9b --timeout 3600`.

### In the summary

`GET /api/summary` gains a `queue` object; it is absent when the queue is off.

```json
"queue": {
  "waiting": 4,
  "models": [
    {"model": "qwen3.5:4b", "size": "fast", "waiting": 2, "oldest_at": "…"},
    {"model": "qwen3.5:35b", "size": "big", "waiting": 2, "oldest_at": "…", "held": "big_model_window"}
  ],
  "current": {"id": 9001, "app": "capture", "model": "qwen3.5:4b", "started_at": "…"},
  "run": {"model": "qwen3.5:4b", "since": "…", "count": 5},
  "big_window": {"from": "23:00", "to": "06:00", "open": false}
}
```

`current` and `run` are `null` when the GPU is idle.

## model-hub's own version

`GET /api/summary` has a `release` object with the version that runs. When an
app-updater is set up and knows a newer release, it also has `latest`, and
`command` if one is configured:

```json
"release": {
  "version": "v1.0.0",
  "latest": "v1.1.0",
  "command": "update.sh --version v1.1.0",
  "notes_url": "https://github.com/…/releases/tag/v1.1.0",
  "guide_url": "https://github.com/…#update"
}
```

It is information for a person: nothing here can start an update.
