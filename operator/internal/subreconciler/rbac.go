package subreconciler

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// RBAC directly server-side applies the native RoleBindings (tenantry-owner,
// tenantry-developer, tenantry-viewer) into every live non-terminating
// Namespace of ws, and deletes any managed RoleBinding whose role currently has
// zero subjects in ws.Spec.AccessBindings.
func RBAC(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, namespaces []corev1.Namespace) Result {
	const t = v1.ConditionIdentityBindingsReady
	err := forEachLiveNamespace(ctx, namespaces, func(ctx context.Context, ns string) error {
		bindings := render.RoleBindings(ws, ns)
		wanted := make(map[string]bool, len(bindings))
		for _, rb := range bindings {
			wanted[rb.GetName()] = true
			if err := Apply(ctx, c, rb); err != nil {
				return fmt.Errorf("RoleBinding %s in %s: %w", rb.GetName(), ns, err)
			}
		}
		for _, name := range render.ManagedRoleBindingNames {
			if wanted[name] {
				continue
			}
			existing := &rbacv1.RoleBinding{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, existing); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("reading RoleBinding %s in %s: %w", name, ns, err)
			}
			if existing.DeletionTimestamp != nil {
				continue
			}
			if err := c.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting RoleBinding %s in %s: %w", name, ns, err)
			}
			forgetAppliedObject(render.RoleBindingGVK, ns, name)
		}
		return nil
	})
	if err != nil {
		return failure(t, err)
	}
	return ok(t)
}

// DeleteManagedRoleBindings removes all operator-owned RoleBindings from ns
// during Workspace deletion (Step 1: Revoke).
func DeleteManagedRoleBindings(ctx context.Context, c client.Client, ns string) error {
	for _, name := range render.ManagedRoleBindingNames {
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		if err := c.Delete(ctx, rb); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting RoleBinding %s in %s: %w", name, ns, err)
		}
		forgetAppliedObject(render.RoleBindingGVK, ns, name)
	}
	return nil
}
