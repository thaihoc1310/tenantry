#!/usr/bin/env python3
"""Demo data for the defence, as on slide 11: tenant Acme (alice owner, joe in
developers, bob in viewers) with Workspaces web and data, and tenant Lab X
(mallory owner) with Workspace ml on the dedicated node k8s-vm4. web runs
deploy/demo-app, installed by joe through kube-a, behind an HTTPS Route; ml
runs it too, installed by mallory, so its Pod shows up on k8s-vm4.

Everything goes through the portal API as the people would do it; the app
goes through tenantry-proxy with joe's own kubectl token. Safe to run again:
what exists is kept. Run from the repository root:

    KUBE_CONTEXT=tenantry-saic deploy/demo/seed.py
"""
import base64
import hashlib
import json
import os
import re
import secrets
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import lab  # noqa: E402

CLUSTER = lab.CLUSTER
ISSUER = f"https://{lab.AUTH}/realms/tenantry"
DEDICATED_NODE = "k8s-vm4"
APP_CHART = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "demo-app")

TENANTS = [
    {"slug": "acme", "name": "Acme", "about": "A company with several product teams.", "owner": "alice",
     "members": {"joe": "developers", "bob": "viewers"},
     "workspaces": [
         {"slug": "web", "displayName": "Web", "namespaces": ["frontend", "backend"],
          "resources": {"requestsCpu": "1", "requestsMemory": "2Gi", "limitsCpu": "2", "limitsMemory": "4Gi",
                        "pods": 10, "requestsStorage": "5Gi", "namespaceQuota": 3}},
         {"slug": "data", "displayName": "Data", "namespaces": ["etl"],
          "resources": {"requestsCpu": "500m", "requestsMemory": "1Gi", "limitsCpu": "1", "limitsMemory": "2Gi",
                        "pods": 5, "requestsStorage": "5Gi", "namespaceQuota": 2}},
     ]},
    {"slug": "labx", "name": "Lab X", "about": "A university research lab.", "owner": "mallory",
     "members": {"alice": "admins"}, "dedicated": True,
     "workspaces": [
         {"slug": "ml", "displayName": "ML", "namespaces": ["training"], "dedicated": True,
          # Dedicated: limits equal requests (the node is reserved, not shared).
          "resources": {"requestsCpu": "2", "requestsMemory": "4Gi", "limitsCpu": "2", "limitsMemory": "4Gi",
                        "pods": 10, "requestsStorage": "5Gi", "namespaceQuota": 2}},
     ]},
]


def ok(what, status, body, *want):
    if status not in want:
        raise RuntimeError(f"{what}: HTTP {status} {json.dumps(body)[:400]}")
    return body


def items(body):
    return body.get("items", []) if isinstance(body, dict) else (body or [])


def operation(p, op_id, what):
    def done():
        o = ok(f"operation {op_id}", *p.api("GET", f"/operations/{op_id}"), 200)
        state = o.get("state") or o.get("status")
        if state == "Failed":
            raise RuntimeError(f"{what}: operation {state}: {o.get('message') or o.get('error')}")
        return o if state == "Succeeded" else None
    lab.wait(what, done, timeout=600, every=3)


def kubectl_token(p):
    """kubectl's OIDC id token for p: the authorization code flow with PKCE on
    p's Keycloak session, as kubelogin does in a browser."""
    redirect = "http://localhost:8000"
    verifier = secrets.token_urlsafe(40)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
    q = urllib.parse.urlencode({"client_id": "kubectl", "response_type": "code", "scope": "openid",
                                "redirect_uri": redirect, "code_challenge": challenge,
                                "code_challenge_method": "S256", "state": secrets.token_hex(4)})

    class Stop(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            if newurl.startswith(redirect):
                raise StopIteration(newurl)
            return super().redirect_request(req, fp, code, msg, headers, newurl)

    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(p.jar), Stop)
    try:
        opener.open(f"{ISSUER}/protocol/openid-connect/auth?{q}", timeout=20)
        raise RuntimeError("Keycloak did not redirect back to kubectl")
    except StopIteration as e:
        code = urllib.parse.parse_qs(urllib.parse.urlparse(str(e.args[0])).query)["code"][0]
    body = urllib.parse.urlencode({"grant_type": "authorization_code", "client_id": "kubectl", "code": code,
                                   "redirect_uri": redirect, "code_verifier": verifier}).encode()
    with urllib.request.urlopen(f"{ISSUER}/protocol/openid-connect/token", data=body, timeout=20) as r:
        return json.load(r)["id_token"]


def ensure_tenant(t, people, adm):
    owner = people[t["owner"]]
    mine = {o["slug"]: o for o in items(ok("my organizations", *owner.api("GET", "/organizations"), 200))}
    org = mine.get(t["slug"])
    if org is None:
        org = ok(f"request {t['slug']}", *owner.api("POST", "/organizations", {
            "slug": t["slug"], "displayName": t["name"], "description": t["about"]}, idempotent=True), 201)
        print(f"{t['slug']}: requested by {t['owner']}")
    if org.get("status", "Pending") == "Pending":
        policy = ok("onboarding policy", *adm.api("GET", "/admin/onboarding-policy"), 200)
        policy["clusterGrant"]["clusterId"] = CLUSTER
        ok(f"approve {t['slug']}", *adm.api("POST", f"/admin/organizations/{org['id']}:approve", {
            "entitlement": policy["entitlement"], "clusterGrant": policy["clusterGrant"]}, idempotent=True), 200)
        print(f"{t['slug']}: approved by the Platform Admin with the default grant")
    org_id = org["id"]

    def synced():
        gs = {g["name"]: g for g in items(ok("groups", *owner.api("GET", f"/organizations/{t['slug']}/groups"), 200))}
        need = ("admins", "developers", "viewers")
        return gs if all(gs.get(n, {}).get("syncStatus") == "Synced" for n in need) else None
    groups = lab.wait(f"{t['slug']} groups in Keycloak", synced, timeout=300)

    members = {m["email"]: m for m in items(ok("members", *owner.api("GET", f"/organizations/{org_id}/members"), 200))}
    for user, group in t["members"].items():
        p = people[user]
        email = f"{user}@{lab.ZONE}"
        if email not in members:
            inv = ok(f"invite {user}", *owner.api("POST", f"/organizations/{org_id}/invitations",
                                                  {"email": email, "role": "OrgAdmin" if group == "admins" else "OrgMember"},
                                                  idempotent=True), 201)
            token = re.search(r"invitations/([^/?#:]+)", inv["link"]).group(1)
            ok(f"{user} accepts", *p.api("POST", f"/invitations/{token}:accept", idempotent=True), 200)
            print(f"{t['slug']}: {user} joined")
        me = ok("me", *p.api("GET", "/me"), 200)
        ok(f"{user} in {group}", *owner.api("PUT", f"/groups/{groups[group]['id']}/members/{me['id']}", idempotent=True), 204)

    if t.get("dedicated"):
        nodes = items(ok("dedicated nodes", *owner.api("GET", f"/organizations/{t['slug']}/clusters/{CLUSTER}/dedicated-nodes"), 200))
        if not any(n["name"] == DEDICATED_NODE for n in nodes):
            change = ok(f"give {DEDICATED_NODE}", *adm.api("PUT", f"/admin/organizations/{org_id}/cluster-grants/{CLUSTER}/dedicated-nodes", {
                "nodes": [{"name": DEDICATED_NODE, "systemReserve": {"cpu": "500m", "memory": "1Gi", "pods": 10}}]}, idempotent=True), 200)
            for o in change.get("operations", []):
                operation(adm, o["id"], f"{DEDICATED_NODE} to {t['slug']}")
            print(f"{t['slug']}: {DEDICATED_NODE} dedicated to it")
    return org_id, groups


def ensure_workspace(t, w, people, groups):
    owner = people[t["owner"]]
    existing = {x["slug"]: x for x in items(ok("workspaces", *owner.api("GET", f"/organizations/{t['slug']}/workspaces"), 200))}
    if w["slug"] in existing:
        return existing[w["slug"]]
    if w.get("dedicated"):
        nodes = items(ok("dedicated nodes", *owner.api("GET", f"/organizations/{t['slug']}/clusters/{CLUSTER}/dedicated-nodes"), 200))
        grant = next(n["id"] for n in nodes if n["name"] == DEDICATED_NODE)
        lab.wait(f"{DEDICATED_NODE} Ready", lambda: True if next(
            n for n in items(owner.api("GET", f"/organizations/{t['slug']}/clusters/{CLUSTER}/dedicated-nodes")[1])
            if n["name"] == DEDICATED_NODE)["nodeState"] == "Ready" else None, timeout=300)
        compute = {"mode": "Dedicated", "dedicatedNodeGrantId": grant}
    else:
        compute = {"mode": "Shared", "sharedPoolId": lab.POOL}
    bindings = [{"groupId": groups["admins"]["id"], "role": "TenantOwner"},
                {"groupId": groups["developers"]["id"], "role": "Developer"},
                {"groupId": groups["viewers"]["id"], "role": "Viewer"}]
    made = ok(f"create {w['slug']}", *owner.api("POST", f"/organizations/{t['slug']}/workspaces", {
        "slug": w["slug"], "displayName": w["displayName"], "clusterId": CLUSTER, "compute": compute,
        "resources": w["resources"], "namespaces": w["namespaces"], "bindings": bindings}, idempotent=True), 202)
    operation(owner, made["operation"]["id"], f"workspace {w['slug']}")
    print(f"{t['slug']}/{w['slug']}: Ready ({compute['mode']})")
    return made["workspace"]


def install_app(user, p, ws, suffix, message, *sets):
    """deploy/demo-app in <ws>-<suffix>, installed by user through kube-a with
    their own kubeconfig: like the portal's, with their token in place of
    kubelogin (kube-a's Let's Encrypt certificate checked by the system
    roots). The file is mode 600 and removed at the end."""
    ns = f"{ws['k8sName']}-{suffix}"
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as cfg:
        os.chmod(cfg.name, 0o600)
        cfg.write(json.dumps({"apiVersion": "v1", "kind": "Config", "current-context": user,
                              "clusters": [{"name": "kube-a", "cluster": {"server": f"https://{lab.KUBE}"}}],
                              "users": [{"name": user, "user": {"token": kubectl_token(p)}}],
                              "contexts": [{"name": user, "context": {"cluster": "kube-a", "user": user}}]}))
        cfg.flush()
        env = {**os.environ, "KUBECONFIG": cfg.name}
        # Not helm status: a Developer may write Secrets but not read them,
        # and helm keeps its releases in Secrets.
        listed = subprocess.run(["kubectl", "-n", ns, "get", "deployment", "web"], capture_output=True, text=True, env=env)
        if listed.returncode != 0:
            out = subprocess.run(["helm", "-n", ns, "install", "web", APP_CHART, "--wait", "--timeout", "5m",
                                  "--set", f"message={message}", *sets], capture_output=True, text=True, env=env)
            if out.returncode != 0:
                raise RuntimeError(f"{user}'s helm install in {ns}: {out.stderr or out.stdout}")
            print(f"{ns}: {user} installed demo-app through kube-a")
    return ns


def ensure_route(p, ws, ns):
    routes = items(ok("routes", *p.api("GET", f"/workspaces/{ws['id']}/routes"), 200))
    route = next((r for r in routes if r["name"] == "web"), None)
    if route is None:
        change = ok("route", *p.api("POST", f"/workspaces/{ws['id']}/routes",
                                    {"namespace": ns, "name": "web", "service": "web", "port": 80}, idempotent=True), 202)
        operation(p, change["operation"]["id"], "route web")
        route = change["route"]
    url = route["url"]
    lab.wait(f"{url} answers", lambda: True if lab.get(url)[0] == 200 else None, timeout=300)
    print(f"{ns}: {url}")


def main():
    password = lab.secret("keycloak", "keycloak-realm", "DEMO_USER_PASSWORD")
    adm = lab.Portal("admin", lab.secret("keycloak", "keycloak-realm", "PLATFORM_ADMIN_PASSWORD"))
    people = {u: lab.Portal(u, password) for u in lab.DEMO_USERS}
    for t in TENANTS:
        _, groups = ensure_tenant(t, people, adm)
        for w in t["workspaces"]:
            ws = ensure_workspace(t, w, people, groups)
            if (t["slug"], w["slug"]) == ("acme", "web"):
                ensure_route(people["alice"], ws, install_app("joe", people["joe"], ws, "frontend", "Hello from Acme's web Workspace"))
            if (t["slug"], w["slug"]) == ("labx", "ml"):
                # Dedicated Workspaces take Guaranteed Pods only: limits equal requests.
                install_app("mallory", people["mallory"], ws, "training", "Lab X on its dedicated node",
                            "--set", "resources.requests.cpu=100m", "--set", "resources.limits.cpu=100m",
                            "--set", "resources.requests.memory=64Mi", "--set", "resources.limits.memory=64Mi")


if __name__ == "__main__":
    main()
