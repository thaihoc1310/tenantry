package subreconciler

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// replicaSoon is how often a Workspace waiting for Capsule to copy its
// LimitRange and NetworkPolicies into a new Namespace looks again: the copies
// came 0 to 11 s after the Namespace on the lab (docs/report/namespace-latency.md),
// about 17 s at the Capsule QPS ceiling (bench-b1, C4-after). They come from
// Capsule's namespace-trigger, on the Namespace event, not from the
// GlobalTenantResource's resync, so these do not follow render.ReplicationResync.
// Past replicaSoonFor of waiting, Capsule is not keeping up or not copying
// at all, and the Workspace looks again every replicaRetry instead.
const (
	replicaSoon    = 2 * time.Second
	replicaSoonFor = time.Minute
	replicaRetry   = 30 * time.Second
)

// Replicas checks that Capsule has copied every object of a Workspace's
// GlobalTenantResource into each of its Namespaces. The replication's Ready
// condition alone is not enough: on the lab it was True while a new
// Namespace still had no NetworkPolicy, so the Workspace said Ready while
// the tenantry-tenant-network-ready policy still refused its Pods.
//
// It reads with Reader, straight from the API server, so the operator needs
// get on NetworkPolicies and LimitRanges but no cache of every one of them
// in the cluster. A Namespace found complete is remembered and not read
// again; Capsule puts back a copy someone deletes. What is remembered of a
// Workspace is only its live Namespaces of the last pass, and Forget drops
// it when the Workspace is deleted.
type Replicas struct {
	Reader client.Reader

	mu       sync.Mutex
	complete map[string]map[string]bool // Workspace → namespace UID | object list, all present
	waiting  map[string]time.Time       // Workspace → since when copies are missing
	nudged   map[string]time.Time       // Workspace → when its replication was last nudged
}

// Forget drops what is remembered of a deleted Workspace.
func (r *Replicas) Forget(name string) {
	r.mu.Lock()
	delete(r.complete, name)
	delete(r.waiting, name)
	delete(r.nudged, name)
	r.mu.Unlock()
}

// reconcileAnnotation is how Capsule 0.15.2 is asked to reconcile one of its
// objects now (meta.ReconcileAnnotation): its GlobalTenantResource
// controller watches changes of the value (ReconcileRequestedPredicate) and
// deletes the annotation at the end of the reconcile.
const reconcileAnnotation = "reconcile.projectcapsule.dev/requestedAt"

// nudgeEvery is how often a Workspace may nudge its replication; nudgeAfter
// is how long a race may hold generation 2 or later before it does.
const (
	nudgeEvery = time.Minute
	nudgeAfter = 30 * time.Second
)

// nudge asks Capsule to reconcile the replication now instead of at its next
// resync (render.ReplicationResync, 20 min), when a race holds generation 2
// or later (raceHeld): a merge patch of the annotation only, which leaves the
// generation alone. Copies still missing are not nudged: the operator cannot
// tell missing from late, and under load that would bring the 60 s resync
// back on exactly the replications Capsule is behind on
// (docs/design/policy-ready-copies.md). At most once per nudgeEvery per
// Workspace. The time is remembered here (dropped once every copy is there,
// or by Forget; lost on a restart, which costs at most one nudge more), not
// read back from the annotation:
// Capsule deletes it when it reconciles, and that change wakes the Workspace
// at once (it watches its replication), so the annotation alone would nudge
// again after every reconcile. A fresh annotation (another operator process,
// a restart) counts too. The patch's outcome never changes the Workspace's
// result: a failed nudge only leaves the resync to do the work.
func (r *Replicas) nudge(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, rep *unstructured.Unstructured, why string) {
	t := now()
	if at, err := time.Parse(time.RFC3339Nano, rep.GetAnnotations()[reconcileAnnotation]); err == nil && t.Sub(at) < nudgeEvery {
		return
	}
	r.mu.Lock()
	if last, seen := r.nudged[ws.Name]; seen && t.Sub(last) < nudgeEvery {
		r.mu.Unlock()
		return
	}
	if r.nudged == nil {
		r.nudged = map[string]time.Time{}
	}
	r.nudged[ws.Name] = t
	r.mu.Unlock()
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, reconcileAnnotation, t.UTC().Format(time.RFC3339Nano))
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(rep.GroupVersionKind())
	obj.SetName(rep.GetName())
	if err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		log.FromContext(ctx).Error(err, "could not ask Capsule to reconcile the replication", "globalTenantResource", rep.GetName(), "why", why)
		return
	}
	log.FromContext(ctx).Info("asked Capsule to reconcile the replication now", "globalTenantResource", rep.GetName(), "why", why)
}

// replicaItem is one object the replication copies into every Namespace.
type replicaItem struct {
	gvk  schema.GroupVersionKind
	name string
}

// items lists the objects of a GlobalTenantResource's rawItems.
func items(rep *unstructured.Unstructured) []replicaItem {
	var out []replicaItem
	resources, _, _ := unstructured.NestedSlice(rep.Object, "spec", "resources")
	for _, r := range resources {
		raw, _ := r.(map[string]any)["rawItems"].([]any)
		for _, it := range raw {
			obj, _ := it.(map[string]any)
			u := unstructured.Unstructured{Object: obj}
			if u.GetKind() == "" || u.GetName() == "" {
				continue
			}
			out = append(out, replicaItem{gvk: u.GroupVersionKind(), name: u.GetName()})
		}
	}
	return out
}

// Missing names the copies not yet in the Workspace's live Namespaces, as
// "<namespace>: <Kind>/<name>, …", and when to look again; empty when every
// Namespace has them all. A Namespace being deleted is skipped: Capsule does
// not copy into it.
func (r *Replicas) Missing(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, rep *unstructured.Unstructured) (string, time.Duration, error) {
	missing, err := r.missing(ctx, c, ws, rep)
	if err != nil {
		return "", 0, err
	}
	if missing == "" {
		r.mu.Lock()
		delete(r.waiting, ws.Name)
		delete(r.nudged, ws.Name)
		r.mu.Unlock()
		return "", 0, nil
	}
	t := now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiting == nil {
		r.waiting = map[string]time.Time{}
	}
	since, seen := r.waiting[ws.Name]
	if !seen {
		since = t
		r.waiting[ws.Name] = t
	}
	if t.Sub(since) < replicaSoonFor {
		return missing, replicaSoon, nil
	}
	return missing, replicaRetry, nil
}

func (r *Replicas) missing(ctx context.Context, c client.Client, ws *v1.PlatformWorkspace, rep *unstructured.Unstructured) (string, error) {
	want := items(rep)
	if len(want) == 0 {
		return "", nil
	}
	names := make([]string, len(want))
	for i, it := range want {
		names[i] = it.gvk.Kind + "/" + it.name
	}
	slices.Sort(names)
	set := strings.Join(names, ",")

	namespaces, err := TenantNamespaces(ctx, c, ws)
	if err != nil {
		return "", err
	}
	// Only one pass of a Workspace runs at a time (controller-runtime), so
	// its entry is read here and replaced at the end, without the Namespaces
	// gone or being deleted since.
	r.mu.Lock()
	seen := r.complete[ws.Name]
	r.mu.Unlock()
	done := map[string]bool{}
	var missing []string
	for _, ns := range namespaces {
		if ns.DeletionTimestamp != nil {
			continue
		}
		key := string(ns.UID) + "|" + set
		if seen[key] {
			done[key] = true
			continue
		}
		var absent []string
		for _, it := range want {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(it.gvk)
			switch err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: it.name}, obj); {
			case apierrors.IsNotFound(err):
				absent = append(absent, it.gvk.Kind+"/"+it.name)
			case err != nil:
				return "", err
			}
		}
		if len(absent) > 0 {
			missing = append(missing, fmt.Sprintf("%s: %s", ns.Name, strings.Join(absent, ", ")))
			continue
		}
		done[key] = true
	}
	r.mu.Lock()
	if r.complete == nil {
		r.complete = map[string]map[string]bool{}
	}
	r.complete[ws.Name] = done
	r.mu.Unlock()
	slices.Sort(missing)
	return strings.Join(missing, "; "), nil
}
