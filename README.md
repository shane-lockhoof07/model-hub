# model-hub

One place that knows what a home's AI models are doing.

Apps that run AI jobs (on a local Ollama, or in the cloud) report them here.
A screen can then show:

- how many ran in the last 24 hours, and how many failed;
- whether the GPU machine is awake and which model it has loaded;
- a **rerun locally** or **rerun in the cloud** button for each failed job.

Apps pick reruns up by polling, so model-hub never reaches into an app. It
stores no prompts or outputs, only the log.

It is also the first piece of a GPU queue. Next, apps will ask model-hub for a
turn on the local GPU instead of calling the model server directly.

## How it works

```
 apps ──POST/PATCH /api/jobs, PUT /api/heartbeat──▶ ┌─────────────┐
      ◀──────────── POST /api/actions/claim ──────  │  model-hub  │──▶ Postgres
 screens ── GET /api/summary, POST …/rerun ───────▶ │  (Go)       │
                                                    └──────┬──────┘
                                                           │ every 30 s: GET /api/ps
                                                           ▼
                                                    Ollama (the GPU machine)
```

- **Clients:** each one has its own token and one of three roles:
  - `app` reports jobs and handles actions;
  - `viewer` reads the summary and asks for reruns and "run now";
  - `demo` is a viewer that gets synthetic data, for building screens with no
    jobs yet.
- **Reruns:**
  - A viewer asks; the owning app claims the request, does the work and
    reports a new job pointing back at the failed one.
  - When that job finishes, the failed one leaves the list. If the rerun
    failed too, it takes the original's place.
  - One request per job per 10 minutes, so a screen anyone can tap can't run
    up a cloud bill.
- **Endpoint check:** no answer from Ollama means the machine is asleep. A
  refusal means it is awake but Ollama is down.
- **GPU queue** (optional): apps queue their model calls (`POST
  /api/requests`, or an OpenAI-compatible `/v1/chat/completions`), and
  model-hub runs them one at a time.
  - It groups requests by model to avoid swaps, by priority (interactive,
    deadline, bulk).
  - Big models run only in a nightly window.
  - It wakes the machine when needed.
  - Request bodies and results are encrypted at rest and deleted soon after
    use.
  - It's on when `MODELHUB_BODY_KEYS` and a model list are set; see
    `main.go`.

Integrating an app: [docs/INTEGRATION.md](docs/INTEGRATION.md).

## Run it

Needs Postgres. Settings are in `main.go`'s header:
`MODELHUB_DATABASE_URL`, `MODELHUB_ADDR`, `MODELHUB_OLLAMA_URL`, `TZ`.

```bash
model-hub serve
model-hub client-add desk --role viewer      # prints the token once
model-hub clients
```

Kubernetes (k3s): `deploy/k8s/base` and `deploy/k8s-update.sh`. They cover
Pod Security `restricted`, default-deny NetworkPolicies (apps opt in with the
namespace label `model-hub.client: "true"`), its own Postgres and nightly dumps.

## Development

```bash
TEST_DATABASE_URL=postgres://…/modelhub_test go test -p 1 ./...
```

The tests run against a real Postgres and refuse any database whose name
isn't a test one.

MIT licensed.
