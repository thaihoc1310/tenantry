#!/usr/bin/env python3
"""The server side of a benchmark F1/F2 run, sampled on the runner next to
the cluster (not on the machine that started it, which may sleep), with
kubectl and a short-lived token of test/load/f-sampler.yaml.

  every 15 s     Postgres client connections (psql in postgres-0), kubectl top
                 of the platform's Pods, the provisioning worker's metrics:
                 one JSON line in metrics.jsonl. Past 80 % of max_connections,
                 k6 is stopped (SIGINT to its systemd unit) and stopped.json says why.
  at each hold   the API's request-duration buckets, every API Pod scraped
                 on its own and summed, at the hold's start and end: edges.jsonl.

The holds come from the scenario start that api.js prints in k6.log
(MODE=levels), LEVELS, RAMP_S and HOLD_S. Ends when <k6.exit> exists.

  sampler.py --dir D --levels 10,25 --ramp 60 --hold 180 --k6-unit UNIT
"""
import argparse
import json
import os
import re
import subprocess
import time

NS = "tenantry-system"
DURATION = "tenantry_api_request_duration_seconds"


def kubectl(*args, timeout=20):
    r = subprocess.run(["kubectl", *args], capture_output=True, text=True, timeout=timeout)
    if r.returncode != 0:
        raise RuntimeError(r.stderr.strip()[:200])
    return r.stdout


def attempt(f):
    try:
        return f()
    except Exception as e:  # a missed sample is written as such, the run goes on
        return {"error": str(e)[:200]}


def postgres():
    out = kubectl("-n", NS, "exec", "postgres-0", "--", "sh", "-c",
                  'psql -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-tenantry}" -At -F " " -c '
                  "\"SELECT current_setting('max_connections'), count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'\"")
    mx, used = out.split()
    return {"max": int(mx), "used": int(used)}


def scrape(service):
    out = {}
    for line in kubectl("get", "--raw", f"/api/v1/namespaces/{NS}/services/{service}:metrics/proxy/metrics").splitlines():
        if line.startswith("tenantry_") and "_bucket{" not in line:
            k, _, v = line.rpartition(" ")
            out[k] = float(v)
    return out


def api_buckets():
    pods = kubectl("-n", NS, "get", "pod", "-l", "app.kubernetes.io/component=api", "-o", "name").split()
    pods = [p.removeprefix("pod/") for p in pods]
    total = {}
    for pod in pods:
        for line in kubectl("get", "--raw", f"/api/v1/namespaces/{NS}/pods/{pod}:9090/proxy/metrics").splitlines():
            if line.startswith(DURATION + "_bucket{"):
                k, _, v = line.rpartition(" ")
                total[k] = total.get(k, 0) + float(v)
    return {"pods": pods, "buckets": total}


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--dir", required=True)
    ap.add_argument("--levels", required=True)
    ap.add_argument("--ramp", type=float, required=True)
    ap.add_argument("--hold", type=float, required=True)
    ap.add_argument("--k6-unit", required=True)
    a = ap.parse_args()
    levels = [int(x) for x in a.levels.split(",")]
    k6log, done = os.path.join(a.dir, "k6.log"), os.path.join(a.dir, "k6.exit")
    started, edges, last, stopped = 0, {}, 0.0, None

    def edge(level, which):
        if (level, which) in edges:
            return
        s = attempt(api_buckets)
        if "error" not in s:
            edges[(level, which)] = True
            with open(os.path.join(a.dir, "edges.jsonl"), "a") as f:
                f.write(json.dumps({"t": round(time.time() * 1000), "level": level, "edge": which, **s}) + "\n")

    while True:
        now = time.time()
        if not started and os.path.exists(k6log):
            m = re.search(r"scenario started at (\d+)", open(k6log, errors="replace").read())
            started = int(m.group(1)) / 1000 if m else 0
        due = []
        if started:
            for i, level in enumerate(levels):
                due.append((started + i * (a.ramp + a.hold) + a.ramp, level, "start"))
                due.append((started + (i + 1) * (a.ramp + a.hold), level, "end"))
            for at, level, which in due:
                if now >= at:
                    edge(level, which)
        if now - last >= 15:
            last = now
            pg = attempt(postgres)
            top = attempt(lambda: kubectl("-n", NS, "top", "pod", "--no-headers"))
            sample = {"t": round(now * 1000), "pg": pg, "top": top,
                      "provisioning": attempt(lambda: scrape("tenantry-worker-provisioning-metrics"))}
            with open(os.path.join(a.dir, "metrics.jsonl"), "a") as f:
                f.write(json.dumps(sample) + "\n")
            if "used" in pg and pg["used"] > 0.8 * pg["max"] and not stopped:
                stopped = f"Postgres {pg['used']} of {pg['max']} client connections, past 80 %"
                with open(os.path.join(a.dir, "stopped.json"), "w") as f:
                    json.dump([stopped], f)
                subprocess.run(["systemctl", "kill", "-s", "INT", a.k6_unit])
        if os.path.exists(done):
            for at, level, which in due:  # an edge still owed (k6 stopped early): taken now, marked late
                if now >= at:
                    edge(level, which)
            return
        # Sleep to the next edge or sample, whichever comes first (at most 1 s late).
        nxt = min([at for at, lv, w in due if (lv, w) not in edges and at > now] + [last + 15])
        time.sleep(max(0.05, min(1.0, nxt - time.time())))


if __name__ == "__main__":
    main()
