#!/usr/bin/env bash
#
# The previous release must run on a database that this one has changed: that
# is how a failed update goes back.
#
#   older-version.sh model-hub=OLD_IMAGE -- model-hub=NEW_IMAGE
#
# The old version makes a database, the new one takes it over, then the old one
# has to start on it again and serve an app: jobs, heartbeat, actions, the GPU
# queue and the summary.
set -euo pipefail

old="${1#*=}" new="${3#*=}"
[[ $# == 3 && "$2" == -- ]] || { echo "usage: older-version.sh NAME=OLD -- NAME=NEW" >&2; exit 1; }
id="model-hub-older-version-$$"
port="${PORT:-18099}"
url="http://127.0.0.1:$port"
dsn="postgres://modelhub:check@$id-db:5432/modelhub?sslmode=disable"
keys="1:$(head -c 32 /dev/urandom | base64 -w0)"
trap 'docker rm -f "$id" "$id-db" >/dev/null 2>&1; docker network rm "$id" >/dev/null 2>&1' EXIT
docker network create "$id" >/dev/null
docker run -d --name "$id-db" --network "$id" -e POSTGRES_USER=modelhub -e POSTGRES_PASSWORD=check \
    -e POSTGRES_DB=modelhub "${POSTGRES_IMAGE:-postgres:17-alpine}" >/dev/null
for ((i = 0; i < 60; i++)); do
    docker exec "$id-db" pg_isready -q -h 127.0.0.1 -U modelhub -d modelhub 2>/dev/null && break
    sleep 1
done

fail() { echo "::error::$1" >&2; docker logs "$id" 2>&1 | tail -n 60 >&2; return 1; }

try() {
    local image="$1" name="check-$RANDOM" token job req
    call() { curl -fsS -H "Authorization: Bearer $token" "$@"; }
    docker run --rm --network "$id" -e MODELHUB_DATABASE_URL="$dsn" "$image" migrate >/dev/null ||
        { echo "::error::$image can't migrate this database" >&2; return 1; }
    docker rm -f "$id" >/dev/null 2>&1 || true
    # A model server that isn't there: requests stay queued.
    docker run -d --name "$id" --network "$id" -p "127.0.0.1:$port:8080" -e MODELHUB_DATABASE_URL="$dsn" \
        -e MODELHUB_BODY_KEYS="$keys" -e MODELHUB_OLLAMA_URL=http://127.0.0.1:9 -e MODELHUB_FAST_MODELS=check:1b "$image" >/dev/null
    curl -fsS --retry 60 --retry-delay 1 --retry-all-errors "$url/healthz" >/dev/null 2>&1 ||
        { fail "$image doesn't start on this database"; return 1; }
    token="$(docker exec "$id" /model-hub client-add "$name" --role app 2>/dev/null)" ||
        { fail "$image can't add a client to this database"; return 1; }
    call -o /dev/null -X PUT -d '{"waiting":1,"oldest_at":"2026-01-01T00:00:00Z","reruns":true,"cloud":{"configured":true,"model":"m"}}' "$url/api/heartbeat" &&
        job="$(call -d '{"ref":"x:1","kind":"sort","provider":"ollama","model":"check:1b","state":"running"}' "$url/api/jobs" | jq -er .id)" &&
        call -o /dev/null -X PATCH -d '{"state":"failed","error":"check"}' "$url/api/jobs/$job" &&
        call -o /dev/null -X POST "$url/api/actions/claim" ||
        { fail "$image can't log jobs in this database"; return 1; }
    req="$(call -d '{"model":"check:1b","endpoint":"chat","body":{"messages":[]}}' "$url/api/requests" | jq -er .id)" &&
        call -o /dev/null "$url/api/requests/$req" &&
        call -o /dev/null "$url/v1/models" ||
        { fail "$image can't queue requests in this database"; return 1; }
    call "$url/api/summary" | jq -e --argjson j "$job" '.queue and any(.failed[]; .id == $j)' >/dev/null ||
        { fail "$image can't summarise this database"; return 1; }
    docker exec "$id" /model-hub clients >/dev/null || { fail "$image can't list clients"; return 1; }
    [[ "$(docker logs "$id" 2>&1)" != *SQLSTATE* ]] || { fail "$image has queries that fail on this database"; return 1; }
    echo "ok: $image"
}
try "$old"
try "$new"
try "$old"
