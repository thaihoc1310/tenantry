#!/usr/bin/env bash
# Install or upgrade native tenancy and expose tenantry-proxy at KUBE_HOST.
# Run make cluster-up first. Unchanged build inputs keep the same image tag.
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
ROOT="${CLUSTER_DIR}/../.."
NAMESPACE=tenantry-operator

# ---- images ---------------------------------------------------------------
# As in deploy.sh: no registry yet, so the image goes into the containerd of
# the system nodes over ssh. Hash each binary's own Go and embedded files.
image_tag() (
  local dockerfile="$1" package="$2" digest
  cd "${ROOT}/operator" || exit 1
  digest="$({
    cat "${ROOT}/${dockerfile}" .dockerignore || exit 1
    GOOS=linux CGO_ENABLED=0 GOWORK=off go list -deps -f '{{if and .Module .Module.Main}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}
{{end}}{{range .EmbedFiles}}{{$d}}/{{.}}
{{end}}{{end}}' "${package}" | sed "s|^${PWD}/||" | sort | xargs sha256sum go.mod go.sum
  } | sha256sum | cut -c1-12)" || exit 1
  printf 'src-%s\n' "${digest}"
)

load_image() {
  local repository="$1" tag="$2" dockerfile="$3" node
  local -a missing=()
  for node in ${SYSTEM_NODES}; do
    ssh -o BatchMode=yes "${node}" sudo -n ctr -n k8s.io images ls -q "name==docker.io/${repository}:${tag}" | grep -q . ||
      missing+=("${node}")
  done
  if (( ${#missing[@]} > 0 )); then
    docker build -q -f "${ROOT}/${dockerfile}" -t "${repository}:${tag}" -t "${repository}:dev" "${ROOT}/operator" >/dev/null
    for node in "${missing[@]}"; do
      echo "loading ${repository}:${tag} into ${node}"
      docker save "${repository}:${tag}" | ssh -o BatchMode=yes "${node}" sudo -n ctr -n k8s.io images import - >/dev/null
    done
  fi
  echo "image: ${repository}:${tag}"
}

operator_tag="$(image_tag deploy/Dockerfile.operator ./cmd/manager)"
proxy_tag="$(image_tag operator/Dockerfile.proxy ./cmd/proxy)"
load_image tenantry/operator "${operator_tag}" deploy/Dockerfile.operator
load_image tenantry/proxy "${proxy_tag}" operator/Dockerfile.proxy

# ---- chart ----------------------------------------------------------------
ensure_namespace "${NAMESPACE}" restricted
helm upgrade --install tenantry-operator "${CLUSTER_DIR}/../charts/tenantry-operator" \
  --namespace "${NAMESPACE}" \
  --values "${CLUSTER_DIR}/values/tenantry-operator.yaml" \
  --set-string image.tag="${operator_tag}" \
  --set-string proxy.image.tag="${proxy_tag}" \
  --wait --timeout 5m

sed -e "s/__KUBE_HOST__/${KUBE_HOST}/g" -e "s/__CLUSTER_ISSUER__/${CLUSTER_ISSUER}/g" \
  "${CLUSTER_DIR}/manifests/kube-a-ingress.yaml" | kubectl apply -f -
kubectl -n "${NAMESPACE}" wait certificate/kube-a-tls --for=create --timeout=1m
kubectl -n "${NAMESPACE}" wait certificate/kube-a-tls --for=condition=Ready --timeout=10m
