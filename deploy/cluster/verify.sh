#!/usr/bin/env bash
# shellcheck disable=SC2317 # helpers below are called through check()
# Check that the foundation does what it is for. Runs every check, prints one
# line per check, and exits non-zero if any failed.
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"

failed=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1${2:+: $2}"; failed=1; }

# check NAME COMMAND...: PASS when COMMAND succeeds, FAIL with its output otherwise.
# check keeps a command's stdout and stderr; notes for the terminal go to fd 3.
exec 3>&1
check() {
  local name="$1" out
  shift
  if out="$("$@" 2>&1)"; then pass "${name}"; else fail "${name}" "${out}"; fi
}

# kdelete ARGS...: kubectl delete ARGS, tried again up to 3 times when the
# connection to the API server drops before the answer ("unexpected EOF",
# "connection reset by peer"). From the laptop, over its VPN, such a delete
# sometimes never reaches the API server (it finishes in under a second there;
# docs/report/eof-path.md). A retry adds --ignore-not-found, in case the
# first one did get through. Any other error, a refusal included, is not
# retried and fails at once.
kdelete() {
  local out cut retry extra=()
  for retry in 0 1 2 3; do
    if out="$(kubectl delete "$@" "${extra[@]}" 2>&1)"; then return 0; fi
    cut="$(grep -oiE 'unexpected EOF|connection reset by peer|http2: client connection lost' <<<"${out}" | head -1)"
    [[ -n "${cut}" && "${retry}" -lt 3 ]] || { echo "${out}" >&2; return 1; }
    echo "      (kubectl delete $* cut off: ${cut}; retry $((retry + 1)) of 3)" >&3
    extra=(--ignore-not-found)
  done
}

field_is() { # resource (kind/name), jsonpath, expected value[, namespace]
  local got
  got="$(kubectl get "$1" ${4:+-n "$4"} -o jsonpath="$2")"
  [[ "${got}" == "$3" ]] || { echo "got '${got}', want '$3'"; return 1; }
}

for node in ${SYSTEM_NODES}; do
  check "${node} is in the system pool" \
    field_is "node/${node}" '{.metadata.labels.tenantry\.io/compute-pool}' system
  check "${node} keeps other Pods off" \
    field_is "node/${node}" '{.spec.taints[?(@.key=="tenantry.io/compute-pool")].effect}' NoSchedule
done
# The operator labels the shared pool's nodes from PlatformSharedPool (M6).
for node in ${SHARED_NODES}; do
  check "${node} is in the shared pool" \
    field_is "node/${node}" '{.metadata.labels.tenantry\.io/compute-pool}' shared-general
done

# Namespace for the probes below, held to the restricted Pod Security level
# like the namespaces of the platform.
ensure_namespace cluster-verify restricted

check "standard is the default StorageClass" \
  field_is storageclass/standard '{.metadata.annotations.storageclass\.kubernetes\.io/is-default-class}' true

# probe MANIFEST NAMESPACE POD: run a one-shot Pod (with whatever else the
# manifest holds) and pass when it prints "ok". The manifest is deleted again
# either way, leftovers of an interrupted run first.
# Probes run inside `if` (in check), where bash ignores set -e: every step
# that can fail ends with `|| return 1`.
probe() {
  local manifest="${CLUSTER_DIR}/manifests/$1" ns="$2" pod="$3" out phase
  kdelete -f "${manifest}" --ignore-not-found --wait >/dev/null || return 1
  kubectl apply -f "${manifest}" >/dev/null || return 1
  kubectl -n "${ns}" wait "pod/${pod}" --for=jsonpath='{.status.phase}'=Succeeded --timeout=2m >/dev/null
  phase="$(kubectl -n "${ns}" get pod "${pod}" -o jsonpath='{.status.phase}' 2>&1)"
  out="$(kubectl -n "${ns}" logs "${pod}" 2>&1)"
  kdelete -f "${manifest}" --wait >/dev/null || return 1
  [[ "${phase}" == Succeeded && "${out}" == ok ]] || { echo "Pod ${phase}: ${out}"; return 1; }
}
check "a PVC on standard binds and a non-root Pod writes to it" \
  probe verify-storage.yaml cluster-verify storage-probe

certificates_ready() {
  local all not_ready
  all="$(kubectl get certificates -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}')" || return 1
  [[ -n "${all}" ]] || { echo "no Certificate at all"; return 1; }
  not_ready="$(grep -v '=True$' <<<"${all}" || true)"
  [[ -z "${not_ready}" ]] || { echo "${not_ready}"; return 1; }
}
check "every Certificate is Ready" certificates_ready

# The roots CLUSTER_ISSUER's certificates chain up to: staging roots are in no
# system trust store, so every HTTPS check names the roots explicitly.
le_roots="$(mktemp)"
trap 'rm -f "${le_roots}"' EXIT
letsencrypt_roots >"${le_roots}"
ca_args=(--cacert "${le_roots}")

https_ok() { # url, text the body must contain
  local body
  body="$(curl -fsS --max-time 10 "${ca_args[@]}" "$1")" || return 1
  [[ "${body}" == *"$2"* ]] || { echo "body does not contain '$2'"; return 1; }
}
redirects_to_https() { # host
  local got
  got="$(curl -sS --max-time 10 -o /dev/null -w '%{http_code} %{redirect_url}' "http://$1/")" || return 1
  # 301 for GET (308 for other methods): both are permanent redirects.
  [[ "${got}" == "301 https://$1/" ]] || { echo "got '${got}'"; return 1; }
}
check "https://demo.${APPS_DOMAIN} answers with a valid certificate" https_ok "https://demo.${APPS_DOMAIN}/" "Hostname: whoami"
check "http://demo.${APPS_DOMAIN} redirects to HTTPS" redirects_to_https "demo.${APPS_DOMAIN}"

check "PostgreSQL is ready" \
  field_is statefulset/postgres '{.status.readyReplicas}' 1 tenantry-system
check "each role opens its own database and only that one" \
  probe verify-postgres.yaml tenantry-system postgres-probe

status_is() { # url, expected HTTP status
  local got
  got="$(curl -sS --max-time 10 "${ca_args[@]}" -o /dev/null -w '%{http_code}' "$1")" || return 1
  [[ "${got}" == "$2" ]] || { echo "got ${got}"; return 1; }
}

# keycloak_token: an access token from the confidential client cluster-verify
# (client credentials). The secret reaches curl on stdin, not on its command line.
# keycloak_token [CLIENT SECRET_KEY]: the same for another confidential client.
keycloak_token() {
  local client="${1:-cluster-verify}" key="${2:-CLUSTER_VERIFY_CLIENT_SECRET}" secret
  secret="$(kubectl -n keycloak get secret keycloak-realm -o jsonpath="{.data.${key}}" | base64 -d)" || return 1
  printf 'user = "%s:%s"\n' "${client}" "${secret}" |
    curl -fsS --max-time 10 "${ca_args[@]}" --config - -d grant_type=client_credentials \
      "https://${AUTH_HOST}/realms/tenantry/protocol/openid-connect/token" |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["access_token"])'
}
jwt_claim() { # token, claim: the claim of the token's payload, as JSON
  python3 -c 'import base64, json, sys
p = sys.argv[1].split(".")[1]
print(json.dumps(json.loads(base64.urlsafe_b64decode(p + "=" * (-len(p) % 4))).get(sys.argv[2])))' "$1" "$2"
}
token_for_kubernetes() {
  local token iss aud
  token="$(keycloak_token)" || return 1
  iss="$(jwt_claim "${token}" iss)" aud="$(jwt_claim "${token}" aud)"
  [[ "${iss}" == "\"https://${AUTH_HOST}/realms/tenantry\"" && "${aud}" == *'"kubernetes"'* ]] ||
    { echo "iss ${iss}, aud ${aud}"; return 1; }
}

# Whether the realm runs Keycloak's fine-grained admin permissions v2, read
# with kcadm in the Keycloak Pod (its bootstrap admin, never printed).
fgap_enabled() {
  kubectl -n keycloak exec -i keycloak-0 -- bash -s <<'SH'
set -euo pipefail
kcadm=/opt/keycloak/bin/kcadm.sh
cfg=$(mktemp); trap 'rm -f "$cfg"' EXIT
$kcadm config credentials --config "$cfg" --server http://localhost:8080 --realm master \
  --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$KC_BOOTSTRAP_ADMIN_PASSWORD" >/dev/null
$kcadm get realms/tenantry --config "$cfg" --fields adminPermissionsEnabled --format csv --noquotes
SH
}
# The group sync worker's service account (tenantry-sync) and what its token
# carries, with the admin API scope (IMPLEMENTATION-PLAN §5.2):
# - with fine-grained admin permissions (architecture/06 §7, keycloak-fgap.py):
#   exactly query-users and query-groups of realm-management, the rest coming
#   from the permissions, which keycloak-fgap.py check verifies (no group with
#   a role mapping, every platform-admin in the marker group, the denying
#   permission in place);
# - without: exactly manage-users and query-groups. This branch goes once
#   the permissions are on the lab.
sync_token_rights() {
  local token access scope want fgap roles out
  fgap="$(fgap_enabled)" || { echo "cannot read the realm's adminPermissionsEnabled"; return 1; }
  want='["manage-users", "query-groups"]'
  [[ "${fgap}" == true ]] && want='["query-groups", "query-users"]'
  token="$(keycloak_token tenantry-sync TENANTRY_SYNC_CLIENT_SECRET)" || return 1
  access="$(jwt_claim "${token}" resource_access)" scope="$(jwt_claim "${token}" scope)"
  roles="$(python3 -c 'import json, sys; a = json.loads(sys.argv[1]) or {}; print(json.dumps(sorted(a.get("realm-management", {}).get("roles", []))) if list(a) == ["realm-management"] else "other clients: " + sys.argv[1])' "${access}")"
  [[ "${roles}" == "${want}" && " ${scope//\"/} " == *" kc-admin-api "* ]] ||
    { echo "admin permissions ${fgap}: realm-management roles ${roles}, want ${want}; scope ${scope}"; return 1; }
  if [[ "${fgap}" == true ]]; then
    [[ -f "${CLUSTER_DIR}/keycloak-fgap.py" ]] || { echo "admin permissions are on but keycloak-fgap.py is missing"; return 1; }
    out="$(python3 "${CLUSTER_DIR}/keycloak-fgap.py" check | kubectl -n keycloak exec -i keycloak-0 -- bash -s 2>&1)" ||
      { tail -3 <<<"${out}"; return 1; }
  fi
}

check "Keycloak is ready" field_is statefulset/keycloak '{.status.readyReplicas}' 1 keycloak
check "https://${AUTH_HOST} serves the tenantry realm" \
  https_ok "https://${AUTH_HOST}/realms/tenantry/.well-known/openid-configuration" "\"issuer\":\"https://${AUTH_HOST}/realms/tenantry\""
check "the master realm is not reachable from outside" status_is "https://${AUTH_HOST}/realms/master/.well-known/openid-configuration" 404
check "the admin console is not reachable from outside" status_is "https://${AUTH_HOST}/admin/" 404
check "Keycloak issues a token for the kubernetes audience" token_for_kubernetes
check "tenantry-sync may manage users and query groups, nothing more" sync_token_rights
check "Mailpit, where Keycloak sends verification mail, is ready" field_is deployment/mailpit '{.status.availableReplicas}' 1 keycloak

# accepts_keycloak_token SERVER CA_FILE: present a Keycloak token alone (a
# kubeconfig with that server and nothing else, so the admin certificate is
# not sent too) and ask who that is: the answer must be oidc:<sub>.
accepts_keycloak_token() {
  local token sub dir got
  token="$(keycloak_token)" || return 1
  sub="$(jwt_claim "${token}" sub | tr -d '"')"
  dir="$(mktemp -d)" && chmod 700 "${dir}"
  cp "$2" "${dir}/ca.crt"
  cat >"${dir}/kubeconfig" <<KUBECONFIG
apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "$1", certificate-authority: ${dir}/ca.crt}}]
users: [{name: u, user: {token: "${token}"}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
current-context: c
KUBECONFIG
  got="$(KUBECONFIG="${dir}/kubeconfig" command kubectl auth whoami -o jsonpath='{.status.userInfo.username}' 2>&1)"
  rm -rf "${dir}"
  [[ "${got}" == "oidc:${sub}" ]] || { echo "got '${got}', want 'oidc:${sub}'"; return 1; }
}
apiserver_ca="$(mktemp)"
trap 'rm -f "${le_roots}" "${apiserver_ca}"' EXIT
command kubectl config view --raw --minify --context "${KUBE_CONTEXT}" \
  -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"${apiserver_ca}"
apiserver_url="$(command kubectl config view --minify --context "${KUBE_CONTEXT}" -o jsonpath='{.clusters[0].cluster.server}')"
check "kube-apiserver accepts that token as oidc:<sub>" accepts_keycloak_token "${apiserver_url}" "${apiserver_ca}"

# refused_by MESSAGE SELECTOR: the probe Pod with that label is refused, and
# the refusal names the admission plugin's rule.
refused_by() {
  local out
  if out="$(kubectl apply --dry-run=server -l "$2" -f "${CLUSTER_DIR}/manifests/verify-placement.yaml" 2>&1)"; then
    echo "accepted: ${out}"; return 1
  fi
  [[ "${out}" == *"$1"* ]] || { echo "refused for another reason: ${out}"; return 1; }
}
kubectl apply -l '!probe' -f "${CLUSTER_DIR}/manifests/verify-placement.yaml" >/dev/null
check "PodNodeSelector refuses a Pod that leaves its namespace's nodes" \
  refused_by "conflicts with its namespace node label selector" probe=node-selector
check "PodTolerationRestriction refuses a toleration its namespace does not allow" \
  refused_by "conflict with its namespace whitelist" probe=tolerations
check "PodTolerationRestriction accepts a toleration its namespace allows" \
  kubectl apply --dry-run=server -l probe=own-toleration -f "${CLUSTER_DIR}/manifests/verify-placement.yaml"

no_rights() { # subject: must not read Pods or Secrets anywhere
  if kubectl auth can-i list secrets --all-namespaces --as="$1" >/dev/null 2>&1 ||
    kubectl auth can-i list pods --all-namespaces --as="$1" >/dev/null 2>&1; then
    echo "$1 can list Pods or Secrets"; return 1
  fi
}

ready_endpoints() { # Service in tenantry-operator
  local addresses
  addresses="$(kubectl -n tenantry-operator get endpointslices -l "kubernetes.io/service-name=$1" \
    -o jsonpath='{.items[*].endpoints[?(@.conditions.ready==true)].addresses[*]}')" || return 1
  [[ -n "${addresses}" ]] || { echo "$1 has no ready endpoints"; return 1; }
}

webhook_endpoints() {
  local kind refs services service
  for kind in mutatingwebhookconfigurations validatingwebhookconfigurations; do
    refs="$(kubectl get "${kind}" -o jsonpath='{range .items[*].webhooks[*]}{.clientConfig.service.namespace}{" "}{.clientConfig.service.name}{"\n"}{end}')" || return 1
    services="$(awk '$1 == "tenantry-operator" { print $2 }' <<<"${refs}" | sort -u)"
    [[ -n "${services}" ]] || { echo "${kind} has no Service in tenantry-operator"; return 1; }
    while read -r service; do
      ready_endpoints "${service}" || return 1
    done <<<"${services}"
  done
}

check "tenantry-proxy is ready" field_is deployment/tenantry-proxy '{.status.availableReplicas}' 1 tenantry-operator
check "tenantry-proxy Service has ready endpoints" ready_endpoints tenantry-proxy
check "tenantry-proxy serves /healthz through the ingress" status_is "https://${KUBE_HOST}/healthz" 200
check "tenantry-proxy serves /readyz through the ingress" status_is "https://${KUBE_HOST}/readyz" 200
check "https://${KUBE_HOST} (tenantry-proxy) accepts the token as oidc:<sub>" \
  accepts_keycloak_token "https://${KUBE_HOST}" "${le_roots}"
check "Headlamp is ready" field_is deployment/headlamp '{.status.availableReplicas}' 1 headlamp-system
check "https://${CONSOLE_HOST} (Headlamp) answers with a valid certificate" https_ok "https://${CONSOLE_HOST}/" "Headlamp"
check "Headlamp's ServiceAccount has no Kubernetes rights" no_rights system:serviceaccount:headlamp-system:headlamp

# ---- Workspace Operator (make deploy-operator, IMPLEMENTATION-PLAN M6) ------
inventory_complete() {
  local nodes reported
  nodes="$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{end}')" || return 1
  reported="$(kubectl get platformnodeinventory cluster -o jsonpath='{range .status.nodes[*]}{.name}{" "}{end}')" || return 1
  [[ "${reported}" == "${nodes}" ]] || { echo "reports '${reported}', nodes are '${nodes}'"; return 1; }
}
# can_i SUBJECT_ARGS VERB RESOURCE WANT: kubectl auth can-i in cluster-verify.
can_i() {
  local got
  # shellcheck disable=SC2086 # $1 holds several flags
  got="$(kubectl auth can-i $1 "$2" "$3" -n cluster-verify 2>/dev/null)"
  [[ "${got}" == "$4" ]] || { echo "can-i $2 $3 ($1): got ${got}, want $4"; return 1; }
}
# The Developer and Viewer roles, bound in cluster-verify as they are in a
# Workspace's Namespaces (architecture/06 §8; envtest checks more).
tenant_roles() {
  local dev="--as=oidc:verify-dev --as-group=oidc:verify:dev" view="--as=oidc:verify-view --as-group=oidc:verify:view"
  kubectl -n cluster-verify create rolebinding verify-developer --clusterrole=tenantry:tenant-developer \
    --group=oidc:verify:dev --dry-run=client -o yaml | kubectl apply -f - >/dev/null || return 1
  kubectl -n cluster-verify create rolebinding verify-viewer --clusterrole=tenantry:tenant-viewer \
    --group=oidc:verify:view --dry-run=client -o yaml | kubectl apply -f - >/dev/null || return 1
  local ok=0
  can_i "${dev}" create deployments.apps yes && can_i "${dev}" create pods/exec yes &&
    can_i "${dev}" get secrets no && can_i "${dev}" create rolebindings no && can_i "${dev}" create ingresses no &&
    can_i "${view}" list pods yes && can_i "${view}" get pods/log yes &&
    can_i "${view}" get secrets no && can_i "${view}" create pods/exec no && can_i "${view}" delete pods no || ok=1
  kubectl -n cluster-verify delete rolebinding verify-developer verify-viewer >/dev/null || return 1
  return "${ok}"
}
# The provisioning worker is the central plane's only credential in the
# cluster (ADR-0010): it writes the tenantry.io CRs the operator renders and
# reads the inventory, nothing more. Asked with the groups a token of it
# carries, so a grant to every ServiceAccount would show too.
worker_rights() {
  local as="--as=system:serviceaccount:tenantry-system:tenantry-worker-provisioning"
  as+=" --as-group=system:serviceaccounts --as-group=system:serviceaccounts:tenantry-system --as-group=system:authenticated"
  local want verb res sub got bad=""
  # A subresource goes in --subresource: can-i reads "x/status" as an object named status.
  while read -r want verb res sub; do
    # shellcheck disable=SC2086 # $as holds several flags
    got="$(kubectl auth can-i ${as} "${verb}" "${res}" ${sub:+--subresource="${sub}"} --all-namespaces 2>/dev/null)"
    [[ "${got}" == "${want}" ]] || bad+=" ${verb} ${res}${sub:+/${sub}}=${got:-error}"
  done <<'EOF'
yes create platformworkspaces.tenantry.io
yes patch platformworkspaces.tenantry.io
yes delete platformworkspaces.tenantry.io
yes create platformnodegrants.tenantry.io
yes create platformsharedpools.tenantry.io
yes get platformnodeinventories.tenantry.io
no patch platformworkspaces.tenantry.io status
no patch platformnodeinventories.tenantry.io
no get secrets
no list nodes
no patch nodes
no create namespaces
no create pods
no create validatingadmissionpolicies.admissionregistration.k8s.io
no create ippools.crd.projectcalico.org
no create rolebindings.rbac.authorization.k8s.io
no create clusterrolebindings.rbac.authorization.k8s.io
no impersonate users
no impersonate groups
no impersonate serviceaccounts
EOF
  [[ -z "${bad}" ]] || { echo "unexpected:${bad}"; return 1; }
}
no_operator_rights() { # subject
  if kubectl auth can-i create certificates.cert-manager.io --all-namespaces --as="$1" >/dev/null 2>&1 ||
    kubectl auth can-i get secrets --all-namespaces --as="$1" >/dev/null 2>&1; then
    echo "$1 can write Certificates or read Secrets"; return 1
  fi
}
# Tenant Pods take addresses outside clusterCIDR; kube-proxy must still see
# them as local (75-kube-proxy.sh) or it SNATs their calls to Services.
kube_proxy_by_interface() {
  local conf
  conf="$(kubectl -n kube-system get configmap kube-proxy -o jsonpath='{.data.config\.conf}')" || return 1
  if ! grep -q '^detectLocalMode: InterfaceNamePrefix$' <<<"${conf}" || ! grep -q '^  interfaceNamePrefix: cali$' <<<"${conf}"; then
    echo "kube-proxy does not detect local Pods by the cali prefix"; return 1;
  fi
}
# service_path: a Pod from a pool outside clusterCIDR calls a Service whose
# backend runs on another node and is seen with its own address. The client
# runs on a shared node, where tenant Pods run; the server on the second
# shared node, or, with one shared node (the lab since wk3 left), on the first
# system node: the Pods name their node, so its taint does not keep them off.
# The Namespace goes before the pool, which Calico frees once its Pods are gone.
service_path() {
  local server client manifest ns=cluster-verify-service-path out phase ok=0
  read -r client server _ <<<"${SHARED_NODES}"
  [[ -n "${server}" ]] || read -r server _ <<<"${SYSTEM_NODES}"
  [[ -n "${client}" && -n "${server}" && "${server}" != "${client}" ]] || { echo "needs a shared node and another node"; return 1; }
  manifest="$(mktemp)" || return 1
  sed -e "s/__SERVER_NODE__/${server}/" -e "s/__CLIENT_NODE__/${client}/" \
    "${CLUSTER_DIR}/manifests/verify-service-path.yaml" >"${manifest}"
  kdelete namespace "${ns}" --ignore-not-found --wait >/dev/null &&
    kubectl apply -f "${manifest}" >/dev/null || ok=1
  if [[ "${ok}" == 0 ]]; then
    kubectl -n "${ns}" wait pod/client --for=jsonpath='{.status.phase}'=Succeeded --timeout=3m >/dev/null
    phase="$(kubectl -n "${ns}" get pod client -o jsonpath='{.status.phase}' 2>&1)"
    out="$(kubectl -n "${ns}" logs client 2>&1)"
    [[ "${phase}" == Succeeded && "${out}" == ok ]] || { echo "Pod ${phase}: ${out}"; ok=1; }
  fi
  kdelete namespace "${ns}" --ignore-not-found --wait >/dev/null || ok=1
  kdelete ippools.projectcalico.org "${ns}" --ignore-not-found >/dev/null || ok=1
  rm -f "${manifest}"
  return "${ok}"
}
apiservices_available() {
  local down
  down="$(kubectl get apiservices -o jsonpath='{range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Available")].status}{"\n"}{end}' | grep -v '=True$')"
  [[ -z "${down}" ]] || { echo "not Available: ${down}"; return 1; }
}
# through_proxy TOKEN PATH: the body and HTTP status of a GET through tenantry-proxy.
through_proxy() {
  curl -sS --max-time 10 "${ca_args[@]}" -H "Authorization: Bearer $1" -w '\n%{http_code}' "https://${KUBE_HOST}$2"
}
proxy_namespaces() {
  through_proxy "$1" /api/v1/namespaces | python3 -c 'import json, sys
body, code = sys.stdin.read().rsplit("\n", 1)
names = sorted(i["metadata"]["name"] for i in json.loads(body)["items"])
print(code, *names, sep="\n")'
}
wait_for_workspace_ready() {
  local resource="$1" deadline=$((SECONDS + 120)) snapshot phase observed generation
  while (( SECONDS < deadline )); do
    if snapshot="$(kubectl get "${resource}" --request-timeout=5s -o jsonpath='{.status.phase}{"|"}{.status.observedGeneration}{"|"}{.metadata.generation}' 2>&1)"; then
      IFS='|' read -r phase observed generation <<<"${snapshot}"
      if [[ "${phase}" == Ready && -n "${observed}" && "${observed}" == "${generation}" ]]; then
        return 0
      fi
    fi
    sleep 2
  done
  echo "${resource} did not reach Ready at its current generation within 2m (phase|observedGeneration|generation): ${snapshot}"
  return 1
}
# The operator's probe can see the Namespaces of every Workspace through
# tenantry-proxy. Node listing must be empty or forbidden, with HTTP 403 on
# individual Nodes, their subresources, the watch and metrics.
proxy_view() {
  local ws=cluster-verify-proxy token guest_token out ok=0 node path workspaces expected
  read -r node _ <<<"${SHARED_NODES}"
  kubectl apply -f "${CLUSTER_DIR}/manifests/verify-proxy.yaml" >/dev/null || return 1
  wait_for_workspace_ready "platformworkspace/${ws}" || ok=1
  if [[ "${ok}" == 0 ]]; then
    token="$(kubectl -n tenantry-operator create token tenantry-proxy-probe --duration=10m)" &&
      workspaces="$(kubectl get platformworkspaces -o jsonpath='{range .items[*]}{.metadata.name}{","}{end}')" &&
      expected="$(kubectl get namespaces -l "tenantry.io/workspace in (${workspaces%,})" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | LC_ALL=C sort)" || ok=1
  fi
  if [[ "${ok}" == 0 ]]; then
    out="$(proxy_namespaces "${token}")" || ok=1
    if ! grep -Fxq "${ws}-web" <<<"${expected}" || [[ "${out}" != "200"$'\n'"${expected}" ]]; then
      echo "Namespaces through the proxy: ${out}; expected: ${expected}"; ok=1
    fi
    out="$(through_proxy "${token}" /api/v1/namespaces/cluster-verify | tail -1)"
    [[ "${out}" == 403 ]] || { echo "cluster-verify Namespace through the proxy: ${out}, want 403"; ok=1; }
    if guest_token="$(kubectl -n cluster-verify create token default --duration=10m)"; then
      out="$(proxy_namespaces "${guest_token}")" || ok=1
      [[ "${out}" == 200 ]] || { echo "Namespaces through the proxy without Workspace membership: ${out}, want an empty list"; ok=1; }
      out="$(through_proxy "${guest_token}" "/api/v1/namespaces/${ws}-web" | tail -1)"
      [[ "${out}" == 403 ]] || { echo "${ws}-web through the proxy without Workspace membership: ${out}, want 403"; ok=1; }
    else
      ok=1
    fi
    out="$(through_proxy "${token}" /api/v1/nodes | python3 -c 'import json, sys; body, code = sys.stdin.read().rsplit("\n", 1); print(code if code != "200" else code + " " + str(len(json.loads(body)["items"])))')"
    [[ "${out}" == "200 0" || "${out}" == 403 ]] || { echo "Node list through the proxy: ${out}"; ok=1; }
    for path in "/api/v1/nodes/${node}" "/api/v1/nodes/${node}/status" "/api/v1/nodes/${node}/proxy/healthz" \
      "/api/v1/watch/nodes" "/apis/metrics.k8s.io/v1beta1/nodes/${node}"; do
      out="$(through_proxy "${token}" "${path}" | tail -1)"
      [[ "${out}" == 403 ]] || { echo "${path} through the proxy: ${out}, want 403"; ok=1; }
    done
  fi
  kdelete -f "${CLUSTER_DIR}/manifests/verify-proxy.yaml" --wait --timeout=2m >/dev/null || ok=1
  return "${ok}"
}
check "the Workspace Operator is ready" field_is deployment/tenantry-operator '{.status.availableReplicas}' 1 tenantry-operator
check "the registered admission webhook Services have ready endpoints" webhook_endpoints
check "PlatformNodeInventory reports every node" inventory_complete
check "Developer and Viewer have the rights of architecture/06 §8, no more" tenant_roles
check "the operator may not touch certificates or Secrets" \
  no_operator_rights system:serviceaccount:tenantry-operator:tenantry-operator
check "the provisioning worker may write tenantry.io CRs and nothing else" worker_rights
check "kube-proxy detects local Pods by interface, not by clusterCIDR" kube_proxy_by_interface
check "a Pod outside clusterCIDR calls a Service on another node without SNAT" service_path
check "every APIService is Available" apiservices_available
check "through tenantry-proxy the probe sees Workspace Namespaces and no Node" proxy_view

exit "${failed}"
