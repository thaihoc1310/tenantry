// Command proxy runs tenantry-proxy, the minimal deny-by-default Kubernetes API
// reverse proxy for multi-tenant Workspace isolation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	tenantryv1alpha1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/proxy"
)

func main() {
	var (
		listenAddr    string
		probeUser     string
		tokenCacheTTL time.Duration
		qps           float64
		burst         int
	)
	flag.StringVar(&listenAddr, "listen-addr", ":9001", "address the HTTP proxy listens on")
	flag.StringVar(&probeUser, "probe-user", "system:serviceaccount:tenantry-operator:tenantry-proxy-probe",
		"optional ServiceAccount username allowed to list all PlatformWorkspace Namespaces for synthetic verification")
	flag.DurationVar(&tokenCacheTTL, "token-cache-ttl", proxy.DefaultTokenCacheTTL,
		"how long positive TokenReview results are cached in memory (0 disables caching)")
	flag.Float64Var(&qps, "kube-api-qps", 50, "requests per second for internal API server calls")
	flag.IntVar(&burst, "kube-api-burst", 100, "burst for internal API server calls")

	zapOpts := zap.Options{}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrl.Log.WithName("tenantry-proxy")

	// controller-runtime/pkg/client/config registers --kubeconfig on
	// flag.CommandLine during init() and honors --kubeconfig, KUBECONFIG,
	// in-cluster config, and ~/.kube/config.
	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Error(err, "loading kubeconfig")
		os.Exit(1)
	}
	cfg.QPS = float32(qps)
	cfg.Burst = burst

	upstreamURL, err := parseUpstreamURL(cfg.Host)
	if err != nil {
		log.Error(err, "parsing upstream API server URL", "host", cfg.Host)
		os.Exit(1)
	}

	// Build a dedicated transport for proxied client traffic using the proxy's
	// own ServiceAccount credentials (with automatic token rotation & TLS).
	proxyCfg := rest.CopyConfig(cfg)
	proxyCfg.QPS = -1 // do not client-side throttle forwarded user traffic
	proxyCfg.Burst = 0
	upstreamTransport, err := rest.TransportFor(proxyCfg)
	if err != nil {
		log.Error(err, "creating upstream transport")
		os.Exit(1)
	}

	authClient, err := authenticationv1client.NewForConfig(cfg)
	if err != nil {
		log.Error(err, "creating authentication client")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(tenantryv1alpha1.AddToScheme(scheme))

	informerCache, err := ctrlcache.New(cfg, ctrlcache.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "creating informer cache")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	index := proxy.NewIndex(probeUser)
	if err := index.AttachInformers(ctx, informerCache); err != nil {
		log.Error(err, "attaching informers")
		os.Exit(1)
	}

	cacheDone := make(chan error, 1)
	go func() {
		cacheDone <- informerCache.Start(ctx)
	}()

	go func() {
		if informerCache.WaitForCacheSync(ctx) {
			index.SetSynced(true)
			log.Info("informer caches synced; proxy is ready")
		}
	}()

	reviewer := &proxy.KubeTokenReviewer{Client: authClient.TokenReviews()}
	authenticator := proxy.NewAuthenticator(reviewer, tokenCacheTTL)
	handler := proxy.NewHandler(upstreamURL, upstreamTransport, index, authenticator, log)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Error(err, "binding listen address", "addr", listenAddr)
		stop()
		os.Exit(1)
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", ln.Addr().String(), "upstream", upstreamURL.String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	exitCode := 0
	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-serverErr:
		if err != nil {
			log.Error(err, "HTTP server failed")
			exitCode = 1
		}
	case err := <-cacheDone:
		if err != nil {
			log.Error(err, "informer cache stopped unexpectedly")
			exitCode = 1
		}
	}

	index.SetSynced(false)
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error(err, "graceful HTTP shutdown failed")
		exitCode = 1
	}

	if err := <-cacheDone; err != nil && !errors.Is(err, context.Canceled) {
		log.Error(err, "waiting for informer cache shutdown")
	}

	if exitCode != 0 {
		os.Exit(exitCode)
	}
	log.Info("stopped cleanly")
}

func parseUpstreamURL(host string) (*url.URL, error) {
	if host == "" {
		return nil, fmt.Errorf("empty kube-apiserver host")
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, err
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid kube-apiserver host %q", host)
	}
	return u, nil
}
