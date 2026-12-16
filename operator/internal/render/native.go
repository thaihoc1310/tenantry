package render

import (
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

var (
	LimitRangeGVK    = schema.GroupVersionKind{Version: "v1", Kind: "LimitRange"}
	NetworkPolicyGVK = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}
	RoleBindingGVK   = schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"}
)

const (
	ClusterRoleOwner = "admin"

	RoleBindingOwner     = "tenantry-owner"
	RoleBindingDeveloper = "tenantry-developer"
	RoleBindingViewer    = "tenantry-viewer"
)

// ManagedRoleBindingNames are the RoleBindings the native operator owns in each
// Workspace Namespace.
var ManagedRoleBindingNames = []string{RoleBindingOwner, RoleBindingDeveloper, RoleBindingViewer}

// NativeNamespaceLabels are the labels placed directly on every Namespace of ws
// in Capsule-free native tenancy mode.
func NativeNamespaceLabels(ws *v1.PlatformWorkspace) map[string]string {
	l := NamespaceLabels(ws)
	l[v1.LabelWorkspace] = ws.Name
	if ws.Spec.Cordoned {
		l[v1.LabelCordoned] = "true"
	}
	return l
}

// NativeNamespaceAnnotations are the annotations placed directly on every
// Namespace of ws in Capsule-free native tenancy mode.
func NativeNamespaceAnnotations(ws *v1.PlatformWorkspace) map[string]string {
	a := NamespaceAnnotations(ws)
	if len(ws.Spec.StorageClasses) > 0 {
		sc := slices.Clone(ws.Spec.StorageClasses)
		sort.Strings(sc)
		a[v1.AnnotationAllowedStorageClasses] = strings.Join(sc, ",")
	}
	return a
}

// NativeNamespace renders one portal-declared Namespace of ws with all
// platform labels and scheduling/network/storage annotations applied directly
// on first write (no secondary webhook patch or Capsule Tenant needed).
func NativeNamespace(ws *v1.PlatformWorkspace, suffix string) *unstructured.Unstructured {
	ns := &unstructured.Unstructured{Object: map[string]any{}}
	ns.SetGroupVersionKind(NamespaceGVK)
	ns.SetName(NamespaceName(ws, suffix))
	ns.SetLabels(NativeNamespaceLabels(ws))
	ns.SetAnnotations(NativeNamespaceAnnotations(ws))
	return ns
}

// LimitRange renders the container defaults LimitRange for ns in ws.
// Shared Workspaces get defaultRequest 100m/128Mi and default limit 500m/512Mi;
// Dedicated Workspaces enforce Guaranteed QoS with default == defaultRequest
// and maxLimitRequestRatio 1 for CPU and memory.
func LimitRange(ws *v1.PlatformWorkspace, ns string) *unstructured.Unstructured {
	limit := map[string]any{
		"type":           "Container",
		"defaultRequest": map[string]any{"cpu": defaultRequest["cpu"], "memory": defaultRequest["memory"]},
		"default":        map[string]any{"cpu": defaultLimit["cpu"], "memory": defaultLimit["memory"]},
	}
	if ws.Spec.Compute.Mode == v1.ComputeDedicated {
		limit["default"] = map[string]any{"cpu": defaultRequest["cpu"], "memory": defaultRequest["memory"]}
		limit["maxLimitRequestRatio"] = map[string]any{"cpu": "1", "memory": "1"}
	}
	lr := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"limits": []any{limit}},
	}}
	lr.SetGroupVersionKind(LimitRangeGVK)
	lr.SetNamespace(ns)
	lr.SetName(LimitRangeName)
	lr.SetLabels(ManagedLabels(ws))
	return lr
}

// NativeNetworkPolicies renders the 5 baseline NetworkPolicies for ns when ws
// has a network. Every policy carries ManagedLabels(ws) so VAP protects it from
// tenant modification or deletion, and tenant-allow-same-workspace matches
// tenantry.io/workspace=<ws.Name>.
func NativeNetworkPolicies(ws *v1.PlatformWorkspace, ns string) []*unstructured.Unstructured {
	if ws.Spec.Network == nil {
		return nil
	}
	sameWorkspace := []any{map[string]any{"namespaceSelector": map[string]any{
		"matchLabels": map[string]any{v1.LabelWorkspace: ws.Name},
	}}}
	namespace := func(name string) map[string]any {
		return map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": name}}
	}
	policy := func(name string, spec map[string]any) *unstructured.Unstructured {
		spec["podSelector"] = map[string]any{}
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetGroupVersionKind(NetworkPolicyGVK)
		u.SetNamespace(ns)
		u.SetName(name)
		u.SetLabels(ManagedLabels(ws))
		return u
	}
	return []*unstructured.Unstructured{
		policy("tenant-default-deny", map[string]any{"policyTypes": []any{"Ingress", "Egress"}}),
		policy("tenant-allow-same-workspace", map[string]any{
			"policyTypes": []any{"Ingress", "Egress"},
			"ingress":     []any{map[string]any{"from": sameWorkspace}},
			"egress":      []any{map[string]any{"to": sameWorkspace}},
		}),
		policy("tenant-allow-dns", map[string]any{
			"policyTypes": []any{"Egress"},
			"egress": []any{map[string]any{
				"to": []any{map[string]any{
					"namespaceSelector": namespace("kube-system"),
					"podSelector":       map[string]any{"matchLabels": map[string]any{"k8s-app": "kube-dns"}},
				}},
				"ports": []any{
					map[string]any{"protocol": "UDP", "port": int64(53)},
					map[string]any{"protocol": "TCP", "port": int64(53)},
				},
			}},
		}),
		policy("tenant-allow-ingress-controller", map[string]any{
			"policyTypes": []any{"Ingress"},
			"ingress":     []any{map[string]any{"from": []any{map[string]any{"namespaceSelector": namespace("ingress-system")}}}},
		}),
		policy("tenant-allow-internet-egress", map[string]any{
			"policyTypes": []any{"Egress"},
			"egress": []any{map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{
				"cidr":   "0.0.0.0/0",
				"except": []any{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.169.254/32"},
			}}}}},
		}),
	}
}

// RoleBindings renders the native RoleBindings for ns in ws (up to 3: owner,
// developer, viewer). Roles with no group subjects are omitted so the caller
// knows to delete any stale RoleBinding of that name.
func RoleBindings(ws *v1.PlatformWorkspace, ns string) []*unstructured.Unstructured {
	byRole := map[v1.WorkspaceRole][]string{}
	for _, b := range ws.Spec.AccessBindings {
		if b.GroupSubject == "" {
			continue
		}
		byRole[b.Role] = append(byRole[b.Role], b.GroupSubject)
	}
	defs := []struct {
		role        v1.WorkspaceRole
		name        string
		clusterRole string
	}{
		{v1.RoleTenantOwner, RoleBindingOwner, ClusterRoleOwner},
		{v1.RoleDeveloper, RoleBindingDeveloper, ClusterRoleDeveloper},
		{v1.RoleViewer, RoleBindingViewer, ClusterRoleViewer},
	}
	var out []*unstructured.Unstructured
	for _, d := range defs {
		groups := byRole[d.role]
		if len(groups) == 0 {
			continue
		}
		sort.Strings(groups)
		groups = slices.Compact(groups)
		subjects := make([]any, 0, len(groups))
		for _, g := range groups {
			subjects = append(subjects, map[string]any{
				"kind":     "Group",
				"apiGroup": "rbac.authorization.k8s.io",
				"name":     g,
			})
		}
		rb := &unstructured.Unstructured{Object: map[string]any{
			"roleRef": map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     "ClusterRole",
				"name":     d.clusterRole,
			},
			"subjects": subjects,
		}}
		rb.SetGroupVersionKind(RoleBindingGVK)
		rb.SetNamespace(ns)
		rb.SetName(d.name)
		rb.SetLabels(ManagedLabels(ws))
		out = append(out, rb)
	}
	return out
}
