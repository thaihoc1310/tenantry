package controller

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// quiet keeps two ordinary outcomes out of controller-runtime's "Reconciler
// error" log. A write that lost a race with another writer (Conflict) is
// requeued with the same rate-limited backoff an error gets. The reconciled
// object found gone (NotFound naming it) ends the pass, as its delete
// already did. A NotFound of any other object stays an error.
type quiet struct {
	reconcile.Reconciler
	// resource is the reconciled kind's resource, as a NotFound names it.
	resource string
}

func (q quiet) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := q.Reconciler.Reconcile(ctx, req)
	switch {
	case apierrors.IsConflict(err):
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // the rate-limited requeue an error would get
	case isNotFoundOf(err, q.resource, req.Name):
		return ctrl.Result{}, nil
	}
	return res, err
}

func isNotFoundOf(err error, resource, name string) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	d := status.Status().Details
	return d != nil && d.Kind == resource && d.Name == name
}
