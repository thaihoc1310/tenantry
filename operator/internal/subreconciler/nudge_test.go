package subreconciler

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// A nudge sets the annotation at the current time, at most once a minute,
// also after Capsule has deleted it; a fresh annotation counts as a nudge.
// Copies missing, however long, nudge nothing; a failed nudge changes nothing.
func TestReplicationNudge(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	at := t0
	now = func() time.Time { return at }
	defer func() { now = time.Now }()

	ws := replicaWorkspace(true)
	rep := render.Replication(ws)
	rep.SetGeneration(1)
	ns := tenantNamespace("acme-solar-web", "uid-web")
	patches := 0
	count := interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		patches++
		return c.Patch(ctx, obj, p, opts...)
	}}
	cl := interceptor.NewClient(replicaClient(t, ns, rep.DeepCopy()).(client.WithWatch), count)
	r := &Replicas{Reader: cl}
	live := func() *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(render.ReplicationGVK)
		if err := cl.Get(ctx, client.ObjectKey{Name: rep.GetName()}, u); err != nil {
			t.Fatal(err)
		}
		return u
	}

	// Copies missing for an hour: waiting, no nudge.
	r.waiting = map[string]time.Time{ws.Name: t0.Add(-time.Hour)}
	if res, _ := replicated(ctx, cl, ws, live(), r, nil); res.Condition.Reason != ReasonProgressing || res.After != replicaRetry || patches != 0 {
		t.Errorf("copies missing: %+v after %v, %d nudges; want Progressing after %v, none", res.Condition, res.After, patches, replicaRetry)
	}

	step := func(name string, d time.Duration, wantPatches int) {
		t.Helper()
		at = t0.Add(d)
		r.nudge(ctx, cl, ws, live(), "test")
		if patches != wantPatches {
			t.Errorf("%s: %d nudges, want %d", name, patches, wantPatches)
		}
	}
	step("first", 0, 1)
	if got := live().GetAnnotations()[reconcileAnnotation]; got != at.UTC().Format(time.RFC3339Nano) {
		t.Errorf("annotation %q, want the time of the nudge", got)
	}
	if g := live().GetGeneration(); g != 1 {
		t.Errorf("generation %d after the nudge", g)
	}
	step("30 s later", 30*time.Second, 1)
	// Capsule reconciles and deletes the annotation; the Workspace wakes.
	u := live()
	u.SetAnnotations(nil)
	if err := cl.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	step("annotation deleted, 40 s after", 40*time.Second, 1)
	step("a minute after", 61*time.Second, 2)

	// Another process nudged a moment ago: not again.
	fresh := live()
	fresh.SetAnnotations(map[string]string{reconcileAnnotation: at.Add(-10 * time.Second).Format(time.RFC3339Nano)})
	(&Replicas{Reader: cl}).nudge(ctx, cl, ws, fresh, "test")
	if patches != 2 {
		t.Errorf("fresh annotation: %d nudges, want 2", patches)
	}

	// The replication gone: the patch fails, nothing panics, the next try
	// still waits its minute.
	gone := replicaClient(t, ns)
	r4 := &Replicas{Reader: gone}
	r4.nudge(ctx, gone, ws, rep, "test")
	if _, seen := r4.nudged[ws.Name]; !seen {
		t.Error("a failed nudge is not remembered")
	}
}

// From generation 2 on, a race on the current spec older than nudgeAfter
// holds PolicyReady (replicationGate) and calls for a nudge; nothing else does.
func TestRaceHeld(t *testing.T) {
	at := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	now = func() time.Time { return at }
	defer func() { now = time.Now }()
	const (
		race    = `apply failed for item 0/raw-1: creating target: networkpolicies "tenant-default-deny" already exists`
		webhook = "apply failed for item 0/raw-2: admission webhook denied the request"
	)
	gtr := func(gen, seen int64, status, reason string, since time.Duration, messages ...string) *unstructured.Unstructured {
		rep := render.Replication(replicaWorkspace(true))
		rep.SetGeneration(gen)
		items := []any{}
		for _, m := range messages {
			items = append(items, map[string]any{"status": map[string]any{"status": "False", "message": m}})
		}
		rep.Object["status"] = map[string]any{
			"observedGeneration": seen,
			"conditions":         []any{map[string]any{"type": "Ready", "status": status, "reason": reason, "lastTransitionTime": at.Add(-since).Format(time.RFC3339)}},
			"processedItems":     items,
		}
		return rep
	}
	for name, c := range map[string]struct {
		rep  *unstructured.Unstructured
		want bool
	}{
		"gen 2 race for 3 min":        {gtr(2, 2, "False", "Failed", 3*time.Minute, race), true},
		"gen 2 no failed item, 1 min": {gtr(2, 2, "False", "Failed", time.Minute), true},
		"gen 2 race for 10 s":         {gtr(2, 2, "False", "Failed", 10*time.Second, race), false},
		"gen 2 webhook error":         {gtr(2, 2, "False", "Failed", 3*time.Minute, race, webhook), false},
		"gen 2 reconciling":           {gtr(2, 2, "False", capsuleReconciling, 3*time.Minute), false},
		"gen 2 report about 1":        {gtr(2, 1, "False", "Failed", 3*time.Minute, race), false},
		"gen 2 Ready":                 {gtr(2, 2, "True", "Succeeded", 3*time.Minute), false},
		"gen 1 race":                  {gtr(1, 1, "False", "Failed", 3*time.Minute, race), false},
	} {
		if got := raceHeld(c.rep); got != c.want {
			t.Errorf("%s: raceHeld %v, want %v", name, got, c.want)
		}
	}
}
