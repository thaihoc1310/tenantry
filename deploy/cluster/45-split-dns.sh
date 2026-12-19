#!/usr/bin/env bash
# Split-horizon DNS for the platform hosts. The public IP cannot be reached
# from inside its own network on saic (no hairpin NAT), so whatever calls
# auth, portal, kube-a, console-a or an app Route from inside the cluster is
# pointed at the ingress node's internal address instead:
# - Pods (the API checking tokens, Headlamp): a CoreDNS server block for
#   DNS_ZONE answers those names itself and forwards every other name;
# - kube-apiserver (host network, so the node's resolver): an /etc/hosts line
#   for AUTH_HOST on the control-plane node, to fetch the OIDC discovery
#   document and keys. kubelet copies /etc/hosts when a host-network Pod
#   starts, so this runs before 70-apiserver.sh restarts kube-apiserver.
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"

ingress_ip="$(kubectl get node "${INGRESS_NODE}" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')"
[[ -n "${ingress_ip}" ]] || { echo "node ${INGRESS_NODE} has no InternalIP" >&2; exit 1; }

re() { sed 's/[.]/[.]/g' <<<"$1"; }
block="# tenantry split-dns begin (deploy/cluster/45-split-dns.sh rewrites this block)
${DNS_ZONE}:53 {
    errors
    template IN A ${DNS_ZONE} {
        match ^($(re "${PORTAL_HOST}")|$(re "${AUTH_HOST}")|$(re "${KUBE_HOST}")|$(re "${CONSOLE_HOST}"))[.]\$
        match [.]$(re "${APPS_DOMAIN}")[.]\$
        answer \"{{ .Name }} 60 IN A ${ingress_ip}\"
        fallthrough
    }
    forward . /etc/resolv.conf
    cache 30
}
# tenantry split-dns end"

old="$(kubectl -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}')"
new="$(BLOCK="${block}" python3 -c '
import os, re, sys
kept = re.sub(r"\n*# tenantry split-dns begin.*?# tenantry split-dns end\n?", "\n", sys.stdin.read(), flags=re.S)
print(kept.rstrip("\n") + "\n\n" + os.environ["BLOCK"])' <<<"${old}")"
if [[ "${new}" != "${old}" ]]; then
  printf '%s' "${new}" | python3 -c 'import json, sys; print(json.dumps({"data": {"Corefile": sys.stdin.read()}}))' |
    kubectl -n kube-system patch configmap coredns --type=merge --patch-file=/dev/stdin >/dev/null
  kubectl -n kube-system rollout restart deployment/coredns
  kubectl -n kube-system rollout status deployment/coredns --timeout=2m
fi
echo "in-cluster: ${PORTAL_HOST} ${AUTH_HOST} ${KUBE_HOST} ${CONSOLE_HOST} *.${APPS_DOMAIN} -> ${ingress_ip}"

# One line per host name, replaced on every run (the address follows INGRESS_NODE).
ssh "${CONTROL_PLANE_SSH}" sudo -n sh -c "'sed -i \"/[[:space:]]$(re "${AUTH_HOST}")\$/d\" /etc/hosts && echo \"${ingress_ip} ${AUTH_HOST}\" >>/etc/hosts'"
echo "${CONTROL_PLANE_SSH}: ${AUTH_HOST} -> ${ingress_ip} in /etc/hosts"
