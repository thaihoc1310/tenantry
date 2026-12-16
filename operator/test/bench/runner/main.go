// Command runner drives the control-plane benchmarks: it creates tenants at
// a fixed arrival rate (open loop), watches them until they are usable, and
// writes one CSV row per tenant, while a probe times small apiserver calls
// at a steady rate for the whole run.
//
// Modes:
//
//	tenantry   a Shared PlatformWorkspace; usable = status.phase Ready
//	dedicated  a Dedicated PlatformWorkspace on a granted node; the runner
//	           creates the PlatformNodeGrant if missing and waits for it
//	           before the first tenant
//	capsule    what the operator writes for Capsule (Tenant, GlobalTenantResource,
//	           Namespaces), without the operator; usable as the operator
//	           judges it: Tenant Ready, the GlobalResourceQuota Ready with
//	           the Workspace's hard values, and every replicated object in
//	           every Namespace (-no-replication: no GlobalTenantResource,
//	           the Namespaces instead of the copies)
//	capsule-default  Capsule chart defaults, with Namespaces created as a tenant owner
//	edgenet          one EdgeNet Tenant per Workspace: its core Namespace and one SubNamespace,
//	                 ready when both carry the quota, the owner, the LimitRange and the NetworkPolicies
//	plain      Namespaces with a ResourceQuota, the LimitRange and the
//	           NetworkPolicies, written directly; usable = every create returned
//
// Latency is measured from the intended start (i/rate after t0), so a
// create that starts late because the runner itself fell behind still
// counts; send_lag_ms says by how much. A failed create is recorded, not
// retried.
//
// Output in -out: meta.json, items.csv, probe.csv, holds.csv (with -hold).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

type options struct {
	mode          string
	n, start, k   int
	orgs          int
	seed          int64
	rate          float64
	network       bool
	noReplication bool
	cidrBase      netip.Addr
	prefix        string
	org, pool     string
	node, grant   string
	opSA          string
	registries    []string
	holdEvery     int
	holdFor       time.Duration
	timeout       time.Duration
	del           bool
	deleteRate    float64
}

type runner struct {
	options
	dyn     dynamic.Interface            // the runner's own writes and watches
	dynAsOp dynamic.Interface            // capsule mode: Namespaces created as the operator
	owners  map[string]dynamic.Interface // capsule-default: one client per organization
	edge    *edgeState
	cs      kubernetes.Interface
	render  render.Options
	want    []string // Kind/name of every replicated object (capsule mode)

	mu      sync.Mutex
	items   map[string]*item
	byNS    map[string]*item
	ordered []*item
	races   int

	createdN atomic.Int64 // creates returned
	readyN   atomic.Int64
	failedN  atomic.Int64
	goneN    atomic.Int64
}

func main() {
	var o options
	kubeconfig := flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig")
	flag.StringVar(&o.mode, "mode", "tenantry", "tenantry | dedicated | capsule | capsule-default | plain | edgenet")
	flag.IntVar(&o.n, "n", 10, "tenants to create")
	flag.IntVar(&o.start, "start", 0, "index of the first tenant (to grow an existing population)")
	flag.Float64Var(&o.rate, "rate", 0.2, "arrivals (and, with -delete, deletions) per second")
	flag.Int64Var(&o.seed, "seed", 0, "random arrival schedule seed (0: fixed intervals)")
	flag.IntVar(&o.orgs, "orgs", 1, "organizations, assigned in round-robin order")
	flag.IntVar(&o.k, "namespaces", 2, "Namespaces per tenant")
	flag.BoolVar(&o.network, "network", true, "give each tenant a /26 and its NetworkPolicies")
	flag.BoolVar(&o.noReplication, "no-replication", false, "capsule mode: no GlobalTenantResource")
	cidrBase := flag.String("cidr-base", "10.64.0.0", "first address of the /26 blocks (a /10 holds 65536)")
	flag.StringVar(&o.prefix, "prefix", "bw", "name prefix")
	flag.StringVar(&o.org, "org", "org-bench", "organizationId of the Workspaces (and of the grant)")
	flag.StringVar(&o.pool, "pool", "shared-general", "shared pool of Shared Workspaces")
	flag.StringVar(&o.node, "node", "kwok-dedicated-0", "dedicated mode: the granted node")
	flag.StringVar(&o.grant, "grant", "", "dedicated mode: PlatformNodeGrant name (default bench-<node>)")
	flag.StringVar(&o.opSA, "operator-sa", "system:serviceaccount:tenantry-operator:tenantry-operator", "operator username")
	registries := flag.String("allowed-registries", "docker.io,ghcr.io,quay.io,registry.k8s.io", "capsule mode: the operator's --allowed-registries")
	hold := flag.String("hold", "", "M,S: hold before the first tenant and after every M, until every tenant created is usable, then S seconds more")
	flag.DurationVar(&o.timeout, "timeout", 2*time.Hour, "give up waiting for tenants (each hold, the end, the deletes) after this")
	flag.BoolVar(&o.del, "delete", false, "after the last hold, delete every tenant on an open schedule and time it")
	flag.Float64Var(&o.deleteRate, "delete-rate", 0, "deletions per second (default -rate)")
	probeRate := flag.Float64("probe-rate", 10, "probe calls per second (4 get, 4 list, 2 write in 10); 0: off")
	out := flag.String("out", "out", "output directory")
	exp := flag.String("exp", "", "meta.json: experiment, e.g. B1")
	config := flag.String("config", "", "meta.json: configuration label (default: capsule_config of -capsule-config-file)")
	rep := flag.Int("rep", 1, "meta.json: repetition")
	capsuleFile := flag.String("capsule-config-file", "/root/bench/capsule-config.json", "Capsule configuration written by capsule-config.sh")
	resetFile := flag.String("reset-file", "/root/bench/last-reset.json", "last cluster reset, written by reset.sh")
	flag.Parse()

	switch o.mode {
	case "tenantry", "dedicated", "capsule", "capsule-default", "plain", "edgenet":
	default:
		log.Fatalf("unknown mode %q", o.mode)
	}
	if o.rate <= 0 || math.IsNaN(o.rate) || math.IsInf(o.rate, 0) {
		log.Fatal("-rate must be > 0")
	}
	if o.orgs < 1 || o.k < 1 || o.n < 1 || o.start < 0 || o.timeout <= 0 {
		log.Fatal("-orgs, -namespaces, -n and -timeout must be positive and -start must be nonnegative")
	}
	if o.mode == "dedicated" && o.orgs != 1 {
		log.Fatal("dedicated mode uses a single grant and requires -orgs=1")
	}
	if o.noReplication && !o.isCapsule() {
		log.Fatal("-no-replication is for capsule mode")
	}
	if o.deleteRate <= 0 {
		o.deleteRate = o.rate
	}
	if o.grant == "" {
		o.grant = "bench-" + o.node
	}
	o.cidrBase = netip.MustParseAddr(*cidrBase)
	o.registries = strings.Split(*registries, ",")
	if *hold != "" {
		m, s, ok := strings.Cut(*hold, ",")
		every, err1 := strconv.Atoi(m)
		secs, err2 := strconv.ParseFloat(s, 64)
		if !ok || err1 != nil || err2 != nil || every <= 0 || secs < 0 {
			log.Fatalf("-hold %q: want M,S", *hold)
		}
		o.holdEvery, o.holdFor = every, time.Duration(secs*float64(time.Second))
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		log.Fatal(err)
	}
	cfg.QPS, cfg.Burst = 500, 1000 // the runner must never be the bottleneck
	r := &runner{
		options: o, items: map[string]*item{}, byNS: map[string]*item{},
		render: render.Options{OperatorServiceAccount: o.opSA, AllowedRegistries: o.registries},
	}
	r.dyn = dynamic.NewForConfigOrDie(cfg)
	r.cs = kubernetes.NewForConfigOrDie(cfg)
	asOp := rest.CopyConfig(cfg)
	asOp.Impersonate = rest.ImpersonationConfig{UserName: o.opSA}
	r.dynAsOp = dynamic.NewForConfigOrDie(asOp)
	// The probe has its own client: the runner's bursts must not queue it.
	probeCfg := rest.CopyConfig(cfg)
	probeCfg.QPS, probeCfg.Burst = 100, 200
	probeCS := kubernetes.NewForConfigOrDie(probeCfg)

	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	m := newMeta(o, *exp, *config, *rep, *probeRate)
	m.readFiles(*capsuleFile, *resetFile)
	m.readCluster(ctx, r.cs)
	m.save(*out)

	if o.mode == "dedicated" {
		if err := r.ensureGrant(ctx); err != nil {
			log.Fatal(err)
		}
	}
	r.build()
	if o.mode == "capsule-default" {
		r.owners = make(map[string]dynamic.Interface)
		for _, it := range r.ordered {
			org := r.orgFor(it.idx)
			if r.owners[org] == nil {
				asOwner := rest.CopyConfig(cfg)
				asOwner.Impersonate = rest.ImpersonationConfig{
					UserName: "bench-owner-" + org,
					Groups:   []string{"projectcapsule.dev", ownerGroup(org)},
				}
				r.owners[org] = dynamic.NewForConfigOrDie(asOwner)
			}
		}
	}
	if o.mode == "edgenet" {
		if err := r.setupEdge(ctx); err != nil {
			log.Fatal(err)
		}
	} else {
		r.watch(ctx)
	}

	probeDone := make(chan struct{})
	probeCtx, stopProbe := context.WithCancel(context.Background())
	if *probeRate > 0 {
		go r.probe(probeCtx, probeCS, *probeRate, filepath.Join(*out, "probe.csv"), probeDone)
	} else {
		close(probeDone)
	}

	var holds *holdLog
	if o.holdEvery > 0 {
		if holds, err = openHolds(filepath.Join(*out, "holds.csv")); err != nil {
			log.Fatal(err)
		}
	}
	itemsPath := filepath.Join(*out, "items.csv")

	var finishOnce sync.Once
	finish := func(timedOut, interrupted bool) {
		finishOnce.Do(func() {
			r.writeItems(itemsPath)
			if holds != nil {
				holds.close()
			}
			stopProbe()
			<-probeDone
			m.finish(r, timedOut, interrupted)
			if o.del {
				m.Leftovers = r.leftovers(context.Background())
			}
			m.save(*out)
		})
	}
	go func() {
		<-signals
		cancel()
		log.Print("interrupted: writing what there is")
		finish(false, true)
		os.Exit(130)
	}()

	timedOut := r.run(ctx, holds, itemsPath)
	if o.del && ctx.Err() == nil {
		if !r.deleteAll(ctx) {
			timedOut = true
		}
	}
	if ctx.Err() != nil {
		select {} // the signal goroutine writes and exits
	}
	finish(timedOut, false)
	log.Printf("ready %d, failed %d of %d; gone %d", r.readyN.Load(), r.failedN.Load(), len(r.ordered), r.goneN.Load())
	if timedOut {
		os.Exit(2)
	}
}

// run creates the tenants on the open schedule, holding with -hold, and
// reports whether a wait timed out.
func (r *runner) run(ctx context.Context, holds *holdLog, itemsPath string) (timedOut bool) {
	var wg sync.WaitGroup
	hold := func(n int) {
		reached := time.Now()
		wg.Wait()
		ok := r.waitDone(ctx, n)
		timedOut = timedOut || !ok
		drained := time.Now()
		log.Printf("hold at %d: drained in %s", n, drained.Sub(reached).Round(time.Millisecond))
		sleepCtx(ctx, r.holdFor)
		holds.add(n, reached, drained, time.Now(), !ok)
		r.writeItems(itemsPath)
	}
	if r.holdEvery > 0 {
		hold(0)
	}
	t0 := time.Now().Add(2 * time.Second)
	base := 0
	arrivals := rand.New(rand.NewPCG(uint64(r.seed), 0))
	var elapsed time.Duration
	for j, it := range r.ordered {
		if ctx.Err() != nil {
			return timedOut
		}
		if r.seed == 0 {
			elapsed = time.Duration(float64(j-base) / r.rate * float64(time.Second))
		} else if j > base {
			elapsed += time.Duration(arrivals.ExpFloat64() / r.rate * float64(time.Second))
		}
		r.mu.Lock()
		it.intended = t0.Add(elapsed)
		r.mu.Unlock()
		sleepCtx(ctx, time.Until(it.intended))
		wg.Add(1)
		go func(it *item) {
			defer wg.Done()
			r.mu.Lock()
			it.sent = time.Now()
			r.mu.Unlock()
			err := r.create(ctx, it)
			r.mu.Lock()
			now := time.Now()
			if it.ack.IsZero() {
				it.ack = now
				r.createdN.Add(1)
			}
			if err != nil {
				it.err = err.Error()
				r.markFailed(it)
			} else if r.mode == "plain" || r.mode == "edgenet" {
				r.markReady(it, now)
			}
			r.mu.Unlock()
		}(it)
		if r.holdEvery > 0 && (j+1)%r.holdEvery == 0 && j+1 < len(r.ordered) {
			hold(j + 1)
			// The schedule starts again after the hold: holding is not lag.
			t0, base = time.Now().Add(time.Second), j+1
			elapsed = 0
		}
	}
	wg.Wait()
	log.Printf("all %d creates returned; waiting for usable", len(r.ordered))
	if r.holdEvery > 0 {
		hold(len(r.ordered))
	} else {
		timedOut = !r.waitDone(ctx, len(r.ordered))
		sleepCtx(ctx, 3*time.Second) // let the probe see the settled state
	}
	r.writeItems(itemsPath)
	return timedOut
}

// waitDone waits until the first n tenants are usable or failed.
func (r *runner) waitDone(ctx context.Context, n int) bool {
	deadline := time.Now().Add(r.timeout)
	for r.readyN.Load()+r.failedN.Load() < int64(n) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			log.Printf("gave up waiting: %d usable, %d failed of %d", r.readyN.Load(), r.failedN.Load(), n)
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
	return true
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// build names the tenants of this run.
func (r *runner) build() {
	if r.isCapsule() && !r.noReplication {
		r.want = replicated(render.Replication(r.workspace(0, "probe")))
	}
	for i := r.start; i < r.start+r.n; i++ {
		it := newItem(i, fmt.Sprintf("%s-%05d", r.prefix, i))
		for j := range r.k {
			ns := fmt.Sprintf("%s-n%d", it.name, j)
			it.nss = append(it.nss, ns)
			r.byNS[ns] = it
		}
		r.items[it.name] = it
		r.ordered = append(r.ordered, it)
	}
}

// resources of every tenant: 100m CPU, 128 Mi, 4 Pods (PLAN §5, Ws(k)).
var resources = v1.ResourceList{
	"requests.cpu": resource.MustParse("100m"), "requests.memory": resource.MustParse("128Mi"), "pods": resource.MustParse("4"),
}

// workspace is the tenant's PlatformWorkspace: k Namespaces and, with
// network, a /26 of its own.
func (r *runner) workspace(idx int, name string) *v1.PlatformWorkspace {
	ws := &v1.PlatformWorkspace{}
	ws.Name = name
	org := r.orgFor(idx)
	ws.Spec = v1.PlatformWorkspaceSpec{
		OrganizationID: org, WorkspaceID: "ws-" + name, ClusterID: "cluster-a", DisplayName: name,
		NamespaceQuota: int32(r.k + 1), Resources: resources,
		Compute:        v1.Compute{Mode: v1.ComputeShared, SharedPoolID: r.pool},
		AccessBindings: []v1.AccessBinding{{GroupSubject: ownerGroup(org), Role: v1.RoleTenantOwner}},
	}
	if r.mode == "dedicated" {
		ws.Spec.Compute = v1.Compute{Mode: v1.ComputeDedicated, DedicatedNodeGrantID: r.grant, NodeName: r.node}
	}
	for j := range r.k {
		ws.Spec.Namespaces = append(ws.Spec.Namespaces, fmt.Sprintf("n%d", j))
	}
	if r.network {
		ws.Spec.Network = &v1.Network{AllocationRef: "netalloc-" + name, CIDR: block(r.cidrBase, idx)}
	}
	return ws
}

func (o options) isCapsule() bool { return o.mode == "capsule" || o.mode == "capsule-default" }

func (r *runner) orgFor(idx int) string {
	if r.orgs <= 1 {
		return r.org
	}
	return fmt.Sprintf("%s-%02d", r.org, idx%r.orgs+1)
}

func ownerGroup(org string) string { return "oidc:" + render.OrgULID(org) + ":group_owner" }

// block is the idx-th /26 from base.
func block(base netip.Addr, idx int) string {
	a := base.As4()
	v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	v += uint32(idx) * 64
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String() + "/26"
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
