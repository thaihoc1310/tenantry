package subreconciler

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// Policy directly server-side applies the LimitRange and (when ws.Spec.Network
// != nil) the 5 baseline NetworkPolicies into every live non-terminating
// Namespace of ws, concurrently across Namespaces. When ws.Spec.Network == nil,
// any stale managed NetworkPolicies in those Namespaces are deleted.
func Policy(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, namespaces []corev1.Namespace) Result {
	const t = v1.ConditionPolicyReady
	err := forEachLiveNamespace(ctx, namespaces, func(ctx context.Context, ns string) error {
		if err := Apply(ctx, c, render.LimitRange(ws, ns)); err != nil {
			return fmt.Errorf("LimitRange in %s: %w", ns, err)
		}
		if ws.Spec.Network != nil {
			for _, np := range render.NativeNetworkPolicies(ws, ns) {
				if err := Apply(ctx, c, np); err != nil {
					return fmt.Errorf("NetworkPolicy %s in %s: %w", np.GetName(), ns, err)
				}
			}
			return nil
		}
		var list networkingv1.NetworkPolicyList
		if err := c.List(ctx, &list,
			client.InNamespace(ns),
			client.MatchingLabels{v1.LabelManaged: "true", v1.LabelWorkspaceID: ws.Spec.WorkspaceID},
		); err != nil {
			return fmt.Errorf("listing managed NetworkPolicies in %s: %w", ns, err)
		}
		for i := range list.Items {
			np := &list.Items[i]
			if np.DeletionTimestamp != nil {
				continue
			}
			if err := c.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting stale NetworkPolicy %s in %s: %w", np.Name, ns, err)
			}
			forgetAppliedObject(render.NetworkPolicyGVK, ns, np.Name)
		}
		return nil
	})
	if err != nil {
		return failure(t, err)
	}
	return ok(t)
}
