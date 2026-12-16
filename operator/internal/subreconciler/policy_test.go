package subreconciler

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

func testWorkspace(name string) *v1.PlatformWorkspace {
	return &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PlatformWorkspaceSpec{
			OrganizationID: "org-01jabc",
			WorkspaceID:    "ws-" + name,
			ClusterID:      "cluster-a",
			Namespaces:     []string{"frontend", "backend"},
			StorageClasses: []string{"fast", "standard"},
			Compute:        v1.Compute{Mode: v1.ComputeShared, SharedPoolID: "pool-a"},
			Network:        &v1.Network{AllocationRef: "alloc-1", CIDR: "10.240.10.0/24"},
			AccessBindings: []v1.AccessBinding{
				{GroupSubject: "oidc:org_01jabc:group_owner", Role: v1.RoleTenantOwner},
				{GroupSubject: "oidc:org_01jabc:group_dev", Role: v1.RoleDeveloper},
			},
		},
	}
}

func TestNamespacesReconcileAndMetadataSync(t *testing.T) {
	ctx := context.Background()
	ws := testWorkspace("acme-ns")
	t.Cleanup(func() { ForgetApplied(ws.Spec.WorkspaceID) })

	// Pre-create a kubectl-created Namespace with stale metadata and a foreign Namespace.
	kubectlNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "acme-ns-scratch",
			Labels: map[string]string{v1.LabelWorkspace: ws.Name, "user/keep": "yes"},
		},
	}
	foreignNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-ns-foreign"},
	}
	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithObjects(kubectlNS, foreignNS).Build()

	res := Namespaces(ctx, c, ws)
	if res.Condition.Type != v1.ConditionNamespacesReady || res.Condition.Status != metav1.ConditionTrue || res.Condition.Reason != ReasonReconciled {
		t.Fatalf("Namespaces() = %+v, want NamespacesReady=True/Reconciled", res)
	}

	// Both portal namespaces created and kubectl namespace synced.
	for _, name := range []string{"acme-ns-frontend", "acme-ns-backend", "acme-ns-scratch"} {
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if ns.Labels[v1.LabelWorkspace] != ws.Name || ns.Labels[v1.LabelWorkspaceID] != ws.Spec.WorkspaceID {
			t.Errorf("%s labels = %v", name, ns.Labels)
		}
		if _, cordoned := ns.Labels[v1.LabelCordoned]; cordoned {
			t.Errorf("%s unexpectedly cordoned", name)
		}
		if got := ns.Annotations[v1.AnnotationAllowedStorageClasses]; got != "fast,standard" {
			t.Errorf("%s allowed-storage-classes = %q, want fast,standard", name, got)
		}
		if got := ns.Annotations[render.AnnotationIPv4Pools]; got != `["acme-ns"]` {
			t.Errorf("%s ipv4pools = %q", name, got)
		}
	}

	// Cordon workspace + request a new namespace: existing namespaces get cordoned label,
	// pending create returns ConditionNamespacesReady=False/Cordoned.
	ws.Spec.Cordoned = true
	ws.Spec.Namespaces = []string{"frontend", "backend", "extra"}
	res = Namespaces(ctx, c, ws)
	if res.Condition.Status != metav1.ConditionFalse || res.Condition.Reason != ReasonCordoned || !strings.Contains(res.Condition.Message, "acme-ns-extra") {
		t.Fatalf("cordoned with pending create: %+v", res)
	}
	for _, name := range []string{"acme-ns-frontend", "acme-ns-backend", "acme-ns-scratch"} {
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
			t.Fatal(err)
		}
		if ns.Labels[v1.LabelCordoned] != "true" {
			t.Errorf("%s missing cordoned label: %v", name, ns.Labels)
		}
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme-ns-extra"}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("extra namespace created while cordoned: %v", err)
	}

	// Uncordon + remove storage classes + delete scratch & foreign (delete wins over namespaces).
	ws.Spec.Cordoned = false
	ws.Spec.StorageClasses = nil
	ws.Spec.Namespaces = []string{"frontend", "backend"}
	ws.Spec.NamespacesToDelete = []string{"acme-ns-scratch", "acme-ns-foreign"}
	res = Namespaces(ctx, c, ws)
	if res.Condition.Status != metav1.ConditionFalse || res.Condition.Reason != ReasonProgressing || !strings.Contains(res.Condition.Message, "acme-ns-scratch") {
		t.Fatalf("after delete request: %+v", res)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme-ns-scratch"}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("acme-ns-scratch not deleted: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme-ns-foreign"}, &corev1.Namespace{}); err != nil {
		t.Errorf("foreign namespace deleted: %v", err)
	}
	// Cordoned label and allowed-storage-classes annotation removed on remaining live namespaces.
	ns := &corev1.Namespace{}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme-ns-frontend"}, ns); err != nil {
		t.Fatal(err)
	}
	if _, ok := ns.Labels[v1.LabelCordoned]; ok {
		t.Errorf("cordoned label not removed after uncordon: %v", ns.Labels)
	}
	if _, ok := ns.Annotations[v1.AnnotationAllowedStorageClasses]; ok {
		t.Errorf("allowed-storage-classes not removed when empty: %v", ns.Annotations)
	}
}

func TestPolicyDirectApplyAndStaleCleanup(t *testing.T) {
	ctx := context.Background()
	ws := testWorkspace("acme-pol")
	t.Cleanup(func() { ForgetApplied(ws.Spec.WorkspaceID) })

	now := metav1.NewTime(time.Now())
	namespaces := []corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-pol-frontend", Labels: map[string]string{v1.LabelWorkspace: ws.Name}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-pol-backend", Labels: map[string]string{v1.LabelWorkspace: ws.Name}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-pol-dying", Labels: map[string]string{v1.LabelWorkspace: ws.Name}, DeletionTimestamp: &now, Finalizers: []string{"kubernetes"}}},
	}
	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithTypeConverters(managedfields.NewDeducedTypeConverter()).WithObjects(&namespaces[0], &namespaces[1], &namespaces[2]).Build()

	res := Policy(ctx, c, ws, namespaces)
	if res.Condition.Type != v1.ConditionPolicyReady || res.Condition.Status != metav1.ConditionTrue || res.Condition.Reason != ReasonReconciled {
		t.Fatalf("Policy() = %+v", res)
	}

	for _, ns := range []string{"acme-pol-frontend", "acme-pol-backend"} {
		lr := &corev1.LimitRange{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: render.LimitRangeName}, lr); err != nil {
			t.Fatalf("LimitRange in %s: %v", ns, err)
		}
		var nps networkingv1.NetworkPolicyList
		if err := c.List(ctx, &nps, client.InNamespace(ns)); err != nil {
			t.Fatal(err)
		}
		if len(nps.Items) != 5 {
			t.Errorf("NetworkPolicies in %s = %d, want 5", ns, len(nps.Items))
		}
	}
	// Terminating namespace must be skipped.
	if err := c.Get(ctx, client.ObjectKey{Namespace: "acme-pol-dying", Name: render.LimitRangeName}, &corev1.LimitRange{}); !apierrors.IsNotFound(err) {
		t.Errorf("LimitRange applied into terminating namespace: %v", err)
	}

	// Also add an unmanaged user NetworkPolicy in frontend; turning Network=nil
	// should delete only managed NetworkPolicies and keep the user one.
	userNP := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "user-policy", Namespace: "acme-pol-frontend"}}
	if err := c.Create(ctx, userNP); err != nil {
		t.Fatal(err)
	}
	ws.Spec.Network = nil
	res = Policy(ctx, c, ws, namespaces)
	if res.Condition.Status != metav1.ConditionTrue {
		t.Fatalf("Policy(network=nil) = %+v", res)
	}
	var nps networkingv1.NetworkPolicyList
	if err := c.List(ctx, &nps, client.InNamespace("acme-pol-frontend")); err != nil {
		t.Fatal(err)
	}
	if len(nps.Items) != 1 || nps.Items[0].Name != "user-policy" {
		t.Errorf("after network=nil, frontend NetworkPolicies = %+v, want only user-policy", nps.Items)
	}
}

func TestRBACDirectApplyAndCleanup(t *testing.T) {
	ctx := context.Background()
	ws := testWorkspace("acme-rbac")
	t.Cleanup(func() { ForgetApplied(ws.Spec.WorkspaceID) })

	namespaces := []corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-rbac-frontend", Labels: map[string]string{v1.LabelWorkspace: ws.Name}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-rbac-backend", Labels: map[string]string{v1.LabelWorkspace: ws.Name}}},
	}
	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithObjects(&namespaces[0], &namespaces[1]).Build()

	res := RBAC(ctx, c, ws, namespaces)
	if res.Condition.Type != v1.ConditionIdentityBindingsReady || res.Condition.Status != metav1.ConditionTrue || res.Condition.Reason != ReasonReconciled {
		t.Fatalf("RBAC() = %+v", res)
	}
	for _, ns := range []string{"acme-rbac-frontend", "acme-rbac-backend"} {
		for _, name := range []string{render.RoleBindingOwner, render.RoleBindingDeveloper} {
			rb := &rbacv1.RoleBinding{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, rb); err != nil {
				t.Fatalf("RoleBinding %s/%s: %v", ns, name, err)
			}
			if len(rb.Subjects) != 1 {
				t.Errorf("%s/%s subjects = %v", ns, name, rb.Subjects)
			}
		}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: render.RoleBindingViewer}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("viewer RoleBinding unexpectedly created in %s: %v", ns, err)
		}
	}

	// Remove developer binding -> tenantry-developer deleted, tenantry-owner kept.
	ws.Spec.AccessBindings = ws.Spec.AccessBindings[:1]
	res = RBAC(ctx, c, ws, namespaces)
	if res.Condition.Status != metav1.ConditionTrue {
		t.Fatalf("RBAC(after removing dev) = %+v", res)
	}
	for _, ns := range []string{"acme-rbac-frontend", "acme-rbac-backend"} {
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: render.RoleBindingDeveloper}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("developer RoleBinding not deleted in %s: %v", ns, err)
		}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: render.RoleBindingOwner}, &rbacv1.RoleBinding{}); err != nil {
			t.Errorf("owner RoleBinding missing in %s: %v", ns, err)
		}
	}
}
