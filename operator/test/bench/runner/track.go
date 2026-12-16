package main

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

var (
	wsGVR    = schema.GroupVersionResource{Group: "tenantry.io", Version: "v1alpha1", Resource: "platformworkspaces"}
	grantGVR = schema.GroupVersionResource{Group: "tenantry.io", Version: "v1alpha1", Resource: "platformnodegrants"}
	tenGVR   = schema.GroupVersionResource{Group: "capsule.clastix.io", Version: "v1beta2", Resource: "tenants"}
	gtrGVR   = schema.GroupVersionResource{Group: "capsule.clastix.io", Version: "v1beta2", Resource: "globaltenantresources"}
	grqGVR   = schema.GroupVersionResource{Group: "capsule.clastix.io", Version: "v1beta2", Resource: "globalresourcequotas"}
	poolGVR  = schema.GroupVersionResource{Group: "projectcalico.org", Version: "v3", Resource: "ippools"}
	nsGVR    = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	lrGVR    = schema.GroupVersionResource{Version: "v1", Resource: "limitranges"}
	npGVR    = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}
)

// wsConditions of a PlatformWorkspace, in the order the operator works through them.
var wsConditions = []string{"ComputeReady", "NetworkReady", "CapsuleTenantReady", "NamespacesReady", "PolicyReady", "IdentityBindingsReady", "ProxyAccessReady"}

// raceMessages are the item errors of Capsule's replication race
// (capsule#2318), as the operator's policy sub-reconciler knows them.
var raceMessages = []string{"already exists", "the object has been modified", "because it is being terminated",
	"applying managed metadata failed: the server rejected our request due to an error in our request"}

type item struct {
	poolUID                    string
	idx                        int
	name                       string
	nss                        []string
	intended, sent, ack, ready time.Time
	err                        string
	done                       bool // usable or failed
	// tenantry and dedicated: when each condition last became True before
	// Ready, and the status/reason last seen
	cond    map[string]time.Time
	condKey map[string]string
	// capsule mode
	tenantReady, quotaReady, gtrReady time.Time
	nsRetries                         int             // Namespace creates refused for a Tenant Capsule had not seen yet
	copies                            map[string]bool // "<ns>/<Kind>/<name>"
	nsLive                            map[string]bool
	// GlobalTenantResource turning Ready=False from a race
	races  int
	inRace bool
	// deletion
	delIntended, delSent, gone time.Time
	delErr                     string
	tenantGone                 bool
	nsGone                     map[string]bool
}

func newItem(idx int, name string) *item {
	return &item{idx: idx, name: name, cond: map[string]time.Time{}, condKey: map[string]string{},
		copies: map[string]bool{}, nsLive: map[string]bool{}, nsGone: map[string]bool{}}
}

// markReady and markFailed run under r.mu; each tenant is counted once.
func (r *runner) markReady(it *item, now time.Time) {
	if it.ready.IsZero() {
		it.ready = now
	}
	if !it.done {
		it.done = true
		r.readyN.Add(1)
	}
}

func (r *runner) markFailed(it *item) {
	if !it.done {
		it.done = true
		r.failedN.Add(1)
	}
}

func (r *runner) markGone(it *item, now time.Time) {
	if it.gone.IsZero() && !it.delSent.IsZero() {
		it.gone = now
		r.goneN.Add(1)
	}
}

// stampConditions records when each condition became True with the state it
// ends in: a change of status or reason that ends True stamps it again, so
// ProxyAccessReady True/NoNamespace (before any Namespace exists) is
// overwritten by its later True/Reconciled. The caller stops at Ready.
func stampConditions(at map[string]time.Time, seen map[string]string, conds []any, now time.Time) {
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		typ, _ := c["type"].(string)
		status, _ := c["status"].(string)
		reason, _ := c["reason"].(string)
		key := status + "/" + reason
		if seen[typ] == key {
			continue
		}
		seen[typ] = key
		if status == "True" {
			at[typ] = now
		}
	}
}

// conditionTrue reads condition typ of u, and with current also checks it
// was written for u's generation (Capsule's observedGeneration).
func conditionTrue(u *unstructured.Unstructured, typ string, current bool) bool {
	if current {
		if seen, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); found && seen != u.GetGeneration() {
			return false
		}
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] == typ {
			return c["status"] == "True"
		}
	}
	return false
}

// inRace says a GlobalTenantResource is Ready=False and every failed item
// failed from the race.
func inRace(u *unstructured.Unstructured) bool {
	if conditionTrue(u, "Ready", false) {
		return false
	}
	items, _, _ := unstructured.NestedSlice(u.Object, "status", "processedItems")
	raced := false
	for _, raw := range items {
		st, _ := raw.(map[string]any)["status"].(map[string]any)
		if st == nil || st["status"] != "False" {
			continue
		}
		msg, _ := st["message"].(string)
		if !slices.ContainsFunc(raceMessages, func(m string) bool { return strings.Contains(msg, m) }) {
			return false
		}
		raced = true
	}
	return raced
}

// quotaApplied: the GlobalResourceQuota is Ready with every hard value of
// the tenant (PolicyReady's check).
func quotaApplied(u *unstructured.Unstructured) bool {
	if !conditionTrue(u, "Ready", true) {
		return false
	}
	hard, _, _ := unstructured.NestedStringMap(u.Object, "status", "total", "hard")
	for k, want := range resources {
		got, err := resource.ParseQuantity(hard[k])
		if err != nil || got.Cmp(want) != 0 {
			return false
		}
	}
	return true
}

// replicated lists Kind/name of every object a GlobalTenantResource copies.
func replicated(rep *unstructured.Unstructured) []string {
	var out []string
	blocks, _, _ := unstructured.NestedSlice(rep.Object, "spec", "resources")
	for _, b := range blocks {
		raw, _ := b.(map[string]any)["rawItems"].([]any)
		for _, o := range raw {
			u := unstructured.Unstructured{Object: o.(map[string]any)}
			out = append(out, u.GetKind()+"/"+u.GetName())
		}
	}
	return out
}

// capsuleCheck marks a capsule-mode tenant usable once the operator would
// call it so.
func (r *runner) capsuleCheck(it *item, now time.Time) {
	if it.tenantReady.IsZero() || it.quotaReady.IsZero() {
		return
	}
	for _, ns := range it.nss {
		if !it.nsLive[ns] {
			return
		}
		for _, w := range r.want {
			if !it.copies[ns+"/"+w] {
				return
			}
		}
	}
	r.markReady(it, now)
}

func (r *runner) watch(ctx context.Context) {
	f := dynamicinformer.NewDynamicSharedInformerFactory(r.dyn, 0)
	handle := func(gvr schema.GroupVersionResource, on, gone func(u *unstructured.Unstructured, now time.Time)) {
		inf := f.ForResource(gvr).Informer()
		_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(o any) { on(o.(*unstructured.Unstructured), time.Now()) },
			UpdateFunc: func(_, o any) { on(o.(*unstructured.Unstructured), time.Now()) },
			DeleteFunc: func(o any) {
				if d, ok := o.(cache.DeletedFinalStateUnknown); ok {
					o = d.Obj
				}
				if u, ok := o.(*unstructured.Unstructured); ok && gone != nil {
					gone(u, time.Now())
				}
			},
		})
	}
	locked := func(key func(u *unstructured.Unstructured) *item, fn func(it *item, u *unstructured.Unstructured, now time.Time)) func(u *unstructured.Unstructured, now time.Time) {
		return func(u *unstructured.Unstructured, now time.Time) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if it := key(u); it != nil {
				fn(it, u, now)
			}
		}
	}
	byName := func(u *unstructured.Unstructured) *item { return r.items[u.GetName()] }
	byNamespace := func(u *unstructured.Unstructured) *item { return r.byNS[u.GetNamespace()] }
	byNamespaceName := func(u *unstructured.Unstructured) *item { return r.byNS[u.GetName()] }
	races := locked(byName, func(it *item, u *unstructured.Unstructured, now time.Time) {
		race := inRace(u)
		if race && !it.inRace {
			it.races++
			r.races++
		}
		it.inRace = race
		if it.gtrReady.IsZero() && conditionTrue(u, "Ready", true) {
			it.gtrReady = now
			if r.isCapsule() {
				r.capsuleCheck(it, now)
			}
		}
	})
	nsGone := func(it *item, u *unstructured.Unstructured, now time.Time) {
		it.nsGone[u.GetName()] = true
		if len(it.nsGone) < len(it.nss) || (r.isCapsule() && !it.tenantGone) {
			return
		}
		r.markGone(it, now)
	}

	switch r.mode {
	case "tenantry", "dedicated":
		handle(wsGVR, locked(byName, func(it *item, u *unstructured.Unstructured, now time.Time) {
			if !it.ready.IsZero() {
				return
			}
			conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
			stampConditions(it.cond, it.condKey, conds, now)
			if phase, _, _ := unstructured.NestedString(u.Object, "status", "phase"); phase == "Ready" {
				r.markReady(it, now)
			}
		}), locked(byName, func(it *item, _ *unstructured.Unstructured, now time.Time) { r.markGone(it, now) }))
		if r.hasCapsuleCRDs() {
			handle(gtrGVR, races, nil)
		}
	case "capsule", "capsule-default":
		handle(tenGVR, locked(byName, func(it *item, u *unstructured.Unstructured, now time.Time) {
			if it.tenantReady.IsZero() && conditionTrue(u, "Ready", true) {
				it.tenantReady = now
				r.capsuleCheck(it, now)
			}
		}), locked(byName, func(it *item, _ *unstructured.Unstructured, now time.Time) {
			it.tenantGone = true
			if len(it.nsGone) == len(it.nss) {
				r.markGone(it, now)
			}
		}))
		handle(grqGVR, locked(func(u *unstructured.Unstructured) *item {
			return r.items[strings.TrimSuffix(u.GetName(), "-"+render.QuotaName)]
		}, func(it *item, u *unstructured.Unstructured, now time.Time) {
			if it.quotaReady.IsZero() && quotaApplied(u) {
				it.quotaReady = now
				r.capsuleCheck(it, now)
			}
		}), nil)
		handle(nsGVR, locked(byNamespaceName, func(it *item, u *unstructured.Unstructured, now time.Time) {
			if r.managesPool() && u.GetAnnotations()[render.AnnotationIPv4Pools] != `["`+it.name+`"]` {
				return
			}
			if !it.nsLive[u.GetName()] {
				it.nsLive[u.GetName()] = true
				r.capsuleCheck(it, now)
			}
		}), locked(byNamespaceName, nsGone))
		if !r.noReplication {
			handle(gtrGVR, races, nil)
			copied := locked(byNamespace, func(it *item, u *unstructured.Unstructured, now time.Time) {
				key := u.GetNamespace() + "/" + u.GetKind() + "/" + u.GetName()
				if !it.copies[key] {
					it.copies[key] = true
					r.capsuleCheck(it, now)
				}
			})
			handle(lrGVR, copied, nil)
			if r.network {
				handle(npGVR, copied, nil)
			}
		}
	case "plain":
		handle(nsGVR, func(*unstructured.Unstructured, time.Time) {}, locked(byNamespaceName, nsGone))
	}
	f.Start(ctx.Done())
	for gvr, ok := range f.WaitForCacheSync(ctx.Done()) {
		if !ok {
			log.Fatalf("watch %s: cache did not sync", gvr.Resource)
		}
	}
}
