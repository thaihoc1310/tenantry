package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// TestQuiet uses errors from the API server itself, so that the names a
// NotFound carries are the real ones.
func TestQuiet(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "quiet-gone"}}

	// The reconciled object's own status write, after it was deleted.
	ws := &v1.PlatformWorkspace{ObjectMeta: metav1.ObjectMeta{Name: "quiet-gone"}}
	before := ws.DeepCopy()
	ws.Status.Phase = v1.PhaseReady
	ownGone := testClient.Status().Patch(ctx, ws, client.MergeFrom(before))

	// Another object of the same name, gone: still an error.
	otherGone := testClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "quiet-gone"}, &corev1.ConfigMap{})

	// A write with a stale resourceVersion.
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "quiet-conflict"}}
	if err := testClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	stale := cm.DeepCopy()
	cm.Data = map[string]string{"a": "1"}
	if err := testClient.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	stale.Data = map[string]string{"a": "2"}
	conflict := testClient.Update(ctx, stale)

	for name, c := range map[string]struct {
		err         error
		wantErr     bool
		wantRequeue bool
	}{
		"own object gone":   {ownGone, false, false},
		"other object gone": {otherGone, true, false},
		"conflict":          {conflict, false, true},
	} {
		if c.err == nil {
			t.Fatalf("%s: the API server returned no error", name)
		}
		q := quiet{reconcile.Func(func(context.Context, ctrl.Request) (ctrl.Result, error) {
			return ctrl.Result{}, c.err
		}), "platformworkspaces"}
		res, err := q.Reconcile(ctx, req)
		if (err != nil) != c.wantErr || res.Requeue != c.wantRequeue { //nolint:staticcheck // what quiet sets
			t.Errorf("%s (%v): got %+v, %v; want error %v, requeue %v", name, c.err, res, err, c.wantErr, c.wantRequeue)
		}
	}
}
