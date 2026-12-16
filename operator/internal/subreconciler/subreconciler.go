// Package subreconciler holds the steps PlatformWorkspaceReconciler runs in
// order (IMPLEMENTATION-PLAN §4.1). Each step applies what render produced
// and reports one Condition; Wait asks the caller to look again soon.
package subreconciler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// FieldManager of every server-side apply of the controller (IMPLEMENTATION-PLAN §4.2).
const FieldManager = "tenantry-workspace-controller"

// maxNamespaceConcurrency bounds parallel per-Namespace applies within one Workspace.
const maxNamespaceConcurrency = 8

// Reasons of the conditions the steps report. A False condition with
// ReasonProgressing is a step still under way; any other False reason is a
// failure (architecture/04 §1.4 tells them apart for the phase).
const (
	ReasonReconciled  = "Reconciled"
	ReasonProgressing = "Progressing"
	// ReasonRejected: the API server or a webhook refused an object, so
	// trying again with the same spec cannot help.
	ReasonRejected    = "Rejected"
	ReasonApplyFailed = "ApplyFailed"
	// ReasonNamespaceFailed: a Namespace could not be created or deleted.
	ReasonNamespaceFailed = "NamespaceFailed"
	// ReasonCordoned: the Workspace is cordoned, so pending Namespace changes
	// are held until it is uncordoned.
	ReasonCordoned = "Cordoned"
)

type Result struct {
	Condition metav1.Condition
	Wait      bool
	// After asks for a slower look again than Wait, for a state that
	// changes on its own time and that no watch reports.
	After time.Duration
}

func ok(t string) Result {
	return Result{Condition: metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: ReasonReconciled}}
}

func waiting(t, msg string) Result {
	return Result{Wait: true, Condition: metav1.Condition{Type: t, Status: metav1.ConditionFalse, Reason: ReasonProgressing, Message: msg}}
}

func failed(t, reason, msg string) Result {
	return Result{Wait: true, Condition: metav1.Condition{Type: t, Status: metav1.ConditionFalse, Reason: reason, Message: msg}}
}

// failure turns an API error into the condition it deserves.
func failure(t string, err error) Result {
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) {
		return failed(t, ReasonRejected, err.Error())
	}
	return failed(t, ReasonApplyFailed, err.Error())
}

// Apply server-side applies obj, taking over fields someone else changed
// (drift is restored, PRODUCT-PLAN §14.4), and reads the result back into obj.
//
// An apply that would send what the last one sent, to an object nobody has
// written since (same resourceVersion), would change nothing: it is skipped
// and obj is the live object. Any write to the object, a spec that renders
// differently or a restart of the operator (nothing remembered) applies again.
func Apply(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	key := appliedKey(obj.GroupVersionKind(), obj.GetNamespace(), obj.GetName())
	applied.Lock()
	last, seen := applied.m[key]
	applied.Unlock()
	if seen && last.sum == sum {
		if live, err := readLive(ctx, c, obj); err == nil && live.GetResourceVersion() == last.rv {
			obj.Object = live.Object
			return nil
		}
	}
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.ForceOwnership, client.FieldOwner(FieldManager)); err != nil {
		return err
	}
	applied.Lock()
	applied.m[key] = appliedObject{sum: sum, rv: obj.GetResourceVersion(), workspaceID: obj.GetLabels()[v1.LabelWorkspaceID]}
	applied.Unlock()
	return nil
}

func appliedKey(gvk schema.GroupVersionKind, ns, name string) string {
	return gvk.String() + "/" + ns + "/" + name
}

func forgetAppliedObject(gvk schema.GroupVersionKind, ns, name string) {
	applied.Lock()
	delete(applied.m, appliedKey(gvk, ns, name))
	applied.Unlock()
}

// applied is what Apply last sent to each object, by GVK/namespace/name.
var applied = struct {
	sync.Mutex
	m map[string]appliedObject
}{m: map[string]appliedObject{}}

type appliedObject struct {
	sum         [sha256.Size]byte
	rv          string
	workspaceID string
}

// ForgetApplied drops what Apply remembers of a deleted Workspace's objects.
func ForgetApplied(workspaceID string) {
	applied.Lock()
	defer applied.Unlock()
	for k, o := range applied.m {
		if o.workspaceID == workspaceID {
			delete(applied.m, k)
		}
	}
}

// readLive reads obj's object as it is, from the manager's cache: typed when
// the scheme knows the kind (Namespace, Ingress, LimitRange, NetworkPolicy,
// RoleBinding), so no second informer starts beside the typed one.
func readLive(ctx context.Context, c client.Client, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	gvk := obj.GroupVersionKind()
	key := client.ObjectKeyFromObject(obj)
	typed, err := c.Scheme().New(gvk)
	if err != nil {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gvk)
		return live, c.Get(ctx, key, live)
	}
	o, ok := typed.(client.Object)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", gvk)
	}
	if err := c.Get(ctx, key, o); err != nil {
		return nil, err
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return nil, err
	}
	live := &unstructured.Unstructured{Object: m}
	live.SetGroupVersionKind(gvk)
	return live, nil
}

// forEachLiveNamespace runs fn concurrently for every non-terminating Namespace
// in namespaces, bounded by maxNamespaceConcurrency, cancelling on first error.
func forEachLiveNamespace(ctx context.Context, namespaces []corev1.Namespace, fn func(context.Context, string) error) error {
	var live []string
	for i := range namespaces {
		if namespaces[i].DeletionTimestamp == nil {
			live = append(live, namespaces[i].Name)
		}
	}
	if len(live) == 0 {
		return nil
	}
	if len(live) == 1 {
		return fn(ctx, live[0])
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, min(maxNamespaceConcurrency, len(live)))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, ns := range live {
		wg.Add(1)
		go func(ns string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if err := fn(ctx, ns); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
			}
		}(ns)
	}
	wg.Wait()
	return firstErr
}

// IsTransient tells a step's error worth returning to controller-runtime (it
// retries with backoff) from one that only fails the condition.
func IsTransient(err error) bool {
	var s apierrors.APIStatus
	if !errors.As(err, &s) {
		return true
	}
	return apierrors.IsConflict(err) || apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err)
}
