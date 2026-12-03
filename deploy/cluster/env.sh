# shellcheck shell=bash disable=SC2034 # the variables are used by the scripts that source this file
# Settings shared by every script in deploy/cluster. Sourced, never run.
# Each script sources this first, so running one on its own is safe too.
set -euo pipefail

# The cluster these scripts are written for. Every kubectl and helm call is
# pinned to this context, whatever `kubectl config current-context` says, so
# the scripts cannot hit another cluster.
KUBE_CONTEXT="${KUBE_CONTEXT:-hocbt@kubernetes}"
kubectl() { command kubectl --context "${KUBE_CONTEXT}" "$@"; }
export HELM_KUBECONTEXT="${KUBE_CONTEXT}"

# Node layout (architecture/05-network-and-scheduling.md §1): Traefik on the
# control-plane node, where the public IP lands; central plane and cluster
# components on the system pool; tenant workloads on the shared pool.
INGRESS_NODE="${INGRESS_NODE:-fdp-k8s-cp1}"
# SSH host of the control-plane node, for the kube-apiserver flags that only
# its static Pod manifest can carry (70-apiserver.sh). Needs passwordless sudo.
CONTROL_PLANE_SSH="${CONTROL_PLANE_SSH:-fdp-k8s-cp1}"
SYSTEM_NODES="${SYSTEM_NODES:-fdp-k8s-wk1}"
SHARED_NODES="${SHARED_NODES:-fdp-k8s-wk2}" # wk3 left the lab on 2026-12-03

# NFS export behind StorageClass standard (05 §9): one VM outside the cluster.
NFS_SERVER="${NFS_SERVER:-172.21.92.161}"
NFS_SHARE="${NFS_SHARE:-/srv/tenantry}"

# Public entry point: the infrastructure NATs this IP to INGRESS_NODE.
PUBLIC_IP="${PUBLIC_IP:-203.29.16.150}"
APPS_DOMAIN="${APPS_DOMAIN:-mvp.tenantry.site}" # tenant Routes: <name>-<workspace>.APPS_DOMAIN
DNS_ZONE="${DNS_ZONE:-tenantry.site}"           # platform hosts live directly under it
# Platform hosts (architecture/01-system-context.md §3). kube-a and console-a
# carry the cluster's letter; a second cluster adds kube-b, console-b.
PORTAL_HOST="portal.${DNS_ZONE}"
AUTH_HOST="auth.${DNS_ZONE}"
KUBE_HOST="kube-a.${DNS_ZONE}"
CONSOLE_HOST="console-a.${DNS_ZONE}"

# Let's Encrypt account (ClusterIssuers letsencrypt-staging and letsencrypt).
# Certificates use CLUSTER_ISSUER. On a new cluster, start with
# CLUSTER_ISSUER=letsencrypt-staging until everything works: production limits
# how many certificates a domain gets per week.
CLUSTER_ISSUER="${CLUSTER_ISSUER:-letsencrypt}"
# API token allowed to edit DNS records of DNS_ZONE only (DNS-01 challenge).
CLOUDFLARE_TOKEN_FILE="${CLOUDFLARE_TOKEN_FILE:-${HOME}/.config/tenantry/cloudflare-token}"

# Chart versions, pinned: re-running cluster-up must install the same thing.
CSI_DRIVER_NFS_VERSION=4.13.6
CERT_MANAGER_VERSION=v1.21.3
TRAEFIK_VERSION=42.3.1 # Traefik v3.7.17
KEYCLOAKX_VERSION=7.4.0 # image pinned in values/keycloak.yaml
CAPSULE_VERSION=0.15.2
CAPSULE_PROXY_VERSION=0.15.3
HEADLAMP_VERSION=0.46.0

CLUSTER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if ! command kubectl config get-contexts "${KUBE_CONTEXT}" >/dev/null 2>&1; then
  echo "kubeconfig has no context ${KUBE_CONTEXT} (set KUBE_CONTEXT to override)" >&2
  exit 1
fi

# ensure_namespace NAME LEVEL: create the namespace if needed and enforce a
# Pod Security level on it (restricted unless a component cannot run that way).
# Run before installing into it, so the install itself is checked.
ensure_namespace() {
  kubectl create namespace "$1" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl label namespace "$1" "pod-security.kubernetes.io/enforce=$2" --overwrite >/dev/null
}

# ensure_generated_secret NAMESPACE NAME KEY...: make the Secret hold a random
# value (128 bits, 32 hex characters) for each key: created with every key if
# it does not exist, otherwise only the missing keys are added. An existing
# value is never changed, so a re-run keeps every password. Values go through
# printf (a shell builtin) into stdin: never on a command line, never printed.
# Sets GENERATED_SECRET_CHANGED=1 when it created or added anything, for a
# caller whose Pods read the Secret as environment variables (only at start).
GENERATED_SECRET_CHANGED=0
ensure_generated_secret() {
  local ns="$1" name="$2" key
  shift 2
  if ! kubectl -n "${ns}" get secret "${name}" >/dev/null 2>&1; then
    for key in "$@"; do
      printf '%s=%s\n' "${key}" "$(openssl rand -hex 16)"
    done | kubectl -n "${ns}" create secret generic "${name}" --from-env-file=/dev/stdin >/dev/null
    echo "secret/${name} generated in ${ns}"
    GENERATED_SECRET_CHANGED=1
    return 0
  fi
  for key in "$@"; do
    [[ -n "$(kubectl -n "${ns}" get secret "${name}" -o "jsonpath={.data.${key}}")" ]] && continue
    printf '{"stringData":{"%s":"%s"}}' "${key}" "$(openssl rand -hex 16)" |
      kubectl -n "${ns}" patch secret "${name}" --type=merge --patch-file=/dev/stdin >/dev/null
    echo "secret/${name}: ${key} generated in ${ns}"
    GENERATED_SECRET_CHANGED=1
  done
}

# copy_secret_key FROM_NS FROM_NAME FROM_KEY TO_NS TO_NAME TO_KEY: make TO hold
# the same value, through a pipe.
copy_secret_key() {
  kubectl -n "$1" get secret "$2" -o jsonpath="{.data.${3}}" | base64 -d |
    kubectl -n "$4" create secret generic "$5" --from-file="$6=/dev/stdin" --dry-run=client -o yaml |
    kubectl apply -f - >/dev/null
}

# letsencrypt_roots: the root certificates CLUSTER_ISSUER's certificates chain
# up to, in PEM, for clients that cannot use the system trust store (staging
# roots are in no trust store at all).
letsencrypt_roots() {
  local roots root
  if [[ "${CLUSTER_ISSUER}" == letsencrypt-staging ]]; then
    roots="certs/staging/letsencrypt-stg-root-x1 certs/staging/letsencrypt-stg-root-x2"
  else
    roots="certs/isrgrootx1 certs/isrg-root-x2"
  fi
  for root in ${roots}; do
    curl -fsS "https://letsencrypt.org/${root}.pem"
  done
}
