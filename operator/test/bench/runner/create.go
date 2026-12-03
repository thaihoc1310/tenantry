package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// nsRetryPolicy goes into meta.json of capsule-mode runs.
const nsRetryPolicy = "only a Namespace create refused with \"" + notOwnedYet + "\" (Capsule's webhook has not seen the new Tenant yet) is retried, " +
	"with controller-runtime's default backoff (5 ms, doubling, capped at 1 s here): the operator does not wait for the Tenant either, " +
	"its refused pass is requeued with that backoff; retries are counted in items.csv ns_retries; every other error is recorded and not retried"

// notOwnedYet is Capsule's refusal of a Namespace for a Tenant its webhook
// has not seen yet.
const notOwnedYet = "can not assign the desired namespace to a non-owned Tenant"

func toUnstructured(ws *v1.PlatformWorkspace) *unstructured.Unstructured {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ws)
	if err != nil {
		log.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion("tenantry.io/v1alpha1")
	u.SetKind("PlatformWorkspace")
	unstructured.RemoveNestedField(u.Object, "status")
	return u
}

// create writes one tenant; the first error stops it.
func (r *runner) create(ctx context.Context, it *item) error {
	ws := r.workspace(it.idx, it.name)
	switch r.mode {
	case "tenantry", "dedicated":
		_, err := r.dyn.Resource(wsGVR).Create(ctx, toUnstructured(ws), metav1.CreateOptions{})
		return err
	case "capsule":
		if _, err := r.dyn.Resource(tenGVR).Create(ctx, render.Tenant(ws, r.render, false), metav1.CreateOptions{}); err != nil {
			return err
		}
		if !r.noReplication {
			if _, err := r.dyn.Resource(gtrGVR).Create(ctx, render.Replication(ws), metav1.CreateOptions{}); err != nil {
				return err
			}
		}
		// As the operator: an owner of the Tenant, so Capsule lets it, once
		// its webhook has seen the Tenant. The operator does not wait for the
		// Tenant either: refused, its pass fails and is requeued with
		// controller-runtime's backoff (5 ms, doubling). The runner retries
		// that refusal alone the same way and counts the retries.
		for _, s := range ws.Spec.Namespaces {
			for backoff := 5 * time.Millisecond; ; backoff = min(2*backoff, time.Second) {
				_, err := r.dynAsOp.Resource(nsGVR).Create(ctx, render.Namespace(ws, s), metav1.CreateOptions{})
				if err == nil || !strings.Contains(err.Error(), notOwnedYet) || ctx.Err() != nil {
					if err != nil {
						return err
					}
					break
				}
				r.mu.Lock()
				it.nsRetries++
				r.mu.Unlock()
				sleepCtx(ctx, backoff)
			}
		}
		return nil
	case "plain":
		rep := render.Replication(ws)
		blocks, _, _ := unstructured.NestedSlice(rep.Object, "spec", "resources")
		for _, s := range ws.Spec.Namespaces {
			ns := render.NamespaceName(ws, s)
			if _, err := r.cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
				return err
			}
			rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "quota"}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{}}}
			for k, q := range ws.Spec.Resources {
				rq.Spec.Hard[corev1.ResourceName(k)] = q
			}
			if _, err := r.cs.CoreV1().ResourceQuotas(ns).Create(ctx, rq, metav1.CreateOptions{}); err != nil {
				return err
			}
			for _, b := range blocks {
				raw, _ := b.(map[string]any)["rawItems"].([]any)
				for _, o := range raw {
					u := (&unstructured.Unstructured{Object: o.(map[string]any)}).DeepCopy()
					gvr := lrGVR
					if u.GetKind() == "NetworkPolicy" {
						gvr = npGVR
					}
					if _, err := r.dyn.Resource(gvr).Namespace(ns).Create(ctx, u, metav1.CreateOptions{}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return fmt.Errorf("unknown mode %q", r.mode)
}

// ensureGrant gives -node to -org through a PlatformNodeGrant, creating it
// if missing, and waits until it is Ready: granting is not part of the
// Workspaces' time.
func (r *runner) ensureGrant(ctx context.Context) error {
	if _, err := r.cs.CoreV1().Nodes().Get(ctx, r.node, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("node %s: %w", r.node, err)
	}
	g, err := r.dyn.Resource(grantGVR).Get(ctx, r.grant, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		g = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "tenantry.io/v1alpha1", "kind": "PlatformNodeGrant",
			"metadata": map[string]any{"name": r.grant},
			"spec":     map[string]any{"nodeName": r.node, "organizationId": r.org},
		}}
		g, err = r.dyn.Resource(grantGVR).Create(ctx, g, metav1.CreateOptions{})
		log.Printf("created PlatformNodeGrant %s: %s to %s", r.grant, r.node, r.org)
	}
	if err != nil {
		return fmt.Errorf("PlatformNodeGrant %s: %w", r.grant, err)
	}
	if spec, _, _ := unstructured.NestedStringMap(g.Object, "spec"); spec["nodeName"] != r.node || spec["organizationId"] != r.org {
		return fmt.Errorf("PlatformNodeGrant %s gives %s to %s, want %s to %s", r.grant, spec["nodeName"], spec["organizationId"], r.node, r.org)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for !conditionTrue(g, "Ready", false) {
		if time.Now().After(deadline) {
			conds, _, _ := unstructured.NestedSlice(g.Object, "status", "conditions")
			return fmt.Errorf("PlatformNodeGrant %s not Ready after 2m: %v", r.grant, conds)
		}
		sleepCtx(ctx, time.Second)
		if g, err = r.dyn.Resource(grantGVR).Get(ctx, r.grant, metav1.GetOptions{}); err != nil {
			return err
		}
	}
	return nil
}

// deleteAll deletes the tenants on an open schedule at -delete-rate, in creation
// order, and waits until all are gone; false when the wait timed out.
func (r *runner) deleteAll(ctx context.Context) bool {
	log.Printf("deleting %d at %.3g/s", len(r.ordered), r.deleteRate)
	t0 := time.Now().Add(2 * time.Second)
	var wg sync.WaitGroup
	for j, it := range r.ordered {
		at := t0.Add(time.Duration(float64(j) / r.deleteRate * float64(time.Second)))
		r.mu.Lock()
		it.delIntended = at
		r.mu.Unlock()
		sleepCtx(ctx, time.Until(at))
		if ctx.Err() != nil {
			return false
		}
		wg.Add(1)
		go func(it *item) {
			defer wg.Done()
			r.mu.Lock()
			it.delSent = time.Now()
			r.mu.Unlock()
			r.remove(ctx, it)
		}(it)
	}
	wg.Wait()
	deadline := time.Now().Add(r.timeout)
	for r.goneN.Load() < int64(len(r.ordered)) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			log.Printf("gave up waiting for deletes: %d of %d gone", r.goneN.Load(), len(r.ordered))
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
	return true
}

// remove deletes what the tenant's mode created. What is already absent
// counts as gone now: no event will come for it.
func (r *runner) remove(ctx context.Context, it *item) {
	var errs []string
	del := func(res schema.GroupVersionResource, name string) (absent bool) {
		err := r.dyn.Resource(res).Delete(ctx, name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			return true
		}
		if err != nil {
			errs = append(errs, err.Error())
		}
		return false
	}
	switch r.mode {
	case "tenantry", "dedicated":
		if del(wsGVR, it.name) {
			r.mu.Lock()
			r.markGone(it, time.Now())
			r.mu.Unlock()
		}
	case "capsule", "plain":
		if r.mode == "capsule" && !r.noReplication {
			del(gtrGVR, it.name)
		}
		var absentNS []string
		for _, ns := range it.nss {
			if del(nsGVR, ns) {
				absentNS = append(absentNS, ns)
			}
		}
		tenantAbsent := r.mode == "capsule" && del(tenGVR, it.name)
		r.mu.Lock()
		for _, ns := range absentNS {
			it.nsGone[ns] = true
		}
		if tenantAbsent || r.mode == "plain" {
			it.tenantGone = true
		}
		if it.tenantGone && len(it.nsGone) == len(it.nss) {
			r.markGone(it, time.Now())
		}
		r.mu.Unlock()
	}
	if len(errs) > 0 {
		r.mu.Lock()
		it.delErr = strings.Join(errs, "; ")
		r.mu.Unlock()
	}
}

// leftovers counts what is left of the run's tenants after the deletes
// (PLAN A4: expected 0 each); -1 when a kind could not be listed.
func (r *runner) leftovers(ctx context.Context) map[string]int {
	out := map[string]int{}
	for name, res := range map[string]schema.GroupVersionResource{
		"platformworkspaces": wsGVR, "tenants": tenGVR, "globaltenantresources": gtrGVR,
		"globalresourcequotas": grqGVR, "ippools": poolGVR, "namespaces": nsGVR,
	} {
		list, err := r.dyn.Resource(res).List(ctx, metav1.ListOptions{})
		if err != nil {
			out[name] = -1
			continue
		}
		out[name] = 0
		for _, u := range list.Items {
			if strings.HasPrefix(u.GetName(), r.prefix+"-") {
				out[name]++
			}
		}
	}
	return out
}
