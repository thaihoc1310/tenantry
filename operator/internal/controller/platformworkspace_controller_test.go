package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

func newWorkspace(name string) *v1.PlatformWorkspace {
	return &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PlatformWorkspaceSpec{
			OrganizationID: "org-01jabc", WorkspaceID: "ws-" + name, ClusterID: "cluster-a",
			NamespaceQuota: 3,
			Namespaces:     []string{"frontend"},
			Compute:        v1.Compute{Mode: v1.ComputeShared, SharedPoolID: testPool},
			StorageClasses: []string{"standard"},
			AccessBindings: []v1.AccessBinding{
				{GroupSubject: "oidc:org_01jabc:group_owner", Role: v1.RoleTenantOwner},
				{GroupSubject: "oidc:org_01jabc:group_dev", Role: v1.RoleDeveloper},
			},
		},
	}
}

func getWorkspace(t *testing.T, name string) *v1.PlatformWorkspace {
	t.Helper()
	ws := &v1.PlatformWorkspace{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: name}, ws); err != nil {
		t.Fatal(err)
	}
	return ws
}

func condition(ws *v1.PlatformWorkspace, typ string) metav1.Condition {
	if c := meta.FindStatusCondition(ws.Status.Conditions, typ); c != nil {
		return *c
	}
	return metav1.Condition{Type: typ, Status: "absent"}
}

// Create → single native reconcile → Workspace Ready with Namespace, LimitRange,
// and RoleBindings; a second pass changes nothing; drift is restored.
func TestWorkspaceProvisioning(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	if err := testClient.Create(ctx, newWorkspace("acme-solar")); err != nil {
		t.Fatal(err)
	}

	if res := reconcileOnce(t, r, "acme-solar"); res.RequeueAfter != 0 {
		t.Errorf("native provisioning should be Ready immediately without requeue: %+v", res)
	}
	ws := getWorkspace(t, "acme-solar")
	if !slices.Contains(ws.Finalizers, v1.WorkspaceFinalizer) {
		t.Errorf("finalizers %v", ws.Finalizers)
	}
	for _, typ := range baseConditions {
		if c := condition(ws, typ); c.Status != metav1.ConditionTrue {
			t.Errorf("%s: %+v", typ, c)
		}
	}
	if ws.Status.Phase != v1.PhaseReady || ws.Status.ObservedGeneration != ws.Generation || ws.Status.CapsuleTenantRef != "" {
		t.Errorf("status %+v", ws.Status)
	}
	ns := &corev1.Namespace{}
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-solar-frontend"}, ns); err != nil {
		t.Fatalf("Namespace of spec.namespaces: %v", err)
	}
	if ns.Labels[v1.LabelWorkspace] != "acme-solar" || ns.Labels[v1.LabelWorkspaceID] != "ws-acme-solar" {
		t.Errorf("Namespace labels %v", ns.Labels)
	}
	if ns.Annotations[v1.AnnotationAllowedStorageClasses] != "standard" {
		t.Errorf("Namespace annotations %v", ns.Annotations)
	}
	lr := &corev1.LimitRange{}
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-solar-frontend", Name: render.LimitRangeName}, lr); err != nil {
		t.Fatalf("LimitRange: %v", err)
	}
	rb := &rbacv1.RoleBinding{}
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-solar-frontend", Name: render.RoleBindingOwner}, rb); err != nil {
		t.Fatalf("owner RoleBinding: %v", err)
	}

	// Idempotent: applying again changes neither the RoleBinding nor the status.
	rbVersion, wsVersion := rb.ResourceVersion, ws.ResourceVersion
	reconcileOnce(t, r, "acme-solar")
	reconcileOnce(t, r, "acme-solar")
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-solar-frontend", Name: render.RoleBindingOwner}, rb); err != nil {
		t.Fatal(err)
	}
	if rb.ResourceVersion != rbVersion {
		t.Errorf("RoleBinding changed on a second apply: %s → %s", rbVersion, rb.ResourceVersion)
	}
	if v := getWorkspace(t, "acme-solar").ResourceVersion; v != wsVersion {
		t.Errorf("PlatformWorkspace changed on a second pass: %s → %s", wsVersion, v)
	}

	// Drift on RoleBinding is restored.
	rb.Subjects = nil
	if err := testClient.Update(ctx, rb); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-solar")
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-solar-frontend", Name: render.RoleBindingOwner}, rb); err != nil {
		t.Fatal(err)
	}
	if len(rb.Subjects) != 1 || rb.Subjects[0].Name != "oidc:org_01jabc:group_owner" {
		t.Errorf("drift on RoleBinding was not restored: %+v", rb.Subjects)
	}
}

// Namespaces from kubectl show up as such and receive policies/RBAC;
// namespacesToDelete deletes only Namespaces of the Workspace.
func TestWorkspaceNamespaces(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	if err := testClient.Create(ctx, newWorkspace("acme-water")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-water")

	for name, labels := range map[string]map[string]string{
		"acme-water-scratch": {v1.LabelWorkspace: "acme-water"}, // kubectl create ns
		"acme-water-foreign": nil,                               // not the Workspace's
	} {
		if err := testClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
	}
	reconcileOnce(t, r, "acme-water")
	ws := getWorkspace(t, "acme-water")
	if len(ws.Status.Namespaces) != 2 ||
		ws.Status.Namespaces[0].Name != "acme-water-frontend" || ws.Status.Namespaces[0].Source != v1.SourcePortal ||
		ws.Status.Namespaces[1].Name != "acme-water-scratch" || ws.Status.Namespaces[1].Source != v1.SourceKubectl {
		t.Fatalf("status.namespaces %+v", ws.Status.Namespaces)
	}

	ws.Spec.Namespaces = []string{"frontend", "backend"}
	ws.Spec.NamespacesToDelete = []string{"acme-water-scratch", "acme-water-foreign"}
	if err := testClient.Update(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-water")
	ws = getWorkspace(t, "acme-water")
	if c := condition(ws, v1.ConditionNamespacesReady); c.Reason != subreconciler.ReasonProgressing || !strings.Contains(c.Message, "acme-water-scratch") {
		t.Errorf("while a Namespace goes away: %+v", c)
	}
	if ws.Status.Phase != v1.PhaseUpdating {
		t.Errorf("phase %s, want Updating", ws.Status.Phase)
	}
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-water-backend"}, &corev1.Namespace{}); err != nil {
		t.Errorf("acme-water-backend: %v", err)
	}
	foreign := &corev1.Namespace{}
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-water-foreign"}, foreign); err != nil || foreign.DeletionTimestamp != nil {
		t.Errorf("a Namespace outside the Workspace was deleted: %v %v", err, foreign.DeletionTimestamp)
	}
	finishNamespaceDeletion(t, "acme-water-scratch")
	reconcileOnce(t, r, "acme-water")
	ws = getWorkspace(t, "acme-water")
	if ws.Status.Phase != v1.PhaseReady || len(ws.Status.Namespaces) != 2 {
		t.Errorf("after the delete: phase %s, namespaces %+v", ws.Status.Phase, ws.Status.Namespaces)
	}
}

// The native finalizer: revokes RoleBindings and cordons Namespaces, deletes
// Namespaces and strips custom PVC finalizers, reports BlockedByFinalizer past
// BlockedAfter, and removes the finalizer once Namespaces are gone.
func TestWorkspaceFinalizer(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	ws := newWorkspace("acme-green")
	ws.Spec.Cordoned = true
	if err := testClient.Create(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-green")
	ws = getWorkspace(t, "acme-green")
	if c := condition(ws, v1.ConditionNamespacesReady); c.Reason != subreconciler.ReasonCordoned {
		t.Errorf("cordoned with a Namespace pending: %+v", c)
	}
	if err := testClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "acme-green-frontend", Labels: map[string]string{v1.LabelWorkspace: "acme-green"},
	}}); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-green")

	// Add a PVC with a custom finalizer and a built-in protection finalizer.
	if err := testClient.Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "held", Namespace: "acme-green-frontend",
			Finalizers: []string{"test.tenantry.io/hold", pvcProtectionFinalizer},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := testClient.Delete(ctx, getWorkspace(t, "acme-green")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-green")
	if ws := getWorkspace(t, "acme-green"); ws.Status.Phase != v1.PhaseDeleting {
		t.Errorf("phase %s, want Deleting", ws.Status.Phase)
	}
	for _, rbName := range render.ManagedRoleBindingNames {
		if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-green-frontend", Name: rbName}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("RoleBinding %s still present after step 1: %v", rbName, err)
		}
	}
	ns := &corev1.Namespace{}
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-green-frontend"}, ns); err != nil || ns.DeletionTimestamp == nil || ns.Labels[v1.LabelCordoned] != "true" {
		t.Fatalf("Namespace state: err=%v deleting=%v labels=%v", err, ns.DeletionTimestamp != nil, ns.Labels)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-green-frontend", Name: "held"}, pvc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pvc.Finalizers, []string{pvcProtectionFinalizer}) {
		t.Errorf("PVC finalizers = %v, want only [%s]", pvc.Finalizers, pvcProtectionFinalizer)
	}

	// Past the threshold: BlockedByFinalizer, naming the Namespace.
	r.BlockedAfter = 0
	reconcileOnce(t, r, "acme-green")
	if c := condition(getWorkspace(t, "acme-green"), v1.ConditionDeleting); c.Status != metav1.ConditionFalse ||
		c.Reason != v1.ReasonBlockedByFinalizer || !strings.Contains(c.Message, "acme-green-frontend") {
		t.Errorf("Deleting condition %+v", c)
	}

	finishNamespaceDeletion(t, "acme-green-frontend")
	reconcileOnce(t, r, "acme-green")
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-green"}, &v1.PlatformWorkspace{}); !apierrors.IsNotFound(err) {
		t.Errorf("PlatformWorkspace still there: %v", err)
	}
}

// Usage is computed directly from active Pods and PVCs across live Namespaces.
func TestWorkspaceUsage(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	ws := newWorkspace("acme-sun")
	ws.Spec.Resources = v1.ResourceList{"requests.cpu": resource.MustParse("2"), "pods": resource.MustParse("20")}
	if err := testClient.Create(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-sun")
	if err := testClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "acme-sun-frontend"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c", Image: "docker.io/library/pause:3.10",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "acme-sun-frontend"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("5Gi")},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-sun")
	ws = getWorkspace(t, "acme-sun")
	if c := condition(ws, v1.ConditionPolicyReady); c.Status != metav1.ConditionTrue || ws.Status.Phase != v1.PhaseReady {
		t.Errorf("PolicyReady %+v, phase %s", c, ws.Status.Phase)
	}
	cpu := ws.Status.Usage[subreconciler.ResourceRequestsCPU]
	storage := ws.Status.Usage[subreconciler.ResourceRequestsStorage]
	if cpu.String() != "300m" || storage.String() != "5Gi" || len(ws.Status.Namespaces) != 1 {
		t.Fatalf("usage %v, namespaces %+v", ws.Status.Usage, ws.Status.Namespaces)
	}
	if pods := ws.Status.Namespaces[0].Usage[subreconciler.ResourcePods]; pods.String() != "1" {
		t.Errorf("Namespace usage %v", ws.Status.Namespaces[0].Usage)
	}
}

// A Platform Admin's :force stops waiting for Namespaces and emits both
// ForceDelete and ForceDeleteLeftovers events.
func TestWorkspaceForceDelete(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	ws := newWorkspace("acme-wind")
	ws.Annotations = map[string]string{v1.AnnotationForceDelete: "true"}
	if err := testClient.Create(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-wind")
	if err := testClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: "acme-wind-frontend", Finalizers: []string{"test.tenantry.io/hold"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "docker.io/library/pause:3.10"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Delete(ctx, getWorkspace(t, "acme-wind")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-wind")
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-wind"}, &v1.PlatformWorkspace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("PlatformWorkspace still there: %v", err)
	}
	ns := &corev1.Namespace{}
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-wind-frontend"}, ns); err != nil || ns.DeletionTimestamp == nil || ns.Labels[v1.LabelCordoned] != "true" {
		t.Errorf("Namespace state: err=%v deleting=%v labels=%v", err, ns.DeletionTimestamp != nil, ns.Labels)
	}
	// Pod finalizer must NOT be stripped.
	pod := &corev1.Pod{}
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-wind-frontend", Name: "stuck"}, pod); err != nil || !slices.Contains(pod.Finalizers, "test.tenantry.io/hold") {
		t.Errorf("Pod finalizer was stripped: err=%v finalizers=%v", err, pod.Finalizers)
	}
	var gotForce, gotLeftovers string
	for {
		select {
		case e := <-r.Recorder.(*events.FakeRecorder).Events:
			if strings.Contains(e, "ForceDeleteLeftovers") {
				gotLeftovers = e
			} else if strings.Contains(e, "ForceDelete") {
				gotForce = e
			}
		default:
			goto done
		}
	}
done:
	if gotForce == "" {
		t.Error("no ForceDelete Event")
	}
	if !strings.Contains(gotLeftovers, "acme-wind-frontend") || !strings.Contains(gotLeftovers, "acme-wind-frontend/stuck") {
		t.Errorf("ForceDeleteLeftovers Event %q does not name namespace and stuck pod", gotLeftovers)
	}
}

func TestPhase(t *testing.T) {
	cond := func(typ, status, reason string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: metav1.ConditionStatus(status), Reason: reason}
	}
	allTrue := []metav1.Condition{
		cond(v1.ConditionComputeReady, "True", "Reconciled"),
		cond(v1.ConditionNamespacesReady, "True", "Reconciled"),
		cond(v1.ConditionPolicyReady, "True", "Reconciled"),
		cond(v1.ConditionIdentityBindingsReady, "True", "Reconciled"),
	}
	progressing := []metav1.Condition{
		cond(v1.ConditionNamespacesReady, "False", subreconciler.ReasonProgressing),
		cond(v1.ConditionIdentityBindingsReady, "True", "Reconciled"),
	}
	broken := []metav1.Condition{
		cond(v1.ConditionNamespacesReady, "False", subreconciler.ReasonNamespaceFailed),
		cond(v1.ConditionIdentityBindingsReady, "True", "Reconciled"),
	}
	rejected := []metav1.Condition{cond(v1.ConditionNamespacesReady, "False", subreconciler.ReasonRejected)}
	for _, c := range []struct {
		before v1.WorkspacePhase
		conds  []metav1.Condition
		want   v1.WorkspacePhase
	}{
		{"", nil, v1.PhaseProvisioning},
		{"", progressing, v1.PhaseProvisioning},
		{"", broken, v1.PhaseProvisioning},
		{"", rejected, v1.PhaseFailed},
		{v1.PhaseFailed, progressing, v1.PhaseProvisioning},
		{v1.PhaseProvisioning, allTrue, v1.PhaseReady},
		{v1.PhaseReady, progressing, v1.PhaseUpdating},
		{v1.PhaseReady, broken, v1.PhaseDegraded},
		{v1.PhaseUpdating, broken, v1.PhaseDegraded},
		{v1.PhaseDegraded, progressing, v1.PhaseUpdating},
		{v1.PhaseDegraded, allTrue, v1.PhaseReady},
	} {
		if got := phase(c.before, c.conds, baseConditions); got != c.want {
			t.Errorf("phase(%q, %v) = %s, want %s", c.before, c.conds, got, c.want)
		}
	}
	wsNoNet := newWorkspace("no-net")
	if got := applicable(wsNoNet); !slices.Equal(got, baseConditions) {
		t.Errorf("applicable(no network) = %v", got)
	}
	wsNet := newWorkspace("with-net")
	wsNet.Spec.Network = &v1.Network{AllocationRef: "a", CIDR: "10.240.0.0/24"}
	if got := applicable(wsNet); !slices.Contains(got, v1.ConditionNetworkReady) || len(got) != len(baseConditions)+1 {
		t.Errorf("applicable(with network) = %v", got)
	}
}

// The API server refuses to move a Workspace to another Organization or
// Cluster, or to give it another id; every other field may change.
func TestWorkspaceIdsImmutable(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	if err := testClient.Create(ctx, newWorkspace("acme-fixed")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testClient.Delete(ctx, newWorkspace("acme-fixed")) })

	for field, change := range map[string]func(*v1.PlatformWorkspaceSpec){
		"organizationId": func(s *v1.PlatformWorkspaceSpec) { s.OrganizationID = "org-other" },
		"workspaceId":    func(s *v1.PlatformWorkspaceSpec) { s.WorkspaceID = "ws-other" },
		"clusterId":      func(s *v1.PlatformWorkspaceSpec) { s.ClusterID = "cluster-b" },
	} {
		ws := getWorkspace(t, "acme-fixed")
		change(&ws.Spec)
		err := testClient.Update(ctx, ws)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), field+" is immutable") {
			t.Errorf("changing %s: %v, want it refused as immutable", field, err)
		}
	}
	ws := getWorkspace(t, "acme-fixed")
	ws.Spec.DisplayName = "Fixed"
	if err := testClient.Update(ctx, ws); err != nil {
		t.Fatalf("changing displayName: %v", err)
	}
}

// countingClient counts the server-side applies that reach the API server.
type countingClient struct {
	client.Client
	applies int
}

func (c *countingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	c.applies++
	return c.Client.Apply(ctx, obj, opts...)
}

func TestWorkspaceSkipsUnchangedApplies(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	counting := &countingClient{Client: testClient}
	r := newWorkspaceReconciler()
	r.Client = counting
	if err := testClient.Create(ctx, newWorkspace("acme-noop")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-noop")

	counting.applies = 0
	reconcileOnce(t, r, "acme-noop")
	if counting.applies != 0 {
		t.Errorf("%d applies on a pass with nothing to change", counting.applies)
	}

	ws := getWorkspace(t, "acme-noop")
	ws.Spec.AccessBindings = ws.Spec.AccessBindings[:1] // the Developer binding goes
	if err := testClient.Update(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-noop")
	if err := testClient.Get(ctx, client.ObjectKey{Namespace: "acme-noop-frontend", Name: render.RoleBindingDeveloper}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("the removed developer binding is still present: %v", err)
	}

	subreconciler.ForgetApplied(ws.Spec.WorkspaceID)
	counting.applies = 0
	reconcileOnce(t, r, "acme-noop")
	if counting.applies == 0 {
		t.Error("nothing applied after the memory was dropped")
	}
}

func newUnitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// End-to-end native reconcile unit test (runs without envtest).
func TestNativeWorkspaceReconcileFake(t *testing.T) {
	ctx := context.Background()
	ws := newWorkspace("acme-unit")
	ws.Spec.Network = &v1.Network{AllocationRef: "alloc-1", CIDR: "10.240.90.0/24"}
	t.Cleanup(func() { subreconciler.ForgetApplied(ws.Spec.WorkspaceID) })

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "wk-1", Labels: map[string]string{v1.LabelComputePool: testPool}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	kubectlNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-unit-kubectl", Labels: map[string]string{v1.LabelWorkspace: ws.Name}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app-0", Namespace: "acme-unit-kubectl"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-0", Namespace: "acme-unit-kubectl"},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("4Gi")},
		}},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}

	c := fake.NewClientBuilder().
		WithScheme(newUnitScheme(t)).
		WithStatusSubresource(&v1.PlatformWorkspace{}).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).
		WithObjects(ws, node, kubectlNS, pod, pvc).
		Build()

	r := &PlatformWorkspaceReconciler{
		Client:       c,
		Recorder:     events.NewFakeRecorder(20),
		BlockedAfter: 10 * time.Minute,
		APIReader:    c,
	}

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: ws.Name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("unexpected requeue: %+v", res)
	}

	got := &v1.PlatformWorkspace{}
	if err := c.Get(ctx, client.ObjectKey{Name: ws.Name}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseReady || got.Status.CapsuleTenantRef != "" {
		t.Fatalf("status = %+v", got.Status)
	}
	for _, typ := range applicable(got) {
		if cond := condition(got, typ); cond.Status != metav1.ConditionTrue {
			t.Errorf("%s = %+v", typ, cond)
		}
	}
	if q := got.Status.Usage[subreconciler.ResourceRequestsCPU]; q.String() != "200m" {
		t.Errorf("requests.cpu = %s, want 200m", q.String())
	}
	if q := got.Status.Usage[subreconciler.ResourceRequestsStorage]; q.String() != "4Gi" {
		t.Errorf("requests.storage = %s, want 4Gi", q.String())
	}
	if q := got.Status.Usage[subreconciler.ResourcePods]; q.String() != "1" {
		t.Errorf("pods = %s, want 1", q.String())
	}
	for _, nsName := range []string{"acme-unit-frontend", "acme-unit-kubectl"} {
		if err := c.Get(ctx, client.ObjectKey{Namespace: nsName, Name: render.LimitRangeName}, &corev1.LimitRange{}); err != nil {
			t.Errorf("LimitRange in %s: %v", nsName, err)
		}
		var nps networkingv1.NetworkPolicyList
		if err := c.List(ctx, &nps, client.InNamespace(nsName)); err != nil || len(nps.Items) != 5 {
			t.Errorf("NetworkPolicies in %s: err=%v count=%d", nsName, err, len(nps.Items))
		}
		for _, rbName := range []string{render.RoleBindingOwner, render.RoleBindingDeveloper} {
			if err := c.Get(ctx, client.ObjectKey{Namespace: nsName, Name: rbName}, &rbacv1.RoleBinding{}); err != nil {
				t.Errorf("RoleBinding %s in %s: %v", rbName, nsName, err)
			}
		}
	}
}

// Native finalizer unit test (runs without envtest): revokes RBAC, cordons NS,
// strips custom PVC finalizers while preserving pvc-protection and Pod
// finalizers, reports BlockedByFinalizer, and handles force-delete events.
func TestNativeWorkspaceFinalizerFake(t *testing.T) {
	ctx := context.Background()
	now := metav1.NewTime(time.Now().Add(-15 * time.Minute))
	ws := newWorkspace("acme-fin")
	ws.Finalizers = []string{v1.WorkspaceFinalizer}
	ws.DeletionTimestamp = &now
	ws.Spec.Compute = v1.Compute{Mode: v1.ComputeDedicated, NodeName: "ded-1"}
	t.Cleanup(func() { subreconciler.ForgetApplied(ws.Spec.WorkspaceID) })

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ded-1",
			Labels: map[string]string{
				v1.LabelDedicatedOrg:        ws.Spec.OrganizationID,
				render.MembershipLabel(ws):  "true",
				"workspaces.tenantry.io/ot": "true",
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "acme-fin-frontend",
			Labels:     map[string]string{v1.LabelWorkspace: ws.Name},
			Finalizers: []string{"kubernetes"},
		},
	}
	rbOwner := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: render.RoleBindingOwner, Namespace: ns.Name}}
	rbDev := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: render.RoleBindingDeveloper, Namespace: ns.Name}}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-1", Namespace: ns.Name,
			Finalizers: []string{"custom.io/hold", pvcProtectionFinalizer},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "stuck-pod", Namespace: ns.Name,
			Finalizers: []string{"custom.io/pod-hold"},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(newUnitScheme(t)).
		WithStatusSubresource(&v1.PlatformWorkspace{}).
		WithObjects(ws, node, ns, rbOwner, rbDev, pvc, pod).
		Build()

	rec := events.NewFakeRecorder(20)
	r := &PlatformWorkspaceReconciler{
		Client:       c,
		Recorder:     rec,
		BlockedAfter: 10 * time.Minute,
		APIReader:    c,
	}

	// Pass 1: past BlockedAfter -> revokes RoleBindings, cordons NS, deletes NS,
	// strips custom PVC finalizer, keeps pvc-protection and Pod finalizer, sets BlockedByFinalizer.
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: ws.Name}})
	if err != nil {
		t.Fatalf("finalize pass 1: %v", err)
	}
	if res.RequeueAfter != 30*time.Second {
		t.Errorf("BlockedAfter requeue = %v, want 30s", res.RequeueAfter)
	}
	for _, rbName := range []string{render.RoleBindingOwner, render.RoleBindingDeveloper} {
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: rbName}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("RoleBinding %s not deleted: %v", rbName, err)
		}
	}
	gotNS := &corev1.Namespace{}
	if err := c.Get(ctx, client.ObjectKey{Name: ns.Name}, gotNS); err != nil {
		t.Fatal(err)
	}
	if gotNS.Labels[v1.LabelCordoned] != "true" || gotNS.DeletionTimestamp == nil {
		t.Errorf("NS after finalize pass 1: labels=%v deleting=%v", gotNS.Labels, gotNS.DeletionTimestamp != nil)
	}
	gotPVC := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: pvc.Name}, gotPVC); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotPVC.Finalizers, []string{pvcProtectionFinalizer}) {
		t.Errorf("PVC finalizers = %v, want [%s]", gotPVC.Finalizers, pvcProtectionFinalizer)
	}
	gotPod := &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: pod.Name}, gotPod); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotPod.Finalizers, []string{"custom.io/pod-hold"}) {
		t.Errorf("Pod finalizers touched: %v", gotPod.Finalizers)
	}
	gotWS := &v1.PlatformWorkspace{}
	if err := c.Get(ctx, client.ObjectKey{Name: ws.Name}, gotWS); err != nil {
		t.Fatal(err)
	}
	if cnd := condition(gotWS, v1.ConditionDeleting); cnd.Status != metav1.ConditionFalse || cnd.Reason != v1.ReasonBlockedByFinalizer {
		t.Errorf("Deleting condition = %+v, want False/BlockedByFinalizer", cnd)
	}

	// Pass 2: set tenantry.io/force-delete=true -> removes Dedicated node label,
	// emits ForceDelete & ForceDeleteLeftovers with stuck pod, removes finalizer.
	gotWS.Annotations = map[string]string{v1.AnnotationForceDelete: "true"}
	if err := c.Update(ctx, gotWS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: ws.Name}}); err != nil {
		t.Fatalf("finalize force-delete: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: ws.Name}, &v1.PlatformWorkspace{}); !apierrors.IsNotFound(err) {
		t.Errorf("PlatformWorkspace still exists after force-delete: %v", err)
	}
	gotNode := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: "ded-1"}, gotNode); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotNode.Labels[render.MembershipLabel(ws)]; ok {
		t.Errorf("Dedicated membership label still on node: %v", gotNode.Labels)
	}
	if gotNode.Labels["workspaces.tenantry.io/ot"] != "true" || gotNode.Labels[v1.LabelDedicatedOrg] != ws.Spec.OrganizationID {
		t.Errorf("unrelated node labels touched: %v", gotNode.Labels)
	}
	var forceEvt, leftoverEvt string
	for {
		select {
		case e := <-rec.Events:
			if strings.Contains(e, "ForceDeleteLeftovers") {
				leftoverEvt = e
			} else if strings.Contains(e, "ForceDelete") {
				forceEvt = e
			}
		default:
			goto checkEvents
		}
	}
checkEvents:
	if forceEvt == "" {
		t.Error("missing ForceDelete event")
	}
	if !strings.Contains(leftoverEvt, "acme-fin-frontend/stuck-pod") {
		t.Errorf("ForceDeleteLeftovers event = %q, want stuck-pod", leftoverEvt)
	}
}
