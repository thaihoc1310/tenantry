package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

// Capsule losing its own race on a new Namespace (AlreadyExists) does not
// degrade a Ready Workspace: its copies are there, so it stays Ready. A real
// replication error degrades it.
func TestReplicationRaceDoesNotDegrade(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	ws := newWorkspace("acme-race")
	if err := testClient.Create(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-race")
	capsuleReconciles(t, "acme-race")
	reconcileOnce(t, r, "acme-race")
	if got := getWorkspace(t, "acme-race").Status.Phase; got != v1.PhaseReady {
		t.Fatalf("phase %s", got)
	}
	failWith := func(message string) {
		t.Helper()
		rep := &unstructured.Unstructured{}
		rep.SetGroupVersionKind(render.ReplicationGVK)
		if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-race"}, rep); err != nil {
			t.Fatal(err)
		}
		rep.Object["status"] = map[string]any{
			"size": int64(0),
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "False", "reason": "Failed", "message": "applying of 1 resources failed",
				"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
			}},
			"processedItems": []any{map[string]any{
				"group": "", "version": "v1", "kind": "LimitRange", "name": render.LimitRangeName, "namespace": "acme-race-frontend",
				"origin": "0/raw-0", "status": map[string]any{"status": "False", "type": "Ready", "message": message},
			}},
		}
		if err := testClient.Status().Update(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	failWith(`apply failed for item 0/raw-0: creating target: limitranges "tenantry-defaults" already exists`)
	reconcileOnce(t, r, "acme-race")
	ws = getWorkspace(t, "acme-race")
	if c := condition(ws, v1.ConditionPolicyReady); c.Status != metav1.ConditionTrue || ws.Status.Phase != v1.PhaseReady {
		t.Errorf("Capsule's own race: %+v, phase %s", c, ws.Status.Phase)
	}
	failWith("apply failed for item 0/raw-0: admission webhook denied the request")
	reconcileOnce(t, r, "acme-race")
	ws = getWorkspace(t, "acme-race")
	if c := condition(ws, v1.ConditionPolicyReady); c.Reason != subreconciler.ReasonCapsuleNotReady || ws.Status.Phase != v1.PhaseDegraded {
		t.Errorf("a real replication error: %+v, phase %s", c, ws.Status.Phase)
	}
}

// Capsule's Ready=False from its own race keeps until its next resync, 60 s
// later; the copies actually in the Namespaces decide instead, but only for
// a status about the current spec and only race errors (namespace-latency.md).
func TestReplicationRaceTrustsCopies(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	if err := testClient.Create(ctx, newWorkspace("acme-trust")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-trust")
	capsuleReconciles(t, "acme-trust")
	reconcileOnce(t, r, "acme-trust")
	capsuleReplicates(t, "acme-trust")
	reconcileOnce(t, r, "acme-trust")
	if got := getWorkspace(t, "acme-trust").Status.Phase; got != v1.PhaseReady {
		t.Fatalf("phase %s", got)
	}
	// status sets the replication Ready=False for one item failing with
	// message, its status and condition observing generation seen.
	status := func(seen int64, message string) {
		t.Helper()
		rep := &unstructured.Unstructured{}
		rep.SetGroupVersionKind(render.ReplicationGVK)
		if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-trust"}, rep); err != nil {
			t.Fatal(err)
		}
		if seen == 0 {
			seen = rep.GetGeneration()
		}
		rep.Object["status"] = map[string]any{
			"size": int64(0), "observedGeneration": seen,
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "False", "reason": "Failed", "message": "applying of 1 resources failed",
				"observedGeneration": seen, "lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
			}},
			"processedItems": []any{map[string]any{
				"group": "", "version": "v1", "kind": "LimitRange", "name": render.LimitRangeName, "namespace": "acme-trust-frontend",
				"origin": "0/raw-0", "status": map[string]any{"status": "False", "type": "Ready", "message": message},
			}},
		}
		if err := testClient.Status().Update(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	const race = `apply failed for item 0/raw-0: creating target: limitranges "tenantry-defaults" already exists`
	policy := func() (metav1.Condition, v1.WorkspacePhase) {
		t.Helper()
		reconcileOnce(t, r, "acme-trust")
		ws := getWorkspace(t, "acme-trust")
		return condition(ws, v1.ConditionPolicyReady), ws.Status.Phase
	}

	// A race only, every copy in place: Ready, no 60 s wait.
	status(0, race)
	if c, phase := policy(); c.Status != metav1.ConditionTrue || phase != v1.PhaseReady {
		t.Errorf("race only, copies in place: %+v, phase %s", c, phase)
	}

	// A status about an older spec: not trusted, wait. The spec changes (a new
	// generation) and the race report is about the generation before.
	rep := &unstructured.Unstructured{}
	rep.SetGroupVersionKind(render.ReplicationGVK)
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-trust"}, rep); err != nil {
		t.Fatal(err)
	}
	old := rep.GetGeneration()
	if err := unstructured.SetNestedField(rep.Object, "61s", "spec", "resyncPeriod"); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Update(ctx, rep); err != nil {
		t.Fatal(err)
	}
	status(old, race)
	if c, _ := policy(); c.Reason != subreconciler.ReasonProgressing {
		t.Errorf("stale generation: %+v", c)
	}

	// A real replication error: Degraded as before, copies or not.
	status(0, "apply failed for item 0/raw-0: admission webhook denied the request")
	if c, phase := policy(); c.Reason != subreconciler.ReasonCapsuleNotReady || phase != v1.PhaseDegraded {
		t.Errorf("a real error: %+v, phase %s", c, phase)
	}

	// From generation 2 on a race is not enough: the copies may still have
	// the old content, so wait for Capsule's Ready on the current spec; then
	// the copies of a new Namespace are still waited for.
	ws := getWorkspace(t, "acme-trust")
	ws.Spec.Namespaces = []string{"frontend", "backend"}
	if err := testClient.Update(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-trust") // creates acme-trust-backend
	status(0, race)
	if c, _ := policy(); c.Reason != subreconciler.ReasonProgressing || !strings.Contains(c.Message, "reconcile") {
		t.Errorf("generation 2, race only: %+v", c)
	}
	rep = &unstructured.Unstructured{}
	rep.SetGroupVersionKind(render.ReplicationGVK)
	if err := testClient.Get(ctx, client.ObjectKey{Name: "acme-trust"}, rep); err != nil {
		t.Fatal(err)
	}
	ready := readyCondition()
	ready["observedGeneration"] = rep.GetGeneration()
	rep.Object["status"] = map[string]any{"size": int64(0), "observedGeneration": rep.GetGeneration(), "conditions": []any{ready}}
	if err := testClient.Status().Update(ctx, rep); err != nil {
		t.Fatal(err)
	}
	if c, _ := policy(); c.Reason != subreconciler.ReasonProgressing || !strings.Contains(c.Message, "acme-trust-backend") {
		t.Errorf("generation 2 Ready, a copy missing: %+v", c)
	}
	capsuleReplicates(t, "acme-trust")
	if c, phase := policy(); c.Status != metav1.ConditionTrue || phase != v1.PhaseReady {
		t.Errorf("generation 2 Ready, then every copy: %+v, phase %s", c, phase)
	}
}

// applyOrder records the kind of every object applied, in order.
type applyOrder struct {
	client.Client
	kinds []string
}

func (a *applyOrder) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var head struct{ Kind string }
	if err := json.Unmarshal(raw, &head); err != nil {
		return err
	}
	a.kinds = append(a.kinds, head.Kind)
	return a.Client.Apply(ctx, obj, opts...)
}

// The first pass applies the GlobalTenantResource before the first
// Namespace: Capsule's namespace-trigger copies into a new Namespace only
// the replications it already knows of (docs/design/policy-ready-copies.md).
func TestReplicationBeforeNamespaces(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	order := &applyOrder{Client: testClient}
	r.Client = order
	if err := testClient.Create(ctx, newWorkspace("acme-order")); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-order")
	rep, ns := slices.Index(order.kinds, "GlobalTenantResource"), slices.Index(order.kinds, "Namespace")
	if rep < 0 || ns < 0 || rep > ns {
		t.Errorf("applied %v: want the GlobalTenantResource before the first Namespace", order.kinds)
	}
}
