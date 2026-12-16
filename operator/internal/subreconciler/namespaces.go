package subreconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// optionalManagedNamespaceLabels are labels the operator may set or clear on
// Workspace Namespaces depending on ws.Spec.
var optionalManagedNamespaceLabels = []string{
	v1.LabelCordoned,
	render.LabelNetwork,
	v1.LabelComputePool,
}

// optionalManagedNamespaceAnnotations are annotations the operator may set or
// clear on Workspace Namespaces depending on ws.Spec.
var optionalManagedNamespaceAnnotations = []string{
	v1.AnnotationAllowedStorageClasses,
	render.AnnotationIPv4Pools,
}

// TenantNamespaces lists every Namespace tagged with tenantry.io/workspace=<ws.Name>,
// whether created by the portal or via kubectl.
func TenantNamespaces(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace) ([]corev1.Namespace, error) {
	var list corev1.NamespaceList
	if err := c.List(ctx, &list, client.MatchingLabels{v1.LabelWorkspace: ws.Name}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// Namespaces reconciles ws.Spec.Namespaces and ws.Spec.NamespacesToDelete, and
// keeps platform-managed labels and annotations synced across all existing
// non-terminating Namespaces of ws (including kubectl-created ones).
func Namespaces(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace) Result {
	const t = v1.ConditionNamespacesReady
	existing, err := TenantNamespaces(ctx, c, ws)
	if err != nil {
		return failure(t, err)
	}
	ours := make(map[string]corev1.Namespace, len(existing))
	for _, ns := range existing {
		ours[ns.Name] = ns
	}

	var create, remove, gone []string
	for _, suffix := range ws.Spec.Namespaces {
		name := render.NamespaceName(ws, suffix)
		if slices.Contains(ws.Spec.NamespacesToDelete, name) {
			continue // delete wins
		}
		create = append(create, suffix)
	}
	removeSet := map[string]bool{}
	for _, name := range ws.Spec.NamespacesToDelete {
		ns, found := ours[name]
		switch {
		case !found:
			// Gone already, or not owned by this Workspace.
		case ns.DeletionTimestamp != nil:
			gone = append(gone, name)
		default:
			remove = append(remove, name)
			removeSet[name] = true
		}
	}

	// Keep managed labels (including tenantry.io/cordoned) and annotations
	// (node-selector, tolerations, ipv4pools, allowed-storage-classes) synced
	// on every live non-terminating Namespace of ws, including kubectl-created
	// ones and even while cordoned.
	for i := range existing {
		ns := &existing[i]
		if ns.DeletionTimestamp != nil {
			continue
		}
		if !ws.Spec.Cordoned && removeSet[ns.Name] {
			continue
		}
		if err := syncNamespaceMetadata(ctx, c, ws, ns); err != nil {
			if IsTransient(err) {
				return failure(t, err)
			}
			return failed(t, ReasonNamespaceFailed, fmt.Sprintf("syncing Namespace %s: %v", ns.Name, err))
		}
	}

	if ws.Spec.Cordoned {
		var pending []string
		for _, s := range create {
			name := render.NamespaceName(ws, s)
			if _, found := ours[name]; !found {
				pending = append(pending, name)
			}
		}
		pending = append(pending, remove...)
		if len(pending) > 0 {
			slices.Sort(pending)
			return failed(t, ReasonCordoned, "the Workspace is cordoned; waiting to create or delete "+strings.Join(pending, ", "))
		}
		if len(gone) > 0 {
			slices.Sort(gone)
			return waiting(t, "waiting for Namespaces to go away: "+strings.Join(gone, ", "))
		}
		return ok(t)
	}

	for _, s := range create {
		name := render.NamespaceName(ws, s)
		if ns, found := ours[name]; found {
			if ns.DeletionTimestamp != nil {
				gone = append(gone, name) // recreate once the terminating Namespace is gone
			}
			continue
		}
		if err := Apply(ctx, c, render.NativeNamespace(ws, s)); err != nil {
			if IsTransient(err) {
				return failure(t, err)
			}
			return failed(t, ReasonNamespaceFailed, fmt.Sprintf("creating Namespace %s: %v", name, err))
		}
	}
	for _, name := range remove {
		ns := ours[name]
		if err := c.Delete(ctx, &ns); err != nil && !apierrors.IsNotFound(err) {
			if IsTransient(err) {
				return failure(t, err)
			}
			return failed(t, ReasonNamespaceFailed, fmt.Sprintf("deleting Namespace %s: %v", name, err))
		}
		forgetAppliedObject(render.NamespaceGVK, "", name)
		gone = append(gone, name)
	}
	if len(gone) > 0 {
		slices.Sort(gone)
		return waiting(t, "waiting for Namespaces to go away: "+strings.Join(gone, ", "))
	}
	return ok(t)
}

// syncNamespaceMetadata ensures an existing live Namespace of ws carries the
// exact managed labels and annotations rendered for ws, removing any stale
// optional platform keys even if another field manager originally set them.
func syncNamespaceMetadata(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, ns *corev1.Namespace) error {
	desiredLabels := render.NativeNamespaceLabels(ws)
	desiredAnns := render.NativeNamespaceAnnotations(ws)

	staleLabels := map[string]any{}
	for _, k := range optionalManagedNamespaceLabels {
		if _, want := desiredLabels[k]; !want {
			if _, has := ns.Labels[k]; has {
				staleLabels[k] = nil
			}
		}
	}
	staleAnns := map[string]any{}
	for _, k := range optionalManagedNamespaceAnnotations {
		if _, want := desiredAnns[k]; !want {
			if _, has := ns.Annotations[k]; has {
				staleAnns[k] = nil
			}
		}
	}
	if len(staleLabels) > 0 || len(staleAnns) > 0 {
		meta := map[string]any{}
		if len(staleLabels) > 0 {
			meta["labels"] = staleLabels
		}
		if len(staleAnns) > 0 {
			meta["annotations"] = staleAnns
		}
		patch, err := json.Marshal(map[string]any{"metadata": meta})
		if err != nil {
			return err
		}
		target := &corev1.Namespace{}
		target.Name = ns.Name
		if err := c.Patch(ctx, target, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return err
		}
	}

	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(render.NamespaceGVK)
	u.SetName(ns.Name)
	u.SetLabels(desiredLabels)
	u.SetAnnotations(desiredAnns)
	return Apply(ctx, c, u)
}

// SetNamespaceLabel sets (value != nil) or removes (nil) one label on a
// Namespace without touching other labels.
func SetNamespaceLabel(ctx context.Context, c client.Client, ns, key string, value *string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{key: value}}})
	if err != nil {
		return err
	}
	target := &corev1.Namespace{}
	target.Name = ns
	return c.Patch(ctx, target, client.RawPatch(types.MergePatchType, patch))
}
