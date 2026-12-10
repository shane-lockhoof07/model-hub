#!/usr/bin/env python3
"""model-hub wake helper: sends a Wake-on-LAN magic packet when model-hub asks.

A pod under Pod Security "restricted" can't put a broadcast frame on the LAN,
so this small service runs on the node instead. It listens only on the
node's pod-network address (reachable from pods, not from the LAN), takes one
request (POST /wake with a bearer token) and sends the packet to the GPU
machine's MAC address. It sends at most one packet every 30 seconds.

Settings (environment, from /etc/model-hub/wake-helper.env):
  WAKE_MAC        the GPU machine's MAC address, e.g. 70:85:c2:00:00:00
  WAKE_BROADCAST  where to send, comma-separated (default 255.255.255.255);
                  use the LAN's directed broadcast, e.g. 192.168.1.255
  WAKE_LISTEN     host:port to listen on (default 10.42.0.1:9099)
The token comes from systemd's credential "token" (LoadCredential=).
Standard library only.
"""
import hmac
import json
import os
import socket
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MIN_GAP = 30.0


def magic_packet(mac: str) -> bytes:
    raw = bytes.fromhex(mac.replace(":", "").replace("-", ""))
    if len(raw) != 6:
        raise ValueError("WAKE_MAC must be 6 bytes, e.g. 70:85:c2:00:00:00")
    return b"\xff" * 6 + raw * 16


def load_token() -> str:
    cred = os.environ.get("CREDENTIALS_DIRECTORY")
    if not cred:
        sys.exit("no CREDENTIALS_DIRECTORY: run under systemd with LoadCredential=token:...")
    with open(os.path.join(cred, "token")) as f:
        tok = f.read().strip()
    if len(tok) < 32:
        sys.exit("the token is too short")
    return tok


PACKET = magic_packet(os.environ["WAKE_MAC"])
TARGETS = [a.strip() for a in os.environ.get("WAKE_BROADCAST", "255.255.255.255").split(",") if a.strip()]
TOKEN = load_token()
_last = 0.0


def send() -> None:
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
        for addr in TARGETS:
            for port in (9, 7):
                s.sendto(PACKET, (addr, port))


class Handler(BaseHTTPRequestHandler):
    server_version = "wake-helper"
    sys_version = ""

    def reply(self, code: int, body: dict) -> None:
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self) -> None:
        global _last
        if self.path != "/wake":
            return self.reply(404, {"error": "not_found"})
        if not hmac.compare_digest(self.headers.get("Authorization", ""), "Bearer " + TOKEN):
            return self.reply(401, {"error": "unauthorized"})
        now = time.monotonic()
        if _last and now - _last < MIN_GAP:
            return self.reply(200, {"sent": False, "reason": "sent less than 30 s ago"})
        try:
            send()
        except OSError as e:
            print(f"wake: sending failed: {e}", file=sys.stderr, flush=True)
            return self.reply(502, {"error": "send_failed"})
        _last = now
        print(f"wake: magic packet sent to {','.join(TARGETS)}", file=sys.stderr, flush=True)
        return self.reply(202, {"sent": True})

    def do_GET(self) -> None:
        self.reply(404 if self.path != "/healthz" else 200, {"ok": self.path == "/healthz"})

    def log_message(self, fmt, *args) -> None:  # requests are logged by do_POST
        pass


def main() -> None:
    host, _, port = os.environ.get("WAKE_LISTEN", "10.42.0.1:9099").rpartition(":")
    # The pod-network address appears when k3s starts; wait for it.
    for attempt in range(60):
        try:
            srv = ThreadingHTTPServer((host, int(port)), Handler)
            break
        except OSError as e:
            if attempt == 59:
                sys.exit(f"can't listen on {host}:{port}: {e}")
            time.sleep(5)
    print(f"wake: listening on {host}:{port}", file=sys.stderr, flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
