package webhook

import (
	"errors"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	// PathMutateNamespace is the HTTP path served by the Namespace CREATE mutating webhook.
	PathMutateNamespace = "/mutate-v1-namespace"
	// PathValidateNamespace is the HTTP path served by the Namespace CREATE/DELETE validating webhook.
	PathValidateNamespace = "/validate-v1-namespace"
	// PathValidateQuota is the HTTP path served by the shared Workspace quota validating webhook
	// (handling both Pod CREATE and PersistentVolumeClaim CREATE/UPDATE).
	PathValidateQuota = "/validate-v1-quota"
)

// RegisterWithManager registers the Tenantry native tenancy admission webhooks
// on mgr's webhook server using only the manager's cached client.
// The returned QuotaTracker can be wired to Pod/PVC informer Add handlers to
// immediately evict confirmed in-flight reservations.
func RegisterWithManager(mgr ctrl.Manager, operatorSA string) (*QuotaTracker, error) {
	if mgr == nil {
		return nil, errors.New("manager must not be nil")
	}

	c := mgr.GetClient()
	apiReader := mgr.GetAPIReader()
	scheme := mgr.GetScheme()
	srv := mgr.GetWebhookServer()

	quotaTracker := NewQuotaTracker(defaultQuotaTTL)
	nsTracker := NewNamespaceTracker(defaultNamespaceTTL)

	srv.Register(PathMutateNamespace, &admission.Webhook{
		Handler: NewNamespaceMutator(c, scheme, operatorSA, nsTracker),
	})
	srv.Register(PathValidateNamespace, &admission.Webhook{
		Handler: NewNamespaceValidator(c, scheme, operatorSA, nsTracker),
	})
	srv.Register(PathValidateQuota, &admission.Webhook{
		Handler: NewQuotaValidator(c, apiReader, scheme, quotaTracker),
	})

	return quotaTracker, nil
}
