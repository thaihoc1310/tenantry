// Command manager runs the Workspace Operator of one cluster.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	tenantryv1alpha1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/controller"
	"github.com/thaihoc1310/tenantry/operator/internal/metrics"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	tenantrywebhook "github.com/thaihoc1310/tenantry/operator/internal/webhook"
)

func main() {
	var metricsAddr, probeAddr, serviceAccount, kubeContext, webhookCertDir string
	// Outside the cluster (make run-operator): which kubeconfig context.
	flag.StringVar(&kubeContext, "context", "", "kubeconfig context, when running outside the cluster")
	var blockedAfter, resync time.Duration
	var workers, burst, webhookPort int
	var qps float64
	flag.IntVar(&workers, "workspace-workers", 4, "Workspaces reconciled at once")
	flag.Float64Var(&qps, "kube-api-qps", 50, "requests per second to the API server")
	flag.IntVar(&burst, "kube-api-burst", 100, "burst of requests to the API server above --kube-api-qps")
	// Every Workspace is reconciled again this often, so drift that no watch
	// reports is restored too (IMPLEMENTATION-PLAN M7, decision 8). Only the
	// controllers' own objects come back: the resyncs of what they watch
	// besides are filtered out.
	flag.DurationVar(&resync, "resync", 5*time.Minute, "how often every Workspace is reconciled again")
	// Metrics over HTTPS; a scraper needs a token allowed to get /metrics
	// (ClusterRole tenantry-operator-metrics-reader of the chart).
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "address of the HTTPS metrics endpoint, 0 to disable")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	flag.StringVar(&serviceAccount, "service-account", "",
		"the operator's own username, system:serviceaccount:<namespace>:<name>")
	flag.String("allowed-registries", "docker.io,ghcr.io,quay.io,registry.k8s.io", "deprecated compatibility flag (ignored)")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "port of the admission webhook server, 0 to disable")
	flag.StringVar(&webhookCertDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs",
		"directory holding the admission webhook TLS certificate and key")
	flag.DurationVar(&blockedAfter, "blocked-after", 10*time.Minute,
		"how long a delete waits for Namespaces before it reports BlockedByFinalizer")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")
	if !strings.HasPrefix(serviceAccount, "system:serviceaccount:") {
		log.Info("--service-account must be system:serviceaccount:<namespace>:<name>")
		os.Exit(2)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(tenantryv1alpha1.AddToScheme(scheme))

	// One replica, no leader election: every write is a server-side apply
	// or an idempotent patch, so the overlap of a rollout is harmless and
	// the operator needs no Lease rights.
	cfg, err := config.GetConfigWithContext(kubeContext)
	if err != nil {
		log.Error(err, "loading the kubeconfig")
		os.Exit(1)
	}
	ipamBlocks := &unstructured.Unstructured{}
	ipamBlocks.SetGroupVersionKind(render.IPAMBlockGVK)
	cfg.QPS, cfg.Burst = float32(qps), burst
	managerOpts := ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr, SecureServing: true, FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress: probeAddr,
		Cache: cache.Options{SyncPeriod: &resync, ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: controller.ActivePodsCacheOptions(),
		}},
		// Calico's IPAMBlocks are not watched and are read live.
		Client: client.Options{Cache: &client.CacheOptions{Unstructured: true, DisableFor: []client.Object{ipamBlocks}}},
	}
	if webhookPort > 0 {
		managerOpts.WebhookServer = webhook.NewServer(webhook.Options{Port: webhookPort, CertDir: webhookCertDir})
	}
	mgr, err := ctrl.NewManager(cfg, managerOpts)
	if err != nil {
		log.Error(err, "creating the manager")
		os.Exit(1)
	}
	must := func(what string, err error) {
		if err != nil {
			log.Error(err, what)
			os.Exit(1)
		}
	}
	ctx := ctrl.SetupSignalHandler()
	if webhookPort > 0 {
		quotaTracker, err := tenantrywebhook.RegisterWithManager(mgr, serviceAccount)
		must("registering the admission webhooks", err)
		must("setting up quota reservation confirmation", confirmQuotaReservations(ctx, mgr.GetCache(), quotaTracker))
		must("adding the webhook readiness check", mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()))
	}
	metrics.Register(mgr.GetClient())
	must("setting up platformworkspace", (&controller.PlatformWorkspaceReconciler{
		Client:       mgr.GetClient(),
		Recorder:     mgr.GetEventRecorder("tenantry-operator"),
		BlockedAfter: blockedAfter,
		APIReader:    mgr.GetAPIReader(),
		Workers:      workers,
	}).SetupWithManager(mgr))
	must("setting up platformsharedpool", (&controller.PlatformSharedPoolReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	must("setting up platformnodegrant", (&controller.PlatformNodeGrantReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr))
	must("setting up platformnodeinventory", (&controller.PlatformNodeInventoryReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	must("adding the health check", mgr.AddHealthzCheck("healthz", healthz.Ping))
	must("adding the ready check", mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting")
	must("running the manager", mgr.Start(ctx))
}

func confirmQuotaReservations(ctx context.Context, c cache.Cache, tracker *tenantrywebhook.QuotaTracker) error {
	if _, err := c.GetInformer(ctx, &corev1.Namespace{}); err != nil {
		return fmt.Errorf("getting Namespace informer: %w", err)
	}
	for _, resource := range []struct {
		object  client.Object
		confirm func(workspace, namespace, name string)
	}{
		{&corev1.Pod{}, tracker.ConfirmPod},
		{&corev1.PersistentVolumeClaim{}, tracker.ConfirmPVC},
	} {
		informer, err := c.GetInformer(ctx, resource.object)
		if err != nil {
			return fmt.Errorf("getting %T informer: %w", resource.object, err)
		}
		_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				item, ok := obj.(client.Object)
				if !ok {
					return
				}
				namespace := &corev1.Namespace{}
				if err := c.Get(ctx, client.ObjectKey{Name: item.GetNamespace()}, namespace); err == nil {
					resource.confirm(namespace.Labels[tenantryv1alpha1.LabelWorkspace], item.GetNamespace(), item.GetName())
				}
			},
		})
		if err != nil {
			return fmt.Errorf("registering %T quota confirmation: %w", resource.object, err)
		}
	}
	return nil
}
