# Security

## What is exposed

Only the **intake** listener (`POST /api/model-hub`) is meant to be reachable
from the internet. Everything else (health, and later the web UI) is on the
private listener; keep it on your LAN or VPN.

The intake endpoint:
- requires a per-device bearer token (`cap_` + 256 random bits). Only its
  SHA-256 is stored; it is shown once, when made, and can be revoked;
- accepts a JSON body of at most 4 KB and text of at most 2,000 characters,
  and refuses unknown fields;
- is rate limited per device and overall;
- answers with fixed sentences, never error details.

A stolen device token can add text to its owner's Vikunja Inbox, and nothing
else. Revoke it with `model-hub device-revoke`.

## Secrets

- Each person's Vikunja API token is stored sealed (AES-256-GCM) with a
  master key from `CAPTURE_MASTER_KEYS`, bound to that person's record. Give
  the token only the permissions the service needs (tasks, projects, labels,
  task comments, task relations).
- The service connects to Postgres as an owner of its own database only, never
  as the superuser.
- `model-hub vikunja-token` reads the token from standard input, so it never
  appears in a command line or shell history.

## Reporting

Please open a private security advisory on this repository rather than a
public issue.
