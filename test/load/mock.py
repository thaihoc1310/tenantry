#!/usr/bin/env python3
"""Offline check of api.js: a stand-in for the portal API that answers every
call the script makes, and a dry k6 run against it. No lab, no secrets.

  test/load/mock.py    # exit 0 when k6 runs clean against a sound stand-in
                       # and stops with 99 against one that answers 500;
                       # the probe passes, then fails on a 3.2 s DELETE;
                       # MODE=levels reports each level's hold on its own
"""
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

IMAGE = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "k6-image")).read().strip()
seen = {}
broken = False
slow = False


class API(BaseHTTPRequestHandler):
    def answer(self, status, body):
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def handle_one(self):
        if broken:
            return self.answer(500, {"code": "INTERNAL"})
        if self.headers.get("Cookie") != "s=1" or self.headers.get("X-CSRF-Token") != "c":
            return self.answer(401, {"code": "UNAUTHENTICATED"})
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n)) if n else None
        key = f"{self.command} {self.path.split('/')[3] if self.path.count('/') > 3 else self.path}"
        seen[key] = seen.get(key, 0) + 1
        op = {"id": "op-1", "type": "workspace.update", "state": "Running"}
        if "invitations" in self.path:
            if self.command == "DELETE":
                time.sleep(3.2 if slow else 0)
                self.send_response(204)
                self.end_headers()
                return
            if self.command == "POST":
                ok = self.headers.get("Idempotency-Key") and body.get("role") == "OrgMember"
                return self.answer(201, {"id": "inv-1"}) if ok else self.answer(400, {"code": "VALIDATION_FAILED"})
            return self.answer(200, {"items": []})
        if self.command == "GET":
            return self.answer(200, {**op, "state": "Succeeded"} if "/operations/" in self.path else {"items": []})
        if self.command == "PUT":
            return self.answer(202, {"items": [], "operation": op})
        if self.command == "POST":
            if not self.headers.get("Idempotency-Key"):
                return self.answer(400, {"code": "VALIDATION_FAILED"})
            return self.answer(202, {"namespace": {"name": f"o-w-{body['name']}"}, "operation": op})
        return self.answer(202, {"namespace": {"name": "x"}, "operation": op})

    do_GET = do_PUT = do_POST = do_DELETE = handle_one

    def log_message(self, *args):
        pass


def k6(port, mode="dry", env=(), summary=None):
    fixture = {"portal": f"http://127.0.0.1:{port}", "org": "o", "toggleGroupId": "g",
               "users": [{"cookie": "s=1", "csrf": "c"}], "workspaces": [{"id": "w", "operationId": "op-0"}]}
    with tempfile.TemporaryDirectory() as data:
        # As load.spec.ts passes the sessions: a private file, k6 as this user.
        with open(os.open(os.path.join(data, "fixture.json"), os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
            json.dump(fixture, f)
        here = os.path.dirname(os.path.abspath(__file__))
        extra = [a for e in env for a in ("-e", e)] + (["-v", f"{os.path.dirname(summary)}:/out"] if summary else [])
        export = ["--summary-export", f"/out/{os.path.basename(summary)}"] if summary else []
        return subprocess.run(["docker", "run", "--rm", "--network", "host", "--user", f"{os.getuid()}:{os.getgid()}",
                               "-v", f"{data}:/data:ro", *extra,
                               "-v", f"{here}:/scripts:ro", "-e", f"MODE={mode}", IMAGE, "run", "--quiet", *export,
                               "/scripts/api.js"], capture_output=True, text=True).returncode


def main():
    global broken, slow
    server = ThreadingHTTPServer(("127.0.0.1", 0), API)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    sound = k6(server.server_port)
    probe = k6(server.server_port, "probe")
    slow = True
    slowProbe = k6(server.server_port, "probe")
    slow = False
    with tempfile.TemporaryDirectory() as out:
        summary = os.path.join(out, "summary.json")
        levels = k6(server.server_port, "levels", ("LEVELS=1,2", "RAMP_S=2", "HOLD_S=4"), summary)
        metrics = json.load(open(summary))["metrics"] if levels == 0 else {}
    held = {l: metrics.get(f"http_reqs{{level:{l},phase:hold}}", {}).get("count", 0) for l in (1, 2)}
    print("calls:", json.dumps(seen, sort_keys=True))
    broken = True
    failing = k6(server.server_port)
    server.shutdown()
    # Reads, the toggle and the operation polls were all reached, and the
    # error threshold fails the run (k6 exit 99). The probe made, listed
    # and revoked its invitations, and a DELETE over 3 s fails it.
    reached = ("GET /api/v1/me", "GET operations", "PUT workspaces", "POST organizations", "DELETE invitations")
    ok = (sound == 0 and all(seen.get(k) for k in reached) and failing == 99 and probe == 0 and slowProbe == 99
          and levels == 0 and all(held.values()))
    print("PASS" if ok else f"FAIL (k6 exit {sound} against the sound stand-in, {failing} against the failing one, "
          f"probe {probe}, probe with a slow DELETE {slowProbe}, levels {levels} with holds {held})")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
