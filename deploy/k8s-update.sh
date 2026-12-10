#!/usr/bin/env bash
#
# Build, push and roll out model-hub on a single-node k3s cluster.
#
# Runs ON the node: the image is built locally and pushed to a local
# registry, then the manifests are rendered with kustomize and applied.
#
#   deploy/k8s-update.sh                          base manifests
#   deploy/k8s-update.sh --overlay ../my/overlay  your ports, storage and URLs
#   deploy/k8s-update.sh --skip-build             apply manifests only
#
# First time? Create the Secrets (deploy/k8s/secrets.example.yaml).
#
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NS="model-hub"
OVERLAY="$REPO/deploy/k8s/base"
REGISTRY="localhost:32000"
REBUILD=false
SKIP_BUILD=false

KUBECTL="kubectl"
[[ -r /etc/rancher/k3s/k3s.yaml ]] || KUBECTL="sudo kubectl"

usage() { sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --overlay) OVERLAY="$(cd "$2" && pwd)"; shift 2 ;;
        --registry) REGISTRY="$2"; shift 2 ;;
        --rebuild) REBUILD=true; shift ;;
        --skip-build) SKIP_BUILD=true; shift ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown argument: $1" >&2; usage; exit 1 ;;
    esac
done

for s in model-hub-db model-hub-app; do
    if ! $KUBECTL get secret "$s" -n "$NS" >/dev/null 2>&1; then
        echo "Secret $s is missing in namespace $NS: see deploy/k8s/secrets.example.yaml" >&2
        exit 1
    fi
done

# The GPU queue's key (seals queued requests at rest). Made here, on the
# node, the first time; never printed. Losing it only loses requests in
# flight, so it needs no backup.
if ! $KUBECTL get secret model-hub-queue -n "$NS" >/dev/null 2>&1; then
    printf '1:%s' "$(head -c 32 /dev/urandom | base64 -w0)" | $KUBECTL -n "$NS" create secret generic model-hub-queue \
        --from-file=MODELHUB_BODY_KEYS=/dev/stdin >/dev/null
    echo "Created Secret model-hub-queue (the GPU queue's key)"
fi

if ! $SKIP_BUILD; then
    args=()
    $REBUILD && args+=(--no-cache)
    image="$REGISTRY/model-hub:latest"
    echo "Building $image"
    docker build "${args[@]}" \
        --label "org.opencontainers.image.revision=$(git -C "$REPO" rev-parse --short HEAD 2>/dev/null || echo unknown)" \
        -t "$image" "$REPO"
    docker push "$image"
fi

echo "Applying $OVERLAY"
$KUBECTL kustomize --load-restrictor=LoadRestrictionsNone "$OVERLAY" | $KUBECTL apply -f -

# The tag is always :latest, so a restart is what picks up a new build.
$KUBECTL rollout status statefulset/postgres -n "$NS" --timeout=180s
$KUBECTL rollout restart deployment/model-hub -n "$NS"
$KUBECTL rollout status deployment/model-hub -n "$NS" --timeout=180s
echo "Deployed."
