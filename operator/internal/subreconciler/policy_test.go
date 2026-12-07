package subreconciler

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// Capsule's Ready=False with reason Reconciling is work under way, any other
// reason a failure.
func TestCapsuleReady(t *testing.T) {
	obj := func(reason string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": reason, "message": "x"},
		}}}}
	}
	if res, done := capsuleReady("PolicyReady", obj("Reconciling"), "o"); done || res.Condition.Reason != ReasonProgressing {
		t.Errorf("Reconciling: %+v", res.Condition)
	}
	if res, done := capsuleReady("PolicyReady", obj("Failed"), "o"); done || res.Condition.Reason != ReasonCapsuleNotReady {
		t.Errorf("Failed: %+v", res.Condition)
	}
	if res := TenantState("CapsuleTenantReady", obj("Reconciling")); res.Condition.Reason != ReasonProgressing {
		t.Errorf("Tenant Reconciling: %+v", res.Condition)
	}
}

// A replication Ready=False from Capsule's own race (AlreadyExists) or with
// a condition behind its items is under way for 2 minutes, then a failure;
// any other item error is a failure at once.
func TestReplicationRace(t *testing.T) {
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	now = func() time.Time { return at }
	defer func() { now = time.Now }()
	gtr := func(since time.Duration, messages ...string) *unstructured.Unstructured {
		items := []any{map[string]any{"kind": "LimitRange", "status": map[string]any{"status": "True", "type": "Ready"}}}
		for _, m := range messages {
			items = append(items, map[string]any{"kind": "NetworkPolicy", "status": map[string]any{"status": "False", "type": "Ready", "message": m}})
		}
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "False", "reason": "Failed", "message": "applying of 1 resources failed",
				"lastTransitionTime": at.Add(-since).Format(time.RFC3339),
			}},
			"processedItems": items,
		}}}
	}
	conflict := "apply failed for item 0/raw-3: applying object failed: Operation cannot be fulfilled on networkpolicies.networking.k8s.io \"tenant-allow-dns\": the object has been modified; please apply your changes to the latest version and try again"
	terminating := "apply failed for item 0/raw-0: creating target: limitranges \"tenantry-defaults\" is forbidden: unable to create new content in namespace x-scratch because it is being terminated"
	raced := "apply failed for item 0/raw-1: creating target: networkpolicies \"tenant-default-deny\" already exists"
	staleMeta := "apply failed for item 0/raw-4: applying managed metadata failed: the server rejected our request due to an error in our request"
	for name, c := range map[string]struct {
		obj  *unstructured.Unstructured
		want string
	}{
		"only already exists":         {gtr(10*time.Second, raced), ReasonProgressing},
		"a Namespace being deleted":   {gtr(10*time.Second, terminating), ReasonProgressing},
		"already exists and conflict": {gtr(10*time.Second, raced, conflict), ReasonProgressing},
		"stale metadata patch":        {gtr(10*time.Second, staleMeta), ReasonProgressing},
		"another 422":                 {gtr(10*time.Second, "apply failed for item 0/raw-4: applying object failed: the server rejected our request due to an error in our request"), ReasonCapsuleNotReady},
		"another error":               {gtr(10*time.Second, raced, "apply failed for item 0/raw-2: admission webhook denied"), ReasonCapsuleNotReady},
		"condition behind its items":  {gtr(10 * time.Second), ReasonProgressing},
		"race for 3 minutes":          {gtr(3*time.Minute, raced), ReasonProgressing}, // within one resync
		"race past the grace":         {gtr(replicationRaceGrace+time.Minute, raced), ReasonCapsuleNotReady},
	} {
		res, done := capsuleReady("PolicyReady", c.obj, "LimitRange replication x")
		if done || res.Condition.Reason != c.want {
			t.Errorf("%s: %+v, want %s", name, res.Condition, c.want)
		}
		if c.want == ReasonCapsuleNotReady && len(c.obj.Object["status"].(map[string]any)["processedItems"].([]any)) > 1 &&
			!strings.Contains(res.Condition.Message, "apply failed for item") {
			t.Errorf("%s: the items' messages are missing from %q", name, res.Condition.Message)
		}
	}
}

// With replicas, the copies in the Namespaces decide PolicyReady, not the
// replication's Ready, which Capsule writes minutes behind them under load
// (docs/design/policy-ready-copies.md). Its status still fails an item error
// other than Capsule's own race, fails a race older than 2 minutes while
// copies are missing, and from generation 2 on waits for Ready on the
// current spec.
func TestPolicyTrustsCopies(t *testing.T) {
	at := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	now = func() time.Time { return at }
	defer func() { now = time.Now }()
	const (
		race    = `apply failed for item 0/raw-1: creating target: networkpolicies "tenant-default-deny" already exists`
		webhook = "apply failed for item 0/raw-2: admission webhook denied the request"
	)
	ws := replicaWorkspace(true)
	// status: generation gen, Capsule's report about seen (0: none), its
	// Ready condition (nil: none) since the given time, failed items.
	gtr := func(gen, seen int64, ready map[string]any, since time.Duration, messages ...string) *unstructured.Unstructured {
		rep := render.Replication(ws)
		rep.SetGeneration(gen)
		status := map[string]any{}
		if seen > 0 {
			status["observedGeneration"] = seen
		}
		if ready != nil {
			ready["type"] = "Ready"
			ready["lastTransitionTime"] = at.Add(-since).Format(time.RFC3339)
			status["conditions"] = []any{ready}
		}
		items := []any{map[string]any{"kind": "LimitRange", "status": map[string]any{"status": "True", "type": "Ready"}}}
		for _, m := range messages {
			items = append(items, map[string]any{"kind": "NetworkPolicy", "status": map[string]any{"status": "False", "type": "Ready", "message": m}})
		}
		status["processedItems"] = items
		rep.Object["status"] = status
		return rep
	}
	notReady := func(reason string) map[string]any {
		return map[string]any{"status": "False", "reason": reason, "message": "applying of 1 resources failed"}
	}
	isReady := func() map[string]any { return map[string]any{"status": "True", "reason": "Succeeded"} }

	for name, c := range map[string]struct {
		rep    *unstructured.Unstructured
		copies bool
		want   string // a reason, or "True"
	}{
		"1 no status yet, copies there":            {gtr(1, 0, nil, 0), true, "True"},
		"2 reconciling, copies missing":            {gtr(1, 1, notReady("Reconciling"), 0), false, ReasonProgressing},
		"3 webhook error":                          {gtr(1, 1, notReady("Failed"), 0, race, webhook), true, ReasonCapsuleNotReady},
		"4 behind its items for 3 min, copies":     {gtr(1, 1, notReady("Failed"), 3*time.Minute), true, "True"},
		"4b race for 3 min, copies there":          {gtr(1, 1, notReady("Failed"), 3*time.Minute, race), true, "True"},
		"4c race past the grace, copies missing":   {gtr(1, 1, notReady("Failed"), replicationRaceGrace+time.Minute, race), false, ReasonCapsuleNotReady},
		"4e race for 3 min, copies missing":        {gtr(1, 1, notReady("Failed"), 3*time.Minute, race), false, ReasonProgressing},
		"4d race for 10 s, copies missing":         {gtr(1, 1, notReady("Failed"), 10*time.Second, race), false, ReasonProgressing},
		"5 generation 2, report about 1":           {gtr(2, 1, isReady(), 0), true, ReasonProgressing},
		"5b generation 2, no report":               {gtr(2, 0, isReady(), 0), true, ReasonProgressing},
		"5c generation 2 reconciling":              {gtr(2, 2, notReady("Reconciling"), 0), true, ReasonProgressing},
		"6 generation 2 Ready":                     {gtr(2, 2, isReady(), 0), true, "True"},
		"6b generation 2, race only, copies there": {gtr(2, 2, notReady("Failed"), 0, race), true, ReasonProgressing},
		"6c generation 2, webhook error":           {gtr(2, 2, notReady("Failed"), 0, webhook), true, ReasonCapsuleNotReady},
	} {
		ns := tenantNamespace("acme-solar-web", "uid-web")
		objs := []client.Object{ns}
		if c.copies {
			for _, it := range items(c.rep) {
				u := &unstructured.Unstructured{}
				u.SetGroupVersionKind(it.gvk)
				u.SetName(it.name)
				u.SetNamespace(ns.Name)
				objs = append(objs, u)
			}
		}
		cl := replicaClient(t, objs...)
		res, stop := replicationGate("PolicyReady", c.rep, "LimitRange replication x")
		if !stop {
			res, _ = replicated(context.Background(), cl, ws, c.rep, &Replicas{Reader: cl}, nil)
		}
		got := res.Condition.Reason
		if res.Condition.Status == metav1.ConditionTrue {
			got = "True"
		}
		if got != c.want {
			t.Errorf("%s: %+v, want %s", name, res.Condition, c.want)
		}
		if got == ReasonCapsuleNotReady && !strings.Contains(res.Condition.Message, "apply failed for item") {
			t.Errorf("%s: the items' messages are missing from %q", name, res.Condition.Message)
		}
	}
}
