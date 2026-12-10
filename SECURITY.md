# Security

## What is exposed

Nothing is meant for the internet. model-hub listens on one cluster-internal
port.

- **Who can connect:** the base NetworkPolicy lets in only pods in namespaces
  labelled `model-hub.client: "true"`, and the node itself.
- **Tokens:** every API call needs a client token (`mh_` + 256 random bits).
  - Only its SHA-256 is stored.
  - It is shown once, when made.
  - It can be revoked with `model-hub client-revoke`.
- **Roles limit what a token can do:**
  - an `app` token reports and finishes its own jobs, and claims its own
    actions;
  - a `viewer` token reads the summary and asks for reruns;
  - a `demo` token only ever sees synthetic data.
- **Request bodies** are JSON of at most 8 KB, and unknown fields are refused.

## What it stores

model-hub doesn't store prompts or outputs. It keeps:

- the job log: app, kind, provider, model, state, timestamps;
- an app's reference string for each job;
- a short error reason.

Apps are told never to put user content in `ref` or `error`.

## Cost control

Anyone with a viewer token can ask for a cloud rerun. That is bounded:

- only failed jobs can be rerun;
- one request per job per 10 minutes;
- the owning app decides whether a cloud run happens at all, and holds the
  cloud credentials itself. model-hub has none.

## Reporting

Please open a private security advisory on this repository rather than a
public issue.
