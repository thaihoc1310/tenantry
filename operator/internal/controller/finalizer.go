package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

// pvcProtectionFinalizer is Kubernetes's built-in finalizer keeping a PVC
// alive while a Pod still mounts it. Custom finalizers are stripped on PVCs in
// terminating Workspace Namespaces; pvc-protection is preserved.
const pvcProtectionFinalizer = "kubernetes.io/pvc-protection"

// finalize is the in-cluster part of a native Workspace delete. Every pass
// starts over from the top and skips what is already done, so a restart in the
// middle is harmless.
func (r *PlatformWorkspaceReconciler) finalize(ctx context.Context, ws *v1.PlatformWorkspace) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ws, v1.WorkspaceFinalizer) {
		return ctrl.Result{}, nil
	}
	before := ws.DeepCopy()
	ws.Status.Phase = v1.PhaseDeleting
	progress := func(msg string) (ctrl.Result, error) {
		setCondition(ws, metav1.Condition{Type: v1.ConditionDeleting, Status: metav1.ConditionTrue, Reason: subreconciler.ReasonProgressing, Message: msg})
		return ctrl.Result{RequeueAfter: recheck}, client.IgnoreNotFound(r.patchStatus(ctx, before, ws))
	}

	namespaces, err := subreconciler.TenantNamespaces(ctx, r.Client, ws)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 1. Revoke: delete all operator-owned RoleBindings and cordon every
	// Workspace Namespace so tenant users lose access and cannot start new
	// workloads while deletion proceeds.
	cordonedVal := "true"
	for i := range namespaces {
		ns := &namespaces[i]
		if err := subreconciler.DeleteManagedRoleBindings(ctx, r.Client, ns.Name); err != nil {
			return ctrl.Result{}, err
		}
		if ns.Labels[v1.LabelCordoned] != cordonedVal {
			if err := subreconciler.SetNamespaceLabel(ctx, r.Client, ns.Name, v1.LabelCordoned, &cordonedVal); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
	}

	// 2. Delete all Workspace Namespaces and strip custom finalizers from PVCs
	// inside terminating Workspace Namespaces (never strip Pod finalizers).
	forced := ws.Annotations[v1.AnnotationForceDelete] == "true" && len(namespaces) > 0
	if len(namespaces) > 0 {
		nsNames := names(namespaces)
		for i := range namespaces {
			ns := &namespaces[i]
			if ns.DeletionTimestamp == nil {
				if err := r.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
			}
			if err := r.stripCustomPVCFinalizers(ctx, ns.Name); err != nil {
				return ctrl.Result{}, err
			}
		}
		switch {
		case forced:
			if r.Recorder != nil {
				r.Recorder.Eventf(ws, nil, corev1.EventTypeWarning, "ForceDelete", "Finalize",
					"force-delete: not waiting for Namespaces %s", strings.Join(nsNames, ", "))
			}
		case time.Since(ws.DeletionTimestamp.Time) > r.BlockedAfter:
			setCondition(ws, metav1.Condition{
				Type: v1.ConditionDeleting, Status: metav1.ConditionFalse, Reason: v1.ReasonBlockedByFinalizer,
				Message: "Namespaces still terminating: " + describe(namespaces),
			})
			return ctrl.Result{RequeueAfter: 30 * time.Second}, client.IgnoreNotFound(r.patchStatus(ctx, before, ws))
		default:
			return progress("waiting for Namespaces to go away: " + strings.Join(nsNames, ", "))
		}
	}

	// 3. The IPPool, once Calico gives out no address of the CIDR: the
	// Namespaces and their Pods are gone, so only a leak would hold one.
	// Deleting the pool through the Calico API server releases its blocks;
	// the CIDR is free for another Workspace once they are gone too.
	if ws.Spec.Network != nil {
		blocks, inUse, err := subreconciler.IPAMBlocks(ctx, r.Client, ws.Spec.Network.CIDR)
		if err != nil {
			return ctrl.Result{}, err
		}
		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(render.IPPoolGVK)
		err = r.Get(ctx, client.ObjectKey{Name: ws.Name}, pool)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		poolExists := err == nil
		var waitingFor string
		switch {
		case len(inUse) > 0:
			waitingFor = "Calico to free the addresses of " + ws.Spec.Network.CIDR + " still in use: " + strings.Join(inUse, ", ")
		case poolExists:
			if pool.GetDeletionTimestamp() == nil {
				if err := r.Delete(ctx, pool); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
			}
			waitingFor = "IPPool " + ws.Name + " to go away"
		case len(blocks) > 0:
			waitingFor = "Calico to release the blocks of " + ws.Spec.Network.CIDR + ": " + strings.Join(blocks, ", ")
		}
		if waitingFor != "" {
			if time.Since(ws.DeletionTimestamp.Time) > r.BlockedAfter {
				setCondition(ws, metav1.Condition{
					Type: v1.ConditionDeleting, Status: metav1.ConditionFalse, Reason: v1.ReasonBlockedByFinalizer,
					Message: "waiting for " + waitingFor,
				})
				return ctrl.Result{RequeueAfter: 30 * time.Second}, client.IgnoreNotFound(r.patchStatus(ctx, before, ws))
			}
			return progress("waiting for " + waitingFor)
		}
	}

	// 4. Dedicated: the node keeps the Organization's label and taint and
	// the other Workspaces' labels, only this Workspace's goes.
	if ws.Spec.Compute.Mode == v1.ComputeDedicated && ws.Spec.Compute.NodeName != "" {
		node := &corev1.Node{}
		switch err := r.Get(ctx, client.ObjectKey{Name: ws.Spec.Compute.NodeName}, node); {
		case err == nil:
			if _, labelled := node.Labels[render.MembershipLabel(ws)]; labelled {
				if err := subreconciler.SetNodeLabel(ctx, r.Client, node.Name, render.MembershipLabel(ws), nil); err != nil {
					return ctrl.Result{}, err
				}
			}
		case !apierrors.IsNotFound(err):
			return ctrl.Result{}, err
		}
	}

	// 5. Done: forget applied cache, emit ForceDeleteLeftovers if forced, and
	// remove the Workspace finalizer.
	subreconciler.ForgetApplied(ws.Spec.WorkspaceID)
	if forced && r.Recorder != nil {
		r.Recorder.Eventf(ws, nil, corev1.EventTypeWarning, "ForceDeleteLeftovers", "Finalize",
			"force-delete left Namespaces %s terminating; stuck Pods: %s",
			strings.Join(names(namespaces), ", "), r.stuckPods(ctx, namespaces))
	}
	controllerutil.RemoveFinalizer(ws, v1.WorkspaceFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, ws))
}

// stripCustomPVCFinalizers removes any non-built-in finalizers from PVCs in ns
// so custom/foreign PVC finalizers cannot block Workspace Namespace deletion.
// Pod finalizers are never touched.
func (r *PlatformWorkspaceReconciler) stripCustomPVCFinalizers(ctx context.Context, ns string) error {
	var pvcs corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &pvcs, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range pvcs.Items {
		pvc := &pvcs.Items[i]
		if len(pvc.Finalizers) == 0 {
			continue
		}
		var kept []string
		for _, f := range pvc.Finalizers {
			if f == pvcProtectionFinalizer {
				kept = append(kept, f)
			}
		}
		if len(kept) == len(pvc.Finalizers) {
			continue
		}
		orig := pvc.DeepCopy()
		pvc.Finalizers = kept
		if err := r.Patch(ctx, pvc, client.MergeFrom(orig)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func names(namespaces []corev1.Namespace) []string {
	out := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		out = append(out, ns.Name)
	}
	slices.Sort(out)
	return out
}

// stuckPods names the Pods still in namespaces, which hold their deletion.
func (r *PlatformWorkspaceReconciler) stuckPods(ctx context.Context, namespaces []corev1.Namespace) string {
	if r.APIReader == nil {
		return "unknown"
	}
	var out []string
	for _, ns := range namespaces {
		var pods corev1.PodList
		if err := r.APIReader.List(ctx, &pods, client.InNamespace(ns.Name)); err != nil {
			return "unknown (" + err.Error() + ")"
		}
		for _, p := range pods.Items {
			out = append(out, ns.Name+"/"+p.Name)
		}
	}
	if len(out) == 0 {
		return "none"
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// describe names each terminating Namespace with what Kubernetes says holds it.
func describe(namespaces []corev1.Namespace) string {
	var parts []string
	for _, ns := range namespaces {
		why := ""
		for _, c := range ns.Status.Conditions {
			if c.Status == corev1.ConditionTrue && c.Message != "" {
				why = c.Message
			}
		}
		if why == "" {
			parts = append(parts, ns.Name)
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", ns.Name, why))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, "; ")
}
