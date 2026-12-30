"""Tiny multi-service demo: web -> api -> data, plain HTTP/1.1 with keep-alive on
every hop. One file, stdlib only, so the benchmark needs no image build.

Env: SVC (service name), UPSTREAM (host:port of the next hop, empty for the last),
PAD (bytes of padding per hop, makes responses ~1 KB at the edge).
"""
import http.client
import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SVC = os.environ.get("SVC", "svc")
UPSTREAM = os.environ.get("UPSTREAM", "")
PAD = "x" * int(os.environ.get("PAD", "400"))
local = threading.local()


def upstream_get(path, headers):
    host, _, port = UPSTREAM.partition(":")
    for _ in range(2):
        conn = getattr(local, "conn", None)
        if conn is None:
            conn = local.conn = http.client.HTTPConnection(host, int(port or 80), timeout=5)
        try:
            conn.request("GET", path, headers=headers)
            return conn.getresponse().read()
        except Exception:
            conn.close()
            local.conn = None
    raise RuntimeError("upstream failed")


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # keep-alive

    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path == "/healthz":
            body = b"ok"
        else:
            fwd = {k: v for k, v in self.headers.items() if k.lower() == "x-test-id"}
            up = [json.loads(upstream_get(self.path, fwd))] if UPSTREAM else []
            body = json.dumps({"svc": SVC, "pad": PAD, "up": up}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    ThreadingHTTPServer(("", 8080), Handler).serve_forever()
