package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/metrics"
	"github.com/thaihoc1310/tenantry/operator/internal/observe"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

// recheck is how soon a pass that waits on something looks again; watches
// usually wake it earlier.
const recheck = 5 * time.Second

// PlatformWorkspaceReconciler runs the native sub-reconcilers of a Workspace
// in order and writes its status.
type PlatformWorkspaceReconciler struct {
	client.Client
	Recorder events.EventRecorder
	// BlockedAfter is how long the finalizer waits for Namespaces before it
	// reports BlockedByFinalizer (IMPLEMENTATION-PLAN §12, decision 8).
	BlockedAfter time.Duration
	// APIReader lists the Pods a force-delete leaves behind, straight from
	// the API server; nil skips them.
	APIReader client.Reader
	// Workers is how many Workspaces are reconciled at once; 0 is one.
	Workers int
}

func (r *PlatformWorkspaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ws := &v1.PlatformWorkspace{}
	if err := r.Get(ctx, req.NamespacedName, ws); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ws.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, ws)
	}
	if controllerutil.AddFinalizer(ws, v1.WorkspaceFinalizer) {
		if err := r.Update(ctx, ws); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := ws.DeepCopy()

	// 1. compute: verify shared pool nodes or label Dedicated node.
	computeRes := subreconciler.Compute(ctx, r.Client, ws)
	if computeRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, computeRes.Condition)
	}

	// 2. network: apply the Calico IPPool when ws.Spec.Network != nil.
	networkRes, hasNetwork := subreconciler.Network(ctx, r.Client, r.Scheme(), ws)
	if networkRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, networkRes.Condition)
	}

	// 3. namespaces: reconcile spec.namespaces, spec.namespacesToDelete, and
	// sync managed labels/annotations across all live Namespaces of ws.
	nsRes := subreconciler.Namespaces(ctx, r.Client, ws)
	if nsRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, nsRes.Condition)
	}

	// 4. list all Workspace Namespaces (portal + kubectl).
	existing, err := subreconciler.TenantNamespaces(ctx, r.Client, ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	// If step 3 just created a portal Namespace and the informer cache has not
	// observed it yet, include it so Policy and RBAC apply into it immediately
	// rather than reporting Ready before its objects exist.
	if nsRes.Condition.Status == metav1.ConditionTrue && !ws.Spec.Cordoned {
		existing = ensurePortalNamespaces(ws, existing)
	}

	// 5. policy: directly apply LimitRange and baseline NetworkPolicies.
	policyRes := subreconciler.Policy(ctx, r.Client, ws, existing)
	if policyRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, policyRes.Condition)
	}

	// 6. rbac: directly apply RoleBindings and delete stale ones.
	rbacRes := subreconciler.RBAC(ctx, r.Client, ws, existing)
	if rbacRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, rbacRes.Condition)
	}

	// 7. routes: apply Ingress per Route; status only.
	routes, err := subreconciler.Routes(ctx, r.Client, r.Scheme(), ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Routes = routes

	// 8. usage & namespaces status: compute directly from cached Pods and PVCs.
	usage, perNamespace, err := subreconciler.ComputeUsage(ctx, r.Client, existing)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Usage = usage
	ws.Status.Namespaces = observe.Namespaces(ws, existing, perNamespace)

	// 9. scheduling: Pods the scheduler cannot place; status only.
	scheduling, unschedulable, err := subreconciler.Scheduling(ctx, r.Client, existing)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Scheduling = scheduling
	services, err := subreconciler.Services(ctx, r.Client, existing)
	if err != nil {
		return ctrl.Result{}, err
	}
	for i := range ws.Status.Namespaces {
		ws.Status.Namespaces[i].UnschedulablePods = unschedulable[ws.Status.Namespaces[i].Name]
		ws.Status.Namespaces[i].Services = services[ws.Status.Namespaces[i].Name]
	}

	ws.Status.CapsuleTenantRef = ""

	results := []subreconciler.Result{computeRes, nsRes, policyRes, rbacRes}
	if hasNetwork {
		results = append(results, networkRes)
	}
	wait := false
	var after time.Duration
	for _, res := range results {
		setCondition(ws, res.Condition)
		wait = wait || res.Wait
		if res.After > 0 && (after == 0 || res.After < after) {
			after = res.After
		}
	}
	ws.Status.Phase = phase(before.Status.Phase, ws.Status.Conditions, applicable(ws))
	if ws.Status.Phase == v1.PhaseReady && (before.Status.Phase == "" || before.Status.Phase == v1.PhaseProvisioning) {
		metrics.ProvisionSeconds.Observe(time.Since(ws.CreationTimestamp.Time).Seconds())
	}
	ws.Status.ObservedGeneration = ws.Generation
	if err := r.patchStatus(ctx, before, ws); err != nil {
		return ctrl.Result{}, err
	}
	if wait {
		return ctrl.Result{RequeueAfter: recheck}, nil
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// ensurePortalNamespaces appends any non-deleted portal-declared Namespace that
// step 3 just created if the informer cache has not yet observed it.
func ensurePortalNamespaces(ws *v1.PlatformWorkspace, existing []corev1.Namespace) []corev1.Namespace {
	seen := make(map[string]bool, len(existing))
	for i := range existing {
		seen[existing[i].Name] = true
	}
	for _, suffix := range ws.Spec.Namespaces {
		name := render.NamespaceName(ws, suffix)
		if seen[name] || slices.Contains(ws.Spec.NamespacesToDelete, name) {
			continue
		}
		existing = append(existing, corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Labels:      render.NativeNamespaceLabels(ws),
				Annotations: render.NativeNamespaceAnnotations(ws),
			},
		})
	}
	return existing
}

// fail records a step the API server could not answer and hands the error
// back to controller-runtime, which retries with backoff. observedGeneration
// stays where it was: the pass did not finish.
func (r *PlatformWorkspaceReconciler) fail(ctx context.Context, before, ws *v1.PlatformWorkspace, c metav1.Condition) error {
	setCondition(ws, c)
	if err := r.patchStatus(ctx, before, ws); err != nil {
		return err
	}
	return fmt.Errorf("%s: %s", c.Type, c.Message)
}

func setCondition(ws *v1.PlatformWorkspace, c metav1.Condition) {
	c.ObservedGeneration = ws.Generation
	meta.SetStatusCondition(&ws.Status.Conditions, c)
}

func (r *PlatformWorkspaceReconciler) patchStatus(ctx context.Context, before, ws *v1.PlatformWorkspace) error {
	if equality.Semantic.DeepEqual(before.Status, ws.Status) {
		return nil
	}
	return r.Status().Patch(ctx, ws, client.MergeFrom(before))
}

func (r *PlatformWorkspaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	byWorkspaceLabel := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[v1.LabelWorkspace]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	hasWorkspaceLabel := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[v1.LabelWorkspace] != ""
	})
	ipPool := &unstructured.Unstructured{}
	ipPool.SetGroupVersionKind(render.IPPoolGVK)

	byNamespaceWorkspace := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		ns := &corev1.Namespace{}
		if err := r.Get(ctx, client.ObjectKey{Name: o.GetNamespace()}, ns); err != nil {
			return nil
		}
		if name := ns.Labels[v1.LabelWorkspace]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})

	byNode := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var list v1.PlatformWorkspaceList
		if err := r.List(ctx, &list); err != nil {
			return nil
		}
		pool := o.GetLabels()[v1.LabelComputePool]
		var reqs []reconcile.Request
		for _, ws := range list.Items {
			c := ws.Spec.Compute
			if (c.Mode == v1.ComputeDedicated && c.NodeName == o.GetName()) || (c.Mode == v1.ComputeShared && pool != "" && c.SharedPoolID == pool) {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: ws.Name}})
			}
		}
		return reqs
	})

	changed := predicate.ResourceVersionChangedPredicate{}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.PlatformWorkspace{}).
		Owns(ipPool, builder.WithPredicates(changed)).
		Owns(&networkingv1.Ingress{}, builder.WithPredicates(changed)).
		Watches(&corev1.Namespace{}, byWorkspaceLabel, builder.WithPredicates(hasWorkspaceLabel, changed)).
		Watches(&corev1.LimitRange{}, byNamespaceWorkspace, builder.WithPredicates(changed)).
		Watches(&networkingv1.NetworkPolicy{}, byNamespaceWorkspace, builder.WithPredicates(changed)).
		Watches(&rbacv1.RoleBinding{}, byNamespaceWorkspace, builder.WithPredicates(changed)).
		Watches(&corev1.Service{}, byNamespaceWorkspace, builder.WithPredicates(changed)).
		Watches(&corev1.Pod{}, byNamespaceWorkspace, builder.WithPredicates(podChanged)).
		Watches(&corev1.PersistentVolumeClaim{}, byNamespaceWorkspace, builder.WithPredicates(pvcChanged)).
		Watches(&corev1.Node{}, byNode, builder.WithPredicates(nodeChanged)).
		Named("platformworkspace").
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Workers}).
		Complete(quiet{r, "platformworkspaces"})
}

// nodeChanged lets through the Node updates a Workspace can see: its labels
// (pool, Dedicated Organization, membership) and Ready, which compute and the
// finalizer read, and whether it takes Pods (unschedulable, taints).
var nodeChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, okOld := e.ObjectOld.(*corev1.Node)
		n, okNew := e.ObjectNew.(*corev1.Node)
		if !okOld || !okNew {
			return true
		}
		return !maps.Equal(o.Labels, n.Labels) || nodeReady(o) != nodeReady(n) ||
			o.Spec.Unschedulable != n.Spec.Unschedulable || !equality.Semantic.DeepEqual(o.Spec.Taints, n.Spec.Taints)
	},
}

// podChanged lets through only the Pod events that can change a Workspace's
// status.usage or status.scheduling: active Pod creation/deletion, phase
// transitions to/from terminal, scheduling condition changes, or in-place
// resource resizes. Routine kubelet status updates are ignored.
var podChanged = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return isActivePod(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		if podUnschedulable(e.ObjectOld) != podUnschedulable(e.ObjectNew) {
			return true
		}
		if isActivePod(e.ObjectOld) != isActivePod(e.ObjectNew) {
			return true
		}
		return !equality.Semantic.DeepEqual(podUsage(e.ObjectOld), podUsage(e.ObjectNew))
	},
	DeleteFunc:  func(e event.DeleteEvent) bool { return isActivePod(e.Object) },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func isActivePod(o client.Object) bool {
	p, ok := o.(*corev1.Pod)
	return ok && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}

func podUsage(o client.Object) v1.ResourceList {
	if p, ok := o.(*corev1.Pod); ok {
		return subreconciler.PodResourceUsage(p)
	}
	return nil
}

func podUnschedulable(o client.Object) string {
	if p, ok := o.(*corev1.Pod); ok {
		return subreconciler.Unschedulable(p)
	}
	return ""
}

// pvcChanged lets through PVC events that can change status.usage or require
// finalizer cleanup during Workspace deletion.
var pvcChanged = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return isActivePVC(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		if isActivePVC(e.ObjectOld) != isActivePVC(e.ObjectNew) {
			return true
		}
		if (e.ObjectOld.GetDeletionTimestamp() == nil) != (e.ObjectNew.GetDeletionTimestamp() == nil) {
			return true
		}
		oldReq := pvcStorageRequest(e.ObjectOld)
		return oldReq.Cmp(pvcStorageRequest(e.ObjectNew)) != 0
	},
	DeleteFunc:  func(e event.DeleteEvent) bool { return isActivePVC(e.Object) },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func isActivePVC(o client.Object) bool {
	pvc, ok := o.(*corev1.PersistentVolumeClaim)
	return ok && pvc.Status.Phase != corev1.ClaimLost
}

func pvcStorageRequest(o client.Object) resource.Quantity {
	if pvc, ok := o.(*corev1.PersistentVolumeClaim); ok {
		return pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	}
	return resource.Quantity{}
}

// ActivePodsCacheOptions returns the manager cache configuration for Pods:
// excludes terminal Pods (Succeeded/Failed) via field selector and trims heavy
// fields via cache.Transform while keeping ObjectMeta, resource requirements,
// overhead, NodeName, Status.Phase, and Status.Conditions.
func ActivePodsCacheOptions() cache.ByObject {
	return cache.ByObject{
		Field: fields.AndSelectors(
			fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
			fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)),
		),
		Transform: trimPod,
	}
}

func trimPod(obj any) (any, error) {
	p, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	meta := p.ObjectMeta
	meta.ManagedFields = nil
	if meta.Annotations != nil {
		if _, hasLastApplied := meta.Annotations[corev1.LastAppliedConfigAnnotation]; hasLastApplied {
			copied := maps.Clone(meta.Annotations)
			delete(copied, corev1.LastAppliedConfigAnnotation)
			meta.Annotations = copied
		}
	}
	containers := make([]corev1.Container, len(p.Spec.Containers))
	for i, c := range p.Spec.Containers {
		containers[i] = corev1.Container{
			Name:      c.Name,
			Resources: c.Resources,
		}
	}
	var initContainers []corev1.Container
	if len(p.Spec.InitContainers) > 0 {
		initContainers = make([]corev1.Container, len(p.Spec.InitContainers))
		for i, c := range p.Spec.InitContainers {
			initContainers[i] = corev1.Container{
				Name:          c.Name,
				RestartPolicy: c.RestartPolicy,
				Resources:     c.Resources,
			}
		}
	}
	return &corev1.Pod{
		TypeMeta:   p.TypeMeta,
		ObjectMeta: meta,
		Spec: corev1.PodSpec{
			NodeName:       p.Spec.NodeName,
			Containers:     containers,
			InitContainers: initContainers,
			Resources:      p.Spec.Resources,
			Overhead:       p.Spec.Overhead,
		},
		Status: corev1.PodStatus{
			Phase:      p.Status.Phase,
			Conditions: p.Status.Conditions,
		},
	}, nil
}
