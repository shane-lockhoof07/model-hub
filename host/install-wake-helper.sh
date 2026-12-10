#!/usr/bin/env bash
#
# Install (or update) the wake helper on the node, and give model-hub the
# token to call it. Run as root on the node:
#
#   sudo host/install-wake-helper.sh --mac 70:85:c2:00:00:00 --broadcast 192.168.1.255
#   sudo host/install-wake-helper.sh --remove
#
# The token is made here, on the node, and goes straight into the Secret
# model-hub-wake (key MODELHUB_WAKE_TOKEN); it is never printed. Re-running
# keeps the existing token unless --new-token is given.
#
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MAC="" BROADCAST="255.255.255.255" LISTEN="10.42.0.1:9099" NEW_TOKEN=false REMOVE=false
while [[ $# -gt 0 ]]; do
    case "$1" in
        --mac) MAC="$2"; shift 2 ;;
        --broadcast) BROADCAST="$2"; shift 2 ;;
        --listen) LISTEN="$2"; shift 2 ;;
        --new-token) NEW_TOKEN=true; shift ;;
        --remove) REMOVE=true; shift ;;
        *) echo "unknown argument: $1" >&2; exit 1 ;;
    esac
done
[[ $EUID -eq 0 ]] || { echo "run as root (sudo)" >&2; exit 1; }
KUBECTL="kubectl"
command -v kubectl >/dev/null || KUBECTL="k3s kubectl"

if $REMOVE; then
    systemctl disable --now wake-helper.service 2>/dev/null || true
    rm -f /etc/systemd/system/wake-helper.service /usr/local/lib/model-hub/wake-helper.py
    rm -rf /etc/model-hub
    systemctl daemon-reload
    $KUBECTL -n model-hub delete secret model-hub-wake --ignore-not-found
    echo "removed"
    exit 0
fi
[[ -n "$MAC" ]] || { echo "--mac is required" >&2; exit 1; }

install -d -m 755 /usr/local/lib/model-hub
install -m 644 "$HERE/wake-helper.py" /usr/local/lib/model-hub/wake-helper.py
install -m 644 "$HERE/wake-helper.service" /etc/systemd/system/wake-helper.service
install -d -m 700 /etc/model-hub
printf 'WAKE_MAC=%s\nWAKE_BROADCAST=%s\nWAKE_LISTEN=%s\n' "$MAC" "$BROADCAST" "$LISTEN" > /etc/model-hub/wake-helper.env
chmod 600 /etc/model-hub/wake-helper.env
if $NEW_TOKEN || [[ ! -s /etc/model-hub/wake.token ]]; then
    (umask 077; head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n' > /etc/model-hub/wake.token)
fi
$KUBECTL -n model-hub create secret generic model-hub-wake \
    --from-file=MODELHUB_WAKE_TOKEN=/etc/model-hub/wake.token \
    --dry-run=client -o yaml | $KUBECTL apply -f - >/dev/null
systemctl daemon-reload
systemctl enable wake-helper.service >/dev/null 2>&1
systemctl restart wake-helper.service
sleep 1
systemctl --no-pager --lines=3 status wake-helper.service | sed -n '1,3p;/wake:/p'
echo "installed; restart model-hub to pick up a new token"
