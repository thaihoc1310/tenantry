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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// FieldManager of every server-side apply of the controller (IMPLEMENTATION-PLAN §4.2).
const FieldManager = "tenantry-workspace-controller"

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
	// ReasonCapsuleNotReady: Capsule reports one of its objects not Ready.
	ReasonCapsuleNotReady = "CapsuleNotReady"
	// ReasonNamespaceFailed: a Namespace could not be created or deleted.
	ReasonNamespaceFailed = "NamespaceFailed"
	// ReasonCordoned: the Workspace is cordoned, so Capsule refuses the
	// Namespace changes still pending.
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
// and obj is the live object (B5: six such applies a pass, each through
// Capsule's webhooks). Any write to the object, a spec that renders
// differently or a restart of the operator (nothing remembered) applies again.
// Whether obj merely contains what is wanted is not enough: a field the
// render no longer sends (additionalRoleBindings once the last binding goes)
// must be applied away.
func Apply(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	key := obj.GroupVersionKind().String() + "/" + obj.GetNamespace() + "/" + obj.GetName()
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
// the scheme knows the kind (Namespace, Ingress), so no second informer
// starts beside the typed one.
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
