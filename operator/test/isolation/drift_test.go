//go:build lab

package isolation

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// TestDrift checks that the operator puts back what someone else changes in
// the objects it owns (PRODUCT-PLAN §14.4), with the watch predicates and
// the apply memo of operator rev 19: a value changed in the Tenant, the
// GlobalTenantResource deleted, the IPPool's nodeSelector changed. Each is
// written as the cluster admin, then the test waits for the rendered value
// to come back and records how long it took. The Workspace stays Ready.
func TestDrift(t *testing.T) {
	adm := adminPortal(t)
	owner, slug, _, adminsID, _ := optestOrg(t, adm, sharedGrant("2", 2))
	quota := map[string]any{"requestsCpu": "500m", "requestsMemory": "512Mi", "limitsCpu": "1", "limitsMemory": "1Gi",
		"pods": 5, "requestsStorage": "1Gi", "namespaceQuota": 2}
	sharedWorkspace(t, owner, slug, "drift", adminsID, quota, []string{"app"})
	name := slug + "-drift"

	get := func(gvk schema.GroupVersionKind) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		return u, admin.Get(ctx, client.ObjectKey{Name: name}, u)
	}
	field := func(gvk schema.GroupVersionKind, path ...string) any {
		u, err := get(gvk)
		if err != nil {
			return err.Error()
		}
		v, _, _ := unstructured.NestedFieldNoCopy(u.Object, path...)
		return v
	}
	patch := func(gvk schema.GroupVersionKind, body string) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetName(name)
		if err := admin.Patch(ctx, u, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
			t.Fatalf("patch %s %s: %v", gvk.Kind, body, err)
		}
	}
	restored := func(what string, gvk schema.GroupVersionKind, want any, path ...string) {
		start := time.Now()
		waitFor(t, what+" put back", 2*time.Minute, func() (bool, error) {
			return field(gvk, path...) == want, nil
		})
		t.Logf("DRIFT %s put back after %s", what, time.Since(start).Round(100*time.Millisecond))
	}

	// The Tenant: two values the operator renders.
	if got := field(render.TenantGVK, "spec", "forceTenantPrefix"); got != true {
		t.Fatalf("Tenant forceTenantPrefix %v, want true", got)
	}
	patch(render.TenantGVK, `{"spec":{"forceTenantPrefix":false}}`)
	restored("Tenant spec.forceTenantPrefix", render.TenantGVK, true, "spec", "forceTenantPrefix")
	quotaWant := field(render.TenantGVK, "spec", "namespaceOptions", "quota")
	patch(render.TenantGVK, `{"spec":{"namespaceOptions":{"quota":7}}}`)
	restored("Tenant spec.namespaceOptions.quota", render.TenantGVK, quotaWant, "spec", "namespaceOptions", "quota")

	// The GlobalTenantResource, deleted: the memo must not skip the apply of
	// an object that is gone.
	rep, err := get(render.ReplicationGVK)
	if err != nil {
		t.Fatalf("GlobalTenantResource: %v", err)
	}
	oldUID := rep.GetUID()
	if err := admin.Delete(ctx, rep); err != nil {
		t.Fatalf("delete GlobalTenantResource: %v", err)
	}
	start := time.Now()
	waitFor(t, "GlobalTenantResource made again", 2*time.Minute, func() (bool, error) {
		u, err := get(render.ReplicationGVK)
		return err == nil && u.GetUID() != oldUID && u.GetDeletionTimestamp() == nil, err
	})
	t.Logf("DRIFT GlobalTenantResource made again after %s", time.Since(start).Round(100*time.Millisecond))

	// The IPPool, through the Calico API server (read from the cache since rev 19).
	selector := field(render.IPPoolGVK, "spec", "nodeSelector")
	if s, ok := selector.(string); !ok || s == "" {
		t.Fatalf("IPPool nodeSelector %v", selector)
	}
	patch(render.IPPoolGVK, `{"spec":{"nodeSelector":"!all()"}}`)
	restored("IPPool spec.nodeSelector", render.IPPoolGVK, selector, "spec", "nodeSelector")

	ws := &v1.PlatformWorkspace{}
	waitFor(t, "the Workspace Ready", 2*time.Minute, func() (bool, error) {
		err := admin.Get(ctx, client.ObjectKey{Name: name}, ws)
		return err == nil && ws.Status.Phase == v1.PhaseReady, err
	})
}
