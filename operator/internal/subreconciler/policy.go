package subreconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

// Policy applies the replication of the LimitRange and reports PolicyReady
// (sub-reconciler policy, IMPLEMENTATION-PLAN §4.1): the quota rule and the
// Pod Security labels are in the Tenant the tenant step applied, so policy
// is Ready once Capsule has turned the quota into a GlobalResourceQuota with
// the current hard and has replicated the LimitRange. It returns that
// GlobalResourceQuota, nil when the Workspace has no quota. With replicas,
// it is Ready once every live Namespace holds the replicated copies, without
// waiting for the replication's own Ready (replicationGate).
func Policy(ctx context.Context, c client.Client, scheme *runtime.Scheme, ws *v1.PlatformWorkspace, replicas *Replicas) (Result, *unstructured.Unstructured) {
	const t = v1.ConditionPolicyReady
	rep, err := ApplyReplication(ctx, c, scheme, ws)
	if errors.Is(err, errReplicationTerminating) {
		return waiting(t, "waiting for the deleted GlobalTenantResource "+ws.Name+" to go away"), nil
	}
	if err != nil {
		return failure(t, err), nil
	}
	what := "LimitRange replication " + rep.GetName()
	if replicas == nil {
		if res, done := capsuleReady(t, rep, what); !done {
			return res, nil
		}
	} else if res, stop := replicationGate(t, rep, what); stop {
		if raceHeld(rep) {
			replicas.nudge(ctx, c, ws, rep, "a race holds generation "+fmt.Sprint(rep.GetGeneration()))
		}
		// Otherwise the copies actually present decide, checked last below.
		return res, nil
	}

	if len(ws.Spec.Resources) == 0 {
		return replicated(ctx, c, ws, rep, replicas, nil)
	}
	quota := &unstructured.Unstructured{}
	quota.SetGroupVersionKind(render.QuotaGVK)
	switch err := c.Get(ctx, client.ObjectKey{Name: render.QuotaObjectName(ws)}, quota); {
	case apierrors.IsNotFound(err):
		return waiting(t, "waiting for Capsule to create GlobalResourceQuota "+render.QuotaObjectName(ws)), nil
	case err != nil:
		return failure(t, err), nil
	}
	if res, done := capsuleReady(t, quota, "GlobalResourceQuota "+quota.GetName()); !done {
		return res, quota
	}
	hard := quantities(quota, "status", "total", "hard")
	for k, want := range ws.Spec.Resources {
		if got, found := hard[k]; !found || got.Cmp(want) != 0 {
			return waiting(t, fmt.Sprintf("waiting for Capsule to apply %s=%s to GlobalResourceQuota %s", k, want.String(), quota.GetName())), quota
		}
	}
	return replicated(ctx, c, ws, rep, replicas, quota)
}

// ApplyReplication applies the Workspace's GlobalTenantResource, owned by
// it. The controller calls it before the Namespaces too: Capsule's
// namespace-trigger copies into a new Namespace only the replications its
// cache holds when it handles the Namespace's creation, and never looks
// again; one applied later waits for its own reconcile, minutes under load
// (docs/design/policy-ready-copies.md).
// A deleted one still waiting for Capsule's finalizer is not applied:
// the finalizer of a Workspace deleted under the same name does not wait
// for it, and it carries that Workspace as its controller.
func ApplyReplication(ctx context.Context, c client.Client, scheme *runtime.Scheme, ws *v1.PlatformWorkspace) (*unstructured.Unstructured, error) {
	rep := render.Replication(ws)
	if err := controllerutil.SetControllerReference(ws, rep, scheme); err != nil {
		return nil, err
	}
	if live, err := readLive(ctx, c, rep); err == nil && live.GetDeletionTimestamp() != nil {
		return nil, errReplicationTerminating
	}
	return rep, Apply(ctx, c, rep)
}

var errReplicationTerminating = errors.New("GlobalTenantResource being deleted")

// replicated is PolicyReady's last check: the copies are in every Namespace.
// While they are not, it looks again every replicaSoon, then replicaRetry
// (Wait would wait the controller's 5 s recheck).
func replicated(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, rep *unstructured.Unstructured,
	replicas *Replicas, quota *unstructured.Unstructured) (Result, *unstructured.Unstructured) {
	const t = v1.ConditionPolicyReady
	if replicas == nil {
		return ok(t), quota
	}
	missing, again, err := replicas.Missing(ctx, c, ws, rep)
	if err != nil {
		return failure(t, err), quota
	}
	if missing != "" {
		if detail, stuck := raceStuck(rep); stuck {
			return failed(t, ReasonCapsuleNotReady, fmt.Sprintf("Capsule: LimitRange replication %s: %s; still missing %s", rep.GetName(), detail, missing)), quota
		}
		r := waiting(t, "waiting for Capsule to copy the Namespace defaults into "+missing)
		r.Wait, r.After = false, again
		return r, quota
	}
	return ok(t), quota
}

// capsuleReconciling is the reason Capsule gives Ready=False while it is
// still working on an object, which under load can last a minute: under
// way, not a failure.
const capsuleReconciling = "Reconciling"

// replicationRaceGrace is how long a GlobalTenantResource may stay
// Ready=False from a race before it counts as a failure. Capsule 0.15.2
// replicates into a new Namespace from two controllers at once and the one
// that loses the race fails: AlreadyExists when both create an object
// (createTarget), Conflict ("the object has been modified") when both update
// it. The GlobalTenantResource controller records the failure in its status
// and returns no error, so it looks again only at its next resync
// (render.ReplicationResync, plus up to 10 % jitter) or on a spec change;
// the copy itself is usually there already, from the namespace-trigger.
// Past one full resync and a minute, Capsule is stuck for real and the
// Workspace must say so.
const replicationRaceGrace = render.ReplicationResync*11/10 + time.Minute

// raceMessages are the item errors of those races: both controllers create
// an object, both update it, or one writes into a Namespace being deleted
// (Capsule reads its state from a cache), all seen on the lab. The last is
// the same update race seen on bench-b1: Capsule 0.15.2 patches the managed
// metadata of a copy with a JSON patch that first tests the resourceVersion
// its apply returned, and when the other controller wrote the copy in
// between, the test fails and the API server answers 422 with this generic
// message (later Capsule patches the resourceVersion and gets a Conflict).
var raceMessages = []string{
	"already exists",
	"the object has been modified",
	"because it is being terminated",
	"applying managed metadata failed: the server rejected our request due to an error in our request",
}

// now is time.Now, replaced in tests.
var now = time.Now

// replicationRace looks at a replication's items when it is Ready=False:
// retrying is true while, within replicationRaceGrace, every failed item
// failed only because another writer created or changed it first, or no
// item failed at all (the condition is behind its items). detail carries the items' own
// messages either way.
func replicationRace(obj *unstructured.Unstructured, cond map[string]any) (retrying bool, detail string) {
	if _, found, _ := unstructured.NestedSlice(obj.Object, "status", "processedItems"); !found {
		return false, ""
	}
	messages, raced := failedItems(obj)
	detail = strings.Join(messages, "; ")
	if len(messages) == 0 {
		detail = "every item is replicated, Capsule's condition is behind"
	}
	since, err := time.Parse(time.RFC3339, fmt.Sprint(cond["lastTransitionTime"]))
	if err != nil || now().Sub(since) > replicationRaceGrace {
		return false, detail
	}
	return raced, detail
}

// replicationGate is what the GlobalTenantResource's status still decides
// when the copies in the Namespaces are checked (docs/design/policy-ready-copies.md).
// Capsule writes that status on its own resync, behind its copies: one
// resyncPeriod after a race (60 s on the lab before render.ReplicationResync,
// docs/report/namespace-latency.md), minutes under load (C4 on bench-b1:
// p50 196 s at 300 replications, while the copies were there after 16 s).
// From generation 2 on, a race on the reconcile of the new spec holds
// PolicyReady for up to one render.ReplicationResync plus its jitter. So the status holds PolicyReady back only to fail on an
// item error other than Capsule's own race, and, from generation 2 on, until
// Capsule reports Ready on the current spec: copies being there says nothing
// of their content (a race may have kept an old one), while every copy of
// generation 1 comes from that spec.
func replicationGate(t string, rep *unstructured.Unstructured, what string) (Result, bool) {
	cond, current, reported := replicationReady(rep)
	if current && cond != nil && cond["status"] != "True" && cond["reason"] != capsuleReconciling {
		if messages, raced := failedItems(rep); !raced {
			return failed(t, ReasonCapsuleNotReady, fmt.Sprintf("Capsule: %s: %v: %v: %s", what, cond["reason"], cond["message"], strings.Join(messages, "; "))), true
		}
	}
	if rep.GetGeneration() > 1 && (!reported || cond == nil || cond["status"] != "True") {
		return waiting(t, "waiting for Capsule to reconcile "+what), true
	}
	return Result{}, false
}

// raceStuck says a replication still missing copies is stuck on Capsule's
// own race: its Ready=False about the current spec names only race errors
// and is older than replicationRaceGrace. With every copy there, the same
// status is only behind (replicationGate).
func raceStuck(rep *unstructured.Unstructured) (string, bool) {
	cond, current, _ := replicationReady(rep)
	if !current || cond == nil || cond["status"] == "True" || cond["reason"] == capsuleReconciling {
		return "", false
	}
	messages, raced := failedItems(rep)
	if !raced || len(messages) == 0 {
		return "", false
	}
	since, err := time.Parse(time.RFC3339, fmt.Sprint(cond["lastTransitionTime"]))
	if err == nil && now().Sub(since) <= replicationRaceGrace {
		return "", false
	}
	return strings.Join(messages, "; "), true
}

// raceHeld says replicationGate holds a generation 2 or later back on
// Capsule's own race: its report on the current spec is Ready=False, not
// Reconciling, with only race errors or no failed item, for over nudgeAfter.
// Capsule tries again only at its next resync, or when nudged.
func raceHeld(rep *unstructured.Unstructured) bool {
	cond, _, reported := replicationReady(rep)
	if rep.GetGeneration() < 2 || !reported || cond == nil || cond["status"] == "True" || cond["reason"] == capsuleReconciling {
		return false
	}
	if _, raced := failedItems(rep); !raced {
		return false
	}
	since, err := time.Parse(time.RFC3339, fmt.Sprint(cond["lastTransitionTime"]))
	return err == nil && now().Sub(since) > nudgeAfter
}

// replicationReady finds a replication's Ready condition. current: the
// status is not about an older spec (Capsule may leave observedGeneration
// out); reported: it says so, for the current generation.
func replicationReady(rep *unstructured.Unstructured) (cond map[string]any, current, reported bool) {
	seen, found, _ := unstructured.NestedInt64(rep.Object, "status", "observedGeneration")
	current, reported = !found || seen == rep.GetGeneration(), found && seen == rep.GetGeneration()
	conds, _, _ := unstructured.NestedSlice(rep.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] != "Ready" {
			continue
		}
		if g, ok := c["observedGeneration"].(int64); ok && g != rep.GetGeneration() {
			current, reported = false, false
		}
		return c, current, reported
	}
	return nil, current, reported
}

// failedItems lists the messages of a replication's failed items; raced:
// each is one of Capsule's own races (raceMessages), true when none failed.
func failedItems(rep *unstructured.Unstructured) (messages []string, raced bool) {
	items, _, _ := unstructured.NestedSlice(rep.Object, "status", "processedItems")
	raced = true
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		st, _ := item["status"].(map[string]any)
		if st == nil || st["status"] != "False" {
			continue
		}
		msg, _ := st["message"].(string)
		messages = append(messages, msg)
		raced = raced && slices.ContainsFunc(raceMessages, func(m string) bool { return strings.Contains(msg, m) })
	}
	return messages, raced
}

// capsuleReady reads the Ready condition Capsule keeps on its objects, for
// the object's current generation when Capsule reports one.
func capsuleReady(t string, obj *unstructured.Unstructured, what string) (Result, bool) {
	if seen, found, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration"); found && seen != obj.GetGeneration() {
		return waiting(t, "waiting for Capsule to reconcile "+what), false
	}
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if cond["type"] != "Ready" {
			continue
		}
		if cond["status"] == "True" {
			return Result{}, true
		}
		if cond["reason"] == capsuleReconciling {
			return waiting(t, "waiting for Capsule to reconcile "+what), false
		}
		if retrying, detail := replicationRace(obj, cond); retrying {
			return waiting(t, "waiting for Capsule to retry "+what+": "+detail), false
		} else if detail != "" {
			return failed(t, ReasonCapsuleNotReady, fmt.Sprintf("Capsule: %s: %v: %v: %s", what, cond["reason"], cond["message"], detail)), false
		}
		return failed(t, ReasonCapsuleNotReady, fmt.Sprintf("Capsule: %s: %v: %v", what, cond["reason"], cond["message"])), false
	}
	return waiting(t, "waiting for Capsule to reconcile "+what), false
}

// Usage reads what the Workspace uses from its GlobalResourceQuota: the
// total, and each Namespace's share (status.usage, status.namespaces[].usage).
func Usage(quota *unstructured.Unstructured) (v1.ResourceList, map[string]v1.ResourceList) {
	if quota == nil {
		return nil, nil
	}
	perNamespace := map[string]v1.ResourceList{}
	byNs, _, _ := unstructured.NestedMap(quota.Object, "status", "namespaceUsage")
	for ns := range byNs {
		perNamespace[ns] = quantities(quota, "status", "namespaceUsage", ns, "used")
	}
	return quantities(quota, "status", "total", "used"), perNamespace
}

func quantities(obj *unstructured.Unstructured, path ...string) v1.ResourceList {
	raw, found, _ := unstructured.NestedStringMap(obj.Object, path...)
	if !found {
		return nil
	}
	out := v1.ResourceList{}
	for k, s := range raw {
		if q, err := resource.ParseQuantity(s); err == nil {
			out[k] = q
		}
	}
	return out
}
