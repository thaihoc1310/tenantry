package controller

import (
	"context"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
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

// labelQuotaTenant is the label Capsule puts on a GlobalResourceQuota it
// made from a Tenant's quota rule, naming that Tenant.
const labelQuotaTenant = "projectcapsule.dev/tenant"

// PlatformWorkspaceReconciler runs the sub-reconcilers of a Workspace in
// order and writes its status (IMPLEMENTATION-PLAN §4.1).
type PlatformWorkspaceReconciler struct {
	client.Client
	Render   render.Options
	Recorder events.EventRecorder
	// BlockedAfter is how long the finalizer waits for Namespaces before it
	// reports BlockedByFinalizer (IMPLEMENTATION-PLAN §12, decision 8).
	BlockedAfter time.Duration
	// Proxy runs sub-reconciler proxyaccess; nil leaves it out, and
	// ProxyAccessReady with it.
	Proxy *subreconciler.ProxyProber
	// APIReader lists the Pods a force-delete leaves behind, straight from
	// the API server, so the operator does not cache every Pod; nil skips them.
	APIReader client.Reader
	// Replicas checks that Capsule copied the LimitRange and NetworkPolicies
	// into every Namespace before PolicyReady; nil skips the check.
	Replicas *subreconciler.Replicas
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
	// 1. compute: the Dedicated node's membership label (the nodeSelector is
	// part of the Tenant).
	computeRes := subreconciler.Compute(ctx, r.Client, ws)
	if computeRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, computeRes.Condition)
	}
	// 2. network: the Calico IPPool the Namespaces' annotation names.
	networkRes, hasNetwork := subreconciler.Network(ctx, r.Client, r.Scheme(), ws)
	if networkRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, networkRes.Condition)
	}
	// 3. tenant (owners, namespace options, storage classes, guardrails and,
	// for rbac, the RoleBindings: one object, one apply).
	tenantRes, tenant := subreconciler.Tenant(ctx, r.Client, r.Scheme(), ws, r.Render)
	if tenantRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, tenantRes.Condition)
	}
	// The replication goes before the Namespaces, so that Capsule copies
	// into a new Namespace at once (ApplyReplication). An error is the
	// policy step's to report, which applies it again below.
	_, _ = subreconciler.ApplyReplication(ctx, r.Client, r.Scheme(), ws)
	// 3. namespaces, folded into CapsuleTenantReady: the Tenant must exist
	// for Capsule to accept them.
	results := []subreconciler.Result{tenantRes, computeRes}
	if tenant != nil {
		nsRes := subreconciler.Namespaces(ctx, r.Client, ws, subreconciler.TenantCordoned(tenant))
		if nsRes.Condition.Reason == subreconciler.ReasonApplyFailed {
			return ctrl.Result{}, r.fail(ctx, before, ws, nsRes.Condition)
		}
		if tenantRes.Condition.Status == metav1.ConditionTrue || nsRes.Condition.Reason != subreconciler.ReasonReconciled {
			results[0] = merge(tenantRes, nsRes)
		}
	}
	// 4. policy: the quota and Pod Security labels are in the Tenant; the
	// LimitRange and the baseline NetworkPolicies are replicated by Capsule.
	policyRes, quota := subreconciler.Policy(ctx, r.Client, r.Scheme(), ws, r.Replicas)
	if policyRes.Condition.Reason == subreconciler.ReasonApplyFailed {
		return ctrl.Result{}, r.fail(ctx, before, ws, policyRes.Condition)
	}
	// 5. rbac.
	results = append(results, policyRes, subreconciler.RBAC(tenant))
	if hasNetwork {
		results = append(results, networkRes)
	}

	// 6. routes: no condition, each Route reports in status.routes.
	routes, err := subreconciler.Routes(ctx, r.Client, r.Scheme(), ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Routes = routes

	existing, err := subreconciler.TenantNamespaces(ctx, r.Client, ws)
	if err != nil {
		return ctrl.Result{}, err
	}
	// 7. proxyaccess: the ProxySetting, and the probe through Capsule Proxy.
	var probeAgain time.Duration
	if r.Proxy != nil && tenant != nil {
		var proxyRes subreconciler.Result
		proxyRes, probeAgain = r.Proxy.ProxyAccess(ctx, r.Scheme(), ws, existing, subreconciler.TenantCordoned(tenant))
		if proxyRes.Condition.Reason == subreconciler.ReasonApplyFailed {
			return ctrl.Result{}, r.fail(ctx, before, ws, proxyRes.Condition)
		}
		proxyRes.Wait = false // probeAgain paces the probe
		results = append(results, proxyRes)
	}
	usage, perNamespace := subreconciler.Usage(quota)
	ws.Status.Usage = usage
	ws.Status.Namespaces = observe.Namespaces(ws, existing, perNamespace)
	// 8. scheduling: Pods the pool has no room for; status only, the
	// Workspace stays Ready.
	scheduling, unschedulable, err := subreconciler.Scheduling(ctx, r.Client, existing)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Scheduling = scheduling
	for i := range ws.Status.Namespaces {
		ws.Status.Namespaces[i].UnschedulablePods = unschedulable[ws.Status.Namespaces[i].Name]
	}
	if tenant != nil {
		ws.Status.CapsuleTenantRef = tenant.GetName()
	}
	wait := false
	after := probeAgain
	for _, res := range results {
		setCondition(ws, res.Condition)
		wait = wait || res.Wait
		if res.After > 0 && (after == 0 || res.After < after) {
			after = res.After
		}
	}
	// Everything after the Tenant waits on it; the old Tenant goes at its
	// own pace, so look again slowly.
	if tenantRes.Condition.Reason == subreconciler.ReasonTenantTerminating {
		wait = false
	}
	ws.Status.Phase = phase(before.Status.Phase, ws.Status.Conditions, applicable(ws, r.Proxy != nil))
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

// merge folds the namespaces step into CapsuleTenantReady: the worse of the two.
func merge(tenant, ns subreconciler.Result) subreconciler.Result {
	if tenant.Condition.Status != metav1.ConditionTrue && tenant.Condition.Reason != subreconciler.ReasonProgressing {
		return tenant
	}
	if ns.Condition.Status == metav1.ConditionTrue {
		return tenant
	}
	return ns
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
	tenant := &unstructured.Unstructured{}
	tenant.SetGroupVersionKind(render.TenantGVK)
	// A Namespace belongs to the Workspace named like its Tenant.
	byTenantLabel := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[render.LabelCapsuleTenant]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	hasTenantLabel := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[render.LabelCapsuleTenant] != ""
	})
	replication := &unstructured.Unstructured{}
	replication.SetGroupVersionKind(render.ReplicationGVK)
	ipPool := &unstructured.Unstructured{}
	ipPool.SetGroupVersionKind(render.IPPoolGVK)
	proxySetting := &unstructured.Unstructured{}
	proxySetting.SetGroupVersionKind(render.ProxySettingGVK)
	// A Service appearing or changing makes a Route of its Namespace ready
	// or not, a Pod becoming unschedulable or not changes status.scheduling:
	// the Workspace is named by the Namespace's tenant label.
	byNamespaceTenant := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		ns := &corev1.Namespace{}
		if err := r.Get(ctx, client.ObjectKey{Name: o.GetNamespace()}, ns); err != nil {
			return nil
		}
		if name := ns.Labels[render.LabelCapsuleTenant]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	// Capsule's GlobalResourceQuota names its Tenant in a label; its usage
	// becomes status.usage.
	quota := &unstructured.Unstructured{}
	quota.SetGroupVersionKind(render.QuotaGVK)
	byQuotaTenant := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[labelQuotaTenant]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	// A node changing (Ready, labels) matters to the Workspaces on it: its
	// Dedicated ones, and the Shared ones of the pool it is in.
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
	// A resync replays every cached object as an update with the same
	// resourceVersion. Through the watches below it would bring each
	// Workspace back once per watched kind every --resync (B5: about 9 passes
	// in 5 minutes, enough to keep one worker busy at 100 Workspaces); they
	// wake it only on a change, and the Workspace's own resync (For) is its
	// periodic pass.
	changed := predicate.ResourceVersionChangedPredicate{}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.PlatformWorkspace{}).
		Owns(tenant, builder.WithPredicates(changed)).
		Owns(replication, builder.WithPredicates(changed)).
		Owns(ipPool, builder.WithPredicates(changed)).
		Owns(proxySetting, builder.WithPredicates(changed)).
		Owns(&networkingv1.Ingress{}, builder.WithPredicates(changed)).
		Watches(&corev1.Service{}, byNamespaceTenant, builder.WithPredicates(changed)).
		Watches(&corev1.Pod{}, byNamespaceTenant, builder.WithPredicates(schedulingChanged)).
		Watches(quota, byQuotaTenant, builder.WithPredicates(changed)).
		Watches(&corev1.Node{}, byNode, builder.WithPredicates(nodeChanged)).
		Watches(&corev1.Namespace{}, byTenantLabel, builder.WithPredicates(hasTenantLabel, changed)).
		Named("platformworkspace").
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Workers}).
		Complete(quiet{r, "platformworkspaces"})
}

// nodeChanged lets through the Node updates a Workspace can see: its labels
// (pool, Dedicated Organization, membership) and Ready, which compute and the
// finalizer read, and whether it takes Pods (unschedulable, taints). The
// kubelet's status reports and resyncs change none of them, and each would
// otherwise bring back every Shared Workspace of the node's pool.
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

// schedulingChanged lets through only the Pod events that can change a
// Workspace's status.scheduling: a Pod becoming unschedulable or no longer,
// its message changing, or an unschedulable Pod going away. Leaving Pending
// reaches the operator as a delete, the cache holding Pending Pods only.
var schedulingChanged = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return podUnschedulable(e.Object) != "" },
	UpdateFunc: func(e event.UpdateEvent) bool {
		return podUnschedulable(e.ObjectOld) != podUnschedulable(e.ObjectNew)
	},
	DeleteFunc:  func(e event.DeleteEvent) bool { return podUnschedulable(e.Object) != "" },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func podUnschedulable(o client.Object) string {
	if p, ok := o.(*corev1.Pod); ok {
		return subreconciler.Unschedulable(p)
	}
	return ""
}

// PendingPodsOnly is the manager's cache option for Pods: the operator
// watches only Pending ones, for status.scheduling, never every Pod of the
// cluster. Every other Pod read goes to the API server (APIReader).
var PendingPodsOnly = cache.ByObject{Field: fields.OneTermEqualSelector("status.phase", string(corev1.PodPending))}
