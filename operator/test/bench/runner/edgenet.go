package main

import (
	"context"
	"fmt"
	"hash/adler32"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// edgenet mode: EdgeNet v1.0.0-alpha.5 with two levels, as Tenantry uses
// Capsule: one EdgeNet Tenant per Workspace, with a TenantResourceQuota of
// the Workspace's resources. The Tenant's core Namespace is the Workspace's
// first Namespace and one workspace-mode SubNamespace in it the second, with
// half the quota; EdgeNet partitions the core quota and copies the core
// Namespace's RBAC, NetworkPolicies and LimitRange down. The organization is
// only the Tenant's owner (its contact e-mail), as it is only the owner group
// of a Capsule Tenant. The Workspace's time starts when the Tenant is sent.

const edgeAPI = "core.edgenet.io/v1alpha1"
const edgeCacheInterval = 5 * time.Millisecond

// Steps of an EdgeNet Workspace, stamped in item.cond and written to items.csv.
var edgeSteps = []string{"edge_tenant", "edge_quota", "edge_policies", "edge_child"}

var (
	edgeTenant = schema.GroupVersionResource{Group: "core.edgenet.io", Version: "v1alpha1", Resource: "tenants"}
	edgeQuota  = schema.GroupVersionResource{Group: "core.edgenet.io", Version: "v1alpha1", Resource: "tenantresourcequotas"}
	edgeSub    = schema.GroupVersionResource{Group: "core.edgenet.io", Version: "v1alpha1", Resource: "subnamespaces"}
	edgeRQ     = schema.GroupVersionResource{Version: "v1", Resource: "resourcequotas"}
	edgeRB     = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	edgeCRB    = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}
	edgeCR     = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
)

type edgeState struct {
	stores map[schema.GroupVersionResource]cache.Store
}

func (e *edgeState) get(gvr schema.GroupVersionResource, ns, name string) *unstructured.Unstructured {
	key := name
	if ns != "" {
		key = ns + "/" + name
	}
	obj, _, _ := e.stores[gvr].GetByKey(key)
	if obj == nil {
		return nil
	}
	return obj.(*unstructured.Unstructured)
}

// setupEdge starts the caches every EdgeNet wait reads.
func (r *runner) setupEdge(ctx context.Context) error {
	if r.k != 2 {
		return fmt.Errorf("EdgeNet benchmark requires -namespaces 2")
	}
	r.edge = &edgeState{stores: map[schema.GroupVersionResource]cache.Store{}}
	factory := dynamicinformer.NewDynamicSharedInformerFactory(r.dyn, 0)
	for _, gvr := range []schema.GroupVersionResource{edgeTenant, edgeQuota, edgeSub, edgeRQ, edgeRB, nsGVR, lrGVR, npGVR} {
		r.edge.stores[gvr] = factory.ForResource(gvr).Informer().GetStore()
	}
	factory.Start(ctx.Done())
	startup, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	for gvr, synced := range factory.WaitForCacheSync(startup.Done()) {
		if !synced {
			return fmt.Errorf("EdgeNet informer %s failed to sync", gvr)
		}
	}
	return nil
}

// edgeQuantity is numerator/denominator of the Workspace's resources.
func edgeQuantity(numerator, denominator int) map[string]any {
	return map[string]any{
		"requests.cpu":    resource.NewMilliQuantity(int64(100*numerator/denominator), resource.DecimalSI).String(),
		"requests.memory": resource.NewQuantity(int64(128*1024*1024*numerator/denominator), resource.BinarySI).String(),
		"pods":            fmt.Sprint(4 * numerator / denominator),
	}
}

func edgeObject(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": edgeAPI, "kind": kind, "spec": spec}}
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func edgeOwner(org string) string { return org + "@example.invalid" }

// edgeTenantObject is the Workspace's EdgeNet Tenant, owned by its organization.
func edgeTenantObject(name, org string) *unstructured.Unstructured {
	return edgeObject("Tenant", "", name, map[string]any{
		"fullname": name, "shortname": name, "url": "https://example.invalid", "enabled": true,
		"address": map[string]any{"street": "Benchmark", "zip": "00000", "city": "Benchmark", "country": "VN"},
		"contact": map[string]any{"firstname": "Benchmark", "lastname": org, "email": edgeOwner(org), "phone": "0000000000"},
	})
}

// edgeLeaf is the second Namespace's SubNamespace: half the quota, and the
// CRD's inheritance defaults (rbac, networkpolicy and limitrange copied, sync on).
func edgeLeaf(core string) *unstructured.Unstructured {
	return edgeObject("SubNamespace", core, core+"-n1", map[string]any{
		// The CRD fills the inheritance defaults only when this object exists.
		"workspace": map[string]any{"resourceallocation": edgeQuantity(1, 2), "inheritance": map[string]any{}},
	})
}

// edgeChildName is alpha.5's GenerateChildName for the default local scope.
func edgeChildName(ns, name string) string {
	return fmt.Sprintf("%s-%x", name, adler32.Checksum([]byte(ns+"-"+name)))
}

// edgeNamespaces are the Workspace's two Namespaces: the core one and its child.
func edgeNamespaces(name string) (core, child string) {
	return name, edgeChildName(name, name+"-n1")
}

// edgeCoreObjects are what the Workspace's Namespaces must carry besides
// EdgeNet's own: the benchmark LimitRange and, with -network, Tenantry's five
// NetworkPolicies, the same-Workspace one naming the two Namespaces (there is
// no Capsule tenant label here). They go to the core Namespace; EdgeNet
// copies them to the child.
func edgeCoreObjects(ws *v1.PlatformWorkspace, network bool) ([]*unstructured.Unstructured, error) {
	core, child := edgeNamespaces(ws.Name)
	rep := render.Replication(ws)
	blocks, _, _ := unstructured.NestedSlice(rep.Object, "spec", "resources")
	var out []*unstructured.Unstructured
	policies := 0
	for _, block := range blocks {
		for _, raw := range block.(map[string]any)["rawItems"].([]any) {
			obj := (&unstructured.Unstructured{Object: raw.(map[string]any)}).DeepCopy()
			switch obj.GetKind() {
			case "LimitRange":
			case "NetworkPolicy":
				if !network {
					continue
				}
				policies++
				if obj.GetName() == "tenant-allow-same-workspace" {
					selector := map[string]any{"matchExpressions": []any{map[string]any{
						"key": "kubernetes.io/metadata.name", "operator": "In", "values": []any{core, child},
					}}}
					for _, rule := range []struct{ direction, peerKey string }{{"ingress", "from"}, {"egress", "to"}} {
						rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", rule.direction)
						for _, rawRule := range rules {
							for _, rawPeer := range rawRule.(map[string]any)[rule.peerKey].([]any) {
								peer := rawPeer.(map[string]any)
								if label, _, _ := unstructured.NestedString(peer, "namespaceSelector", "matchLabels", render.LabelCapsuleTenant); label == ws.Name {
									peer["namespaceSelector"] = selector
								}
							}
						}
						if err := unstructured.SetNestedSlice(obj.Object, rules, "spec", rule.direction); err != nil {
							return nil, err
						}
					}
				}
			default:
				continue
			}
			obj.SetNamespace(core)
			out = append(out, obj)
		}
	}
	if network && policies != 5 {
		return nil, fmt.Errorf("expected five benchmark NetworkPolicies, got %d", policies)
	}
	if len(out) != policies+1 {
		return nil, fmt.Errorf("benchmark LimitRange missing from the rendered replication")
	}
	return out, nil
}

func (e *edgeState) waitFor(ctx context.Context, what string, ready func() (bool, string)) error {
	var last string
	err := wait.PollUntilContextCancel(ctx, edgeCacheInterval, true, func(ctx context.Context) (bool, error) {
		ok, state := ready()
		last = state
		return ok, ctx.Err()
	})
	if err != nil {
		return fmt.Errorf("%s: last seen %q: %w", what, last, err)
	}
	return nil
}

// state is an EdgeNet object's status.state; failed after the controller's backoff limit.
func (e *edgeState) state(gvr schema.GroupVersionResource, ns, name string) (state string, failed bool) {
	obj := e.get(gvr, ns, name)
	if obj == nil {
		return "absent", false
	}
	state, _, _ = unstructured.NestedString(obj.Object, "status", "state")
	retries, _, _ := unstructured.NestedInt64(obj.Object, "status", "failed")
	return state, state == "Failure" && retries >= 3
}

func (e *edgeState) quotaMatches(ns, name string, want map[string]any) bool {
	q := e.get(edgeRQ, ns, name)
	if q == nil {
		return false
	}
	hard, _, _ := unstructured.NestedStringMap(q.Object, "status", "hard")
	for k, qty := range want {
		actual, err := resource.ParseQuantity(hard[k])
		if err != nil || actual.Cmp(resource.MustParse(qty.(string))) != 0 {
			return false
		}
	}
	return true
}

func (e *edgeState) namespaceActive(ns string) bool {
	obj := e.get(nsGVR, "", ns)
	if obj == nil || obj.GetDeletionTimestamp() != nil {
		return false
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return phase == string(corev1.NamespaceActive)
}

// ownerBound: the organization's user holds edgenet:tenant-owner in ns.
func (e *edgeState) ownerBound(ns, org string) bool {
	rb := e.get(edgeRB, ns, "edgenet:tenant-owner")
	if rb == nil {
		return false
	}
	role, _, _ := unstructured.NestedString(rb.Object, "roleRef", "name")
	subjects, _, _ := unstructured.NestedSlice(rb.Object, "subjects")
	for _, raw := range subjects {
		subject := raw.(map[string]any)
		if role == "edgenet:tenant-owner" && subject["kind"] == "User" && subject["name"] == edgeOwner(org) {
			return true
		}
	}
	return false
}

// hasAll: every object of objs is in ns.
func (e *edgeState) hasAll(ns string, objs []*unstructured.Unstructured) bool {
	for _, o := range objs {
		gvr := lrGVR
		if o.GetKind() == "NetworkPolicy" {
			gvr = npGVR
		}
		if e.get(gvr, ns, o.GetName()) == nil {
			return false
		}
	}
	return true
}

// createEdge provisions one Workspace the way EdgeNet's own registration
// does (Tenant, then its TenantResourceQuota once the core Namespace exists),
// then the second Namespace; usable once both Namespaces carry the quota,
// the owner's binding, the LimitRange and the NetworkPolicies.
func (r *runner) createEdge(ctx context.Context, it *item) error {
	org := r.orgFor(it.idx)
	ws := r.workspace(it.idx, it.name)
	core, child := edgeNamespaces(it.name)
	full, half := edgeQuantity(1, 1), edgeQuantity(1, 2)
	stamp := func(step string) {
		r.mu.Lock()
		it.cond[step] = time.Now()
		r.mu.Unlock()
	}
	objs, err := edgeCoreObjects(ws, r.network)
	if err != nil {
		return err
	}

	tenant, err := r.dyn.Resource(edgeTenant).Create(ctx, edgeTenantObject(it.name, org), metav1.CreateOptions{})
	if err != nil {
		return err
	}
	r.mu.Lock()
	it.ack = time.Now()
	r.mu.Unlock()
	r.createdN.Add(1)

	// As multitenancy.ApplyTenantResourceQuota: the quota once the core Namespace exists.
	if err := r.edge.waitFor(ctx, "core Namespace "+core, func() (bool, string) {
		return r.edge.namespaceActive(core), "inactive"
	}); err != nil {
		return err
	}
	controller := true
	trq := edgeObject("TenantResourceQuota", "", it.name, map[string]any{
		"claim": map[string]any{"initial": map[string]any{"resourcelist": full}},
	})
	trq.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: edgeAPI, Kind: "Tenant", Name: it.name, UID: tenant.GetUID(), Controller: &controller}})
	if _, err := r.dyn.Resource(edgeQuota).Create(ctx, trq, metav1.CreateOptions{}); err != nil {
		return err
	}
	if err := r.edge.waitFor(ctx, "Tenant "+it.name, func() (bool, string) {
		state, failed := r.edge.state(edgeTenant, "", it.name)
		if failed {
			return false, state + " (retry limit)"
		}
		return state == "Established" && r.edge.get(npGVR, core, "baseline") != nil && r.edge.ownerBound(core, org), state
	}); err != nil {
		return err
	}
	stamp("edge_tenant")
	if err := r.edge.waitFor(ctx, "TenantResourceQuota "+it.name, func() (bool, string) {
		state, _ := r.edge.state(edgeQuota, "", it.name)
		return state == "Applied" && r.edge.quotaMatches(core, "core-quota", full), state
	}); err != nil {
		return err
	}
	stamp("edge_quota")

	// What Tenantry's operator puts in every Namespace of a Workspace.
	for _, o := range objs {
		gvr := lrGVR
		if o.GetKind() == "NetworkPolicy" {
			gvr = npGVR
		}
		if _, err := r.dyn.Resource(gvr).Namespace(core).Create(ctx, o, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	if r.managesPool() {
		if err := r.bindNetwork(ctx, it, core); err != nil {
			return err
		}
	}
	stamp("edge_policies")

	if _, err := r.dyn.Resource(edgeSub).Namespace(core).Create(ctx, edgeLeaf(core), metav1.CreateOptions{}); err != nil {
		return err
	}
	if err := r.edge.waitFor(ctx, "SubNamespace "+core+"/"+core+"-n1", func() (bool, string) {
		state, failed := r.edge.state(edgeSub, core, core+"-n1")
		if failed {
			return false, state + " (retry limit)"
		}
		return state == "Established" && r.edge.namespaceActive(child) && r.edge.ownerBound(child, org) &&
			r.edge.quotaMatches(child, "sub-quota", half) && r.edge.hasAll(child, objs), state
	}); err != nil {
		return err
	}
	if r.managesPool() {
		if err := r.bindNetwork(ctx, it, child); err != nil {
			return err
		}
	}
	stamp("edge_child")
	// The core Namespace keeps the other half.
	return r.edge.waitFor(ctx, "core quota of "+core+" partitioned", func() (bool, string) {
		return r.edge.quotaMatches(core, "core-quota", half), "not yet half"
	})
}

// deleteEdge deletes the Tenant; owner references take its quota, its
// cluster-scoped owner role and the core Namespace, and the child Namespace
// with it. Gone once both Namespaces, the quota and the Tenant are.
func (r *runner) deleteEdge(ctx context.Context, it *item) error {
	core, child := edgeNamespaces(it.name)
	err := r.dyn.Resource(edgeTenant).Delete(ctx, it.name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return r.edge.waitFor(ctx, "Workspace "+it.name+" gone", func() (bool, string) {
		for _, left := range []struct {
			gvr      schema.GroupVersionResource
			ns, name string
		}{{edgeTenant, "", it.name}, {edgeQuota, "", it.name}, {nsGVR, "", core}, {nsGVR, "", child}} {
			if r.edge.get(left.gvr, left.ns, left.name) != nil {
				return false, left.gvr.Resource + "/" + left.name
			}
		}
		return true, ""
	})
}

// edgeLeftovers counts what is left of the run's Workspaces after the deletes.
func (r *runner) edgeLeftovers(ctx context.Context) map[string]int {
	out := map[string]int{}
	ours := map[string]bool{}
	for _, it := range r.ordered {
		core, child := edgeNamespaces(it.name)
		ours[core], ours[child] = true, true
	}
	for name, res := range map[string]schema.GroupVersionResource{
		"tenants": edgeTenant, "tenantresourcequotas": edgeQuota, "subnamespaces": edgeSub,
		"namespaces": nsGVR, "clusterroles": edgeCR, "clusterrolebindings": edgeCRB,
	} {
		list, err := r.dyn.Resource(res).List(ctx, metav1.ListOptions{})
		if err != nil {
			out[name] = -1
			continue
		}
		out[name] = 0
		for _, u := range list.Items {
			n := u.GetName()
			// Cluster roles and bindings: edgenet:tenants:<tenant>-owner.
			if ours[n] || ours[u.GetNamespace()] || strings.HasPrefix(n, r.prefix+"-") ||
				strings.HasPrefix(n, "edgenet:tenants:"+r.prefix+"-") {
				out[name]++
			}
		}
	}
	return out
}
