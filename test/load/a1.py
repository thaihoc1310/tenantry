#!/usr/bin/env python3
"""A1 of the benchmark: one Shared Workspace at a time through the Platform
API, as the portal makes it, timed from the machine this runs on.

For each of N Workspaces, in turn: POST it with the session of a real
person (the portal's own cookies), wait for the workspace.create operation
to finish and for the PlatformWorkspace to reach phase Ready, delete it,
wait until the CR is gone and the delete operation finished, then the next.

Two clocks, never mixed:
  op_ms        the server's own: the operation's createdAt -> finishedAt.
  cr_added_ms  this machine's: from just before the POST to the first watch
               event of the CR, i.e. the worker applied it (outbox -> cluster).
  ready_ms     this machine's: from just before the POST to the watch event
               in which the CR's phase turned Ready. The <Condition>_ms
               columns are on the same clock: the LAST time each condition
               turned True before Ready (not the first: ProxyAccessReady is
               True with reason NoNamespace before the Tenant exists).
The raw instants are written too (*_unix_ms), so nothing has to be redone.

One watch on platformworkspaces runs for the whole run, opened before the
first POST, with a token allowed to get, list and watch them and nothing
else. Python 3 standard library only.

  a1.py --portal https://portal.example --apiserver https://10.0.0.1:6443 \
        --ca ca.crt --token token --fixture fixture.json --n 40 --out DIR

fixture.json: {"org": slug, "groupId": id bound as TenantOwner,
               "cookie": "a=b; c=d", "csrf": token}
Never prints the cookie or the token. Exits 0 when all N went through,
2 when the run stopped (an operation Failed, the session lost, a timeout).
"""
import argparse
import csv
import json
import os
import ssl
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from datetime import datetime, timezone

CONDITIONS = ["ComputeReady", "NetworkReady", "CapsuleTenantReady", "PolicyReady", "IdentityBindingsReady", "ProxyAccessReady"]
CRS = "/apis/tenantry.io/v1alpha1/platformworkspaces"
COLUMNS = (["idx", "name", "mode", "intended_unix_ms", "send_lag_ms", "ack_ms", "ready_ms", "delete_ms", "error"]
           + [c + "_ms" for c in CONDITIONS]
           + ["op_ms", "op_created_at", "op_finished_at", "delete_op_ms", "ready_unix_ms", "gone_unix_ms",
              "delete_sent_unix_ms", "workspace_id", "operation_id", "cr_added_ms"])


def log(*a):
    print(time.strftime("%H:%M:%S"), *a, flush=True)


class Item:
    def __init__(self, idx, name):
        self.idx, self.name = idx, name
        self.sent = self.ack = self.ready = self.delete_sent = self.gone = None
        self.added = None  # the first event of the CR: the worker applied it (outbox -> cluster)
        self.cond = {}  # condition -> last time it turned True, until Ready
        self.prev = {}  # condition -> its status in the last event seen
        self.error = ""
        self.ws_id = self.op_id = ""
        self.op_created = self.op_finished = ""
        self.op_ms = self.delete_op_ms = None


class Tracker:
    """What the watch saw of each expected CR, on this machine's clock."""

    def __init__(self):
        self.items, self.lock, self.changed = {}, threading.Lock(), threading.Condition(threading.Lock())

    def expect(self, item):
        with self.lock:
            self.items[item.name] = item

    def on_event(self, typ, obj, now):
        name = obj.get("metadata", {}).get("name")
        with self.lock:
            it = self.items.get(name)
            if it is None:
                return
            it.added = it.added or now
            if typ == "DELETED":
                it.gone = it.gone or now
            elif it.ready is None:  # frozen once Ready
                status = obj.get("status") or {}
                seen = {c.get("type"): c.get("status") for c in status.get("conditions") or []}
                for c in CONDITIONS:
                    if seen.get(c) == "True" and it.prev.get(c) != "True":
                        it.cond[c] = now
                    it.prev[c] = seen.get(c)
                if status.get("phase") == "Ready":
                    it.ready = now
        with self.changed:
            self.changed.notify_all()

    def wait(self, what, pred, timeout):
        end = time.time() + timeout
        with self.changed:
            while not pred():
                left = end - time.time()
                if left <= 0:
                    raise TimeoutError(what)
                self.changed.wait(min(left, 1.0))


class Watch(threading.Thread):
    """One watch on platformworkspaces for the whole run: listed first, then
    followed from that resourceVersion, reopened when the server ends it."""

    def __init__(self, apiserver, token, ca, tracker):
        super().__init__(daemon=True)
        self.base, self.token, self.tracker = apiserver.rstrip("/"), token, tracker
        self.ctx = ssl.create_default_context(cafile=ca)
        self.synced, self.stop = threading.Event(), threading.Event()

    def get(self, path, timeout):
        req = urllib.request.Request(self.base + path, headers={"Authorization": f"Bearer {self.token}", "Accept": "application/json"})
        return urllib.request.urlopen(req, timeout=timeout, context=self.ctx)

    def run(self):
        rv = None
        while not self.stop.is_set():
            try:
                if rv is None:
                    with self.get(CRS, 30) as r:
                        lst = json.load(r)
                    now = time.time()
                    for o in lst.get("items", []):
                        self.tracker.on_event("ADDED", o, now)
                    rv = lst["metadata"]["resourceVersion"]
                    self.synced.set()
                q = urllib.parse.urlencode({"watch": "1", "allowWatchBookmarks": "true", "resourceVersion": rv, "timeoutSeconds": "240"})
                with self.get(f"{CRS}?{q}", 300) as r:
                    for line in r:
                        now = time.time()
                        ev = json.loads(line)
                        obj = ev.get("object") or {}
                        if ev.get("type") == "ERROR":
                            log(f"watch: {obj.get('code')} {obj.get('message', '')[:120]}; listing again")
                            rv = None
                            break
                        rv = obj.get("metadata", {}).get("resourceVersion", rv)
                        if ev.get("type") != "BOOKMARK":
                            self.tracker.on_event(ev.get("type"), obj, now)
            except Exception as e:  # a dropped watch is reopened; the run goes on
                if not self.stop.is_set():
                    log(f"watch: {type(e).__name__}: {str(e)[:120]}; reopening")
                    time.sleep(1)


class SessionLost(Exception):
    pass


class Portal:
    """The Platform API with a person's portal session (cookie + CSRF)."""

    def __init__(self, base, cookie, csrf):
        self.base, self.cookie, self.csrf = base.rstrip("/") + "/api/v1", cookie, csrf

    def call(self, method, path, body=None, key=None, tries=3):
        data = None if body is None else json.dumps(body).encode()
        for attempt in range(tries):
            req = urllib.request.Request(self.base + path, data=data, method=method)
            req.add_header("Cookie", self.cookie)
            req.add_header("X-CSRF-Token", self.csrf)
            req.add_header("Content-Type", "application/json")
            if key:
                req.add_header("Idempotency-Key", key)  # the same key on a retry: one Workspace
            try:
                with urllib.request.urlopen(req, timeout=30) as r:
                    raw = r.read()
                    return r.status, (json.loads(raw) if raw else None)
            except urllib.error.HTTPError as e:
                raw = e.read()
                if e.code == 401:
                    raise SessionLost(f"{method} {path}: 401")
                try:
                    return e.code, json.loads(raw)
                except ValueError:
                    return e.code, {"message": raw.decode(errors="replace")[:200]}
            except (urllib.error.URLError, OSError) as e:
                if attempt == tries - 1:
                    raise
                log(f"{method} {path}: {e}; again")
                time.sleep(2 * 2 ** attempt)

    def operation(self, op_id, timeout):
        """The operation once Succeeded, Failed or Blocked."""
        end = time.time() + timeout
        while True:
            st, op = self.call("GET", f"/operations/{op_id}")
            if st == 200 and op["state"] in ("Succeeded", "Failed", "Blocked"):
                return op
            if time.time() > end:
                raise TimeoutError(f"operation {op_id} still {op.get('state') if st == 200 else st}")
            time.sleep(0.5)


def iso_ms(a, b):
    """b - a in ms for two RFC 3339 instants."""
    p = lambda s: datetime.fromisoformat(s.replace("Z", "+00:00"))
    return round((p(b) - p(a)).total_seconds() * 1000)


def ms(a, b):
    return "" if a is None or b is None else round((b - a) * 1000)


def unix_ms(t):
    return "" if t is None else round(t * 1000)


def row(it):
    return ([it.idx, it.name, "portal", unix_ms(it.sent), 0, ms(it.sent, it.ack), ms(it.sent, it.ready),
             ms(it.delete_sent, it.gone), it.error]
            + [ms(it.sent, it.cond.get(c)) if it.ready else "" for c in CONDITIONS]
            + [it.op_ms if it.op_ms is not None else "", it.op_created, it.op_finished,
               it.delete_op_ms if it.delete_op_ms is not None else "", unix_ms(it.ready), unix_ms(it.gone),
               unix_ms(it.delete_sent), it.ws_id, it.op_id, ms(it.sent, it.added)])


def write(out, items, meta):
    with open(os.path.join(out, "items.csv.tmp"), "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(COLUMNS)
        w.writerows(row(it) for it in items)
    os.replace(os.path.join(out, "items.csv.tmp"), os.path.join(out, "items.csv"))
    with open(os.path.join(out, "meta.json"), "w") as f:
        json.dump(meta, f, indent=2)
        f.write("\n")


def body(slug, args, fx):
    return {
        "slug": slug, "displayName": f"A1 {slug}", "clusterId": args.cluster,
        "compute": {"mode": "Shared", "sharedPoolId": args.pool},
        "resources": {"requestsCpu": "100m", "requestsMemory": "128Mi", "limitsCpu": "100m", "limitsMemory": "128Mi",
                      "pods": 4, "requestsStorage": "1Gi", "namespaceQuota": args.namespaces},
        "namespaces": [f"n{i}" for i in range(1, args.namespaces + 1)],
        "network": {"networkPoolId": args.network_pool, "prefixLength": args.prefix_length},
        "bindings": [{"groupId": fx["groupId"], "role": "TenantOwner"}],
    }


def one(it, portal, tracker, args, fx):
    slug = it.name.removeprefix(fx["org"] + "-")
    tracker.expect(it)
    it.sent = time.time()
    st, b = portal.call("POST", f"/organizations/{fx['org']}/workspaces", body(slug, args, fx), key=str(uuid.uuid4()))
    it.ack = time.time()
    if st != 202:
        raise RuntimeError(f"create: HTTP {st} {json.dumps(b)[:300]}")
    it.ws_id, it.op_id = b["workspace"]["id"], b["operation"]["id"]
    op = portal.operation(it.op_id, args.timeout)
    it.op_created, it.op_finished = op["createdAt"], op.get("finishedAt", "")
    if it.op_finished:
        it.op_ms = iso_ms(it.op_created, it.op_finished)
    if op["state"] != "Succeeded":
        raise RuntimeError(f"workspace.create {op['state']}: {op.get('errorCode', '')} {op.get('errorMessage', '')}")
    tracker.wait(f"{it.name} Ready", lambda: it.ready is not None, args.timeout)

    it.delete_sent = time.time()
    st, b = portal.call("DELETE", f"/workspaces/{it.ws_id}?confirmName={slug}")
    if st != 202:
        raise RuntimeError(f"delete: HTTP {st} {json.dumps(b)[:300]}")
    op = portal.operation(b["operation"]["id"], args.timeout)
    if op.get("finishedAt"):
        it.delete_op_ms = iso_ms(op["createdAt"], op["finishedAt"])
    if op["state"] != "Succeeded":
        raise RuntimeError(f"workspace.delete {op['state']}: {op.get('errorCode', '')} {op.get('errorMessage', '')}")
    tracker.wait(f"{it.name} gone", lambda: it.gone is not None, args.timeout)


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--portal", required=True, help="https://portal.<zone>")
    ap.add_argument("--apiserver", required=True, help="https://<control plane>:6443")
    ap.add_argument("--ca", required=True, help="the API server's CA certificate")
    ap.add_argument("--token", required=True, help="file: a token allowed to get, list and watch platformworkspaces")
    ap.add_argument("--fixture", required=True, help="file: org, groupId, cookie, csrf")
    ap.add_argument("--out", required=True)
    ap.add_argument("--n", type=int, default=40)
    ap.add_argument("--prefix", default="a", help="Workspace slugs are <prefix><idx>")
    ap.add_argument("--namespaces", type=int, default=2)
    ap.add_argument("--cluster", default="cluster-a")
    ap.add_argument("--pool", default="shared-general")
    ap.add_argument("--network-pool", default="onboarding-pod-network")
    ap.add_argument("--prefix-length", type=int, default=26)
    ap.add_argument("--timeout", type=float, default=15 * 60, help="seconds per step")
    ap.add_argument("--meta", help="file: JSON merged into meta.json (config, rep, images, commit)")
    args = ap.parse_args()

    fx = json.load(open(args.fixture))
    token = open(args.token).read().strip()
    os.makedirs(args.out, exist_ok=True)
    meta = {"exp": "A1", "mode": "portal", "n": args.n, "namespaces": args.namespaces,
            "prefix_length": args.prefix_length, "runner_host": os.uname().nodename,
            **(json.load(open(args.meta)) if args.meta else {})}

    tracker = Tracker()
    watch = Watch(args.apiserver, token, args.ca, tracker)
    watch.start()
    if not watch.synced.wait(60):
        sys.exit("the watch on platformworkspaces did not start")
    portal = Portal(args.portal, fx["cookie"], fx["csrf"])

    items, code = [], 0
    meta["t_start"] = datetime.now(timezone.utc).isoformat()
    for i in range(1, args.n + 1):
        it = Item(i, f"{fx['org']}-{args.prefix}{i:02d}")
        items.append(it)
        try:
            one(it, portal, tracker, args, fx)
            log(f"{it.name}: op {it.op_ms} ms, ready {ms(it.sent, it.ready)} ms, deleted {ms(it.delete_sent, it.gone)} ms")
        except SessionLost as e:
            it.error = f"session lost: {e}"
            meta["invalid"] = it.error
        except Exception as e:  # an operation Failed, a refusal, a timeout: written, then stop
            it.error = f"{type(e).__name__}: {e}"[:400]
        write(args.out, items, meta)
        if it.error:
            log(f"{it.name}: STOP, {it.error}")
            code = 2
            break
    watch.stop.set()
    meta["t_end"] = datetime.now(timezone.utc).isoformat()
    meta["done"] = sum(1 for it in items if not it.error and it.gone is not None)
    write(args.out, items, meta)
    log(f"done {meta['done']}/{args.n}")
    sys.exit(code)


if __name__ == "__main__":
    main()
