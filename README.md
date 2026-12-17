# model-hub

One place that knows what a home's AI models are doing.

Apps that run AI jobs (on a local Ollama, or in the cloud) report them here.
A screen can then show:

- how many ran in the last 24 hours, and how many failed;
- whether the GPU machine is awake and which model it has loaded;
- a **rerun locally** or **rerun in the cloud** button for each failed job;
- a way to dismiss failures you have seen (`POST /api/jobs/dismiss`).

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

## Update

Each [release](https://github.com/shane-lockhoof07/model-hub/releases) comes as an image for PCs
and ARM boards, `ghcr.io/shane-lockhoof07/model-hub`. `model-hub version` prints the version that
runs, and `GET /api/summary` has it too.

model-hub has no web page, so there is no Update button. In Kubernetes:

```bash
kubectl -n model-hub create job --from=cronjob/db-backup before-update   # wait for it
git fetch --tags && git checkout v1.1.0
deploy/k8s-update.sh --version v1.1.0 --overlay path/to/overlay
```

Without `--version` the script applies the manifests and keeps the version that runs. If the
release changed `host/`, run `host/install-wake-helper.sh` again as well. Elsewhere: dump the
database with `pg_dump`, then start the new image. The version before also runs on a database the
new one has changed, so you can go back one release.

To have the summary name new releases, run an
[app-updater](https://github.com/shane-lockhoof07/updater) in the cluster, list the Deployment
`model-hub` with `db-backup` as `backup_cronjob`, and give this app Secret `modelhub-updater` with
`MODELHUB_UPDATER_URL` and `MODELHUB_UPDATER_TOKEN`, plus egress to it in your overlay. Set
`MODELHUB_UPDATE_COMMAND` to your own command (`{version}` is filled in) and a screen can show it.
model-hub only reads from the updater; a Role with only `get` on the Deployment keeps it that way.

## Development

```bash
TEST_DATABASE_URL=postgres://…/modelhub_test go test -p 1 ./...
```

The tests run against a real Postgres and refuse any database whose name
isn't a test one.

MIT licensed.
