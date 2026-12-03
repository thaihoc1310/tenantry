// Command manager runs the Workspace Operator of one cluster.
package main

import (
	"flag"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	tenantryv1alpha1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/controller"
	"github.com/thaihoc1310/tenantry/operator/internal/metrics"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

func main() {
	var metricsAddr, probeAddr, serviceAccount, registries, kubeContext, proxyURL, proxyProbe string
	// Outside the cluster (make run-operator): which kubeconfig context.
	flag.StringVar(&kubeContext, "context", "", "kubeconfig context, when running outside the cluster")
	var blockedAfter, resync time.Duration
	var workers, burst int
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
		"the operator's own username, system:serviceaccount:<namespace>:<name>: made an owner of every Tenant")
	flag.StringVar(&registries, "allowed-registries", "docker.io,ghcr.io,quay.io,registry.k8s.io",
		"comma-separated registries tenants may pull images from")
	flag.DurationVar(&blockedAfter, "blocked-after", 10*time.Minute,
		"how long a delete waits for Namespaces before it reports BlockedByFinalizer")
	opts := zap.Options{}
	flag.StringVar(&proxyURL, "proxy-url", "http://capsule-proxy.capsule-system.svc:9001",
		"Capsule Proxy inside the cluster, for the proxyaccess probe; empty leaves proxyaccess out")
	flag.StringVar(&proxyProbe, "proxy-probe", "tenantry-proxy-probe",
		"ServiceAccount of the proxyaccess probe, in the operator's namespace; it must have no RBAC right")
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
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr, SecureServing: true, FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress: probeAddr,
		Cache: cache.Options{SyncPeriod: &resync, ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: controller.PendingPodsOnly,
		}},
		// Capsule's and Calico's objects are read as unstructured, from the
		// informers the Workspace controller's watches already keep, not from
		// the API server on every pass. Calico's IPAMBlocks are not watched:
		// read live.
		Client: client.Options{Cache: &client.CacheOptions{Unstructured: true, DisableFor: []client.Object{ipamBlocks}}},
	})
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
	metrics.Register(mgr.GetClient())
	must("setting up platformworkspace", (&controller.PlatformWorkspaceReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("tenantry-operator"),
		Render: render.Options{
			OperatorServiceAccount: serviceAccount,
			AllowedRegistries:      strings.Split(registries, ","),
		},
		BlockedAfter: blockedAfter,
		Proxy:        proxyProber(mgr.GetClient(), serviceAccount, proxyURL, proxyProbe),
		APIReader:    mgr.GetAPIReader(),
		// Live reads: the operator may only get LimitRanges and NetworkPolicies,
		// and a cached read would start an informer that can never sync.
		Replicas: &subreconciler.Replicas{Reader: mgr.GetAPIReader()},
		Workers:  workers,
	}).SetupWithManager(mgr))
	must("setting up platformsharedpool", (&controller.PlatformSharedPoolReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	must("setting up platformnodegrant", (&controller.PlatformNodeGrantReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr))
	must("setting up platformnodeinventory", (&controller.PlatformNodeInventoryReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	must("adding the health check", mgr.AddHealthzCheck("healthz", healthz.Ping))
	must("adding the ready check", mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting")
	must("running the manager", mgr.Start(ctrl.SetupSignalHandler()))
}

// proxyProber is the proxyaccess probe, a ServiceAccount next to the
// operator's own; nil when no proxy URL is given.
func proxyProber(c client.Client, operatorAccount, url, probe string) *subreconciler.ProxyProber {
	if url == "" {
		return nil
	}
	// system:serviceaccount:<namespace>:<name>, checked above.
	namespace := strings.Split(operatorAccount, ":")[2]
	return &subreconciler.ProxyProber{Client: c, URL: url, Namespace: namespace, Name: probe, HTTP: &http.Client{}}
}
