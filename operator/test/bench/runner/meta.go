package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// commit is the runner's own commit, set at build time:
// go build -ldflags "-X main.commit=$(git rev-parse --short HEAD)". The
// toolchain's VCS stamp, when present, is the fallback.
var commit string

// meta is meta.json: what was run, on what, and when (unix ms, runner clock).
// Written at the start and again at the end.
type meta struct {
	Exp           string  `json:"exp"`
	Config        string  `json:"config"`
	Rep           int     `json:"rep"`
	Mode          string  `json:"mode"`
	N             int     `json:"n"`
	Start         int     `json:"start"`
	Rate          float64 `json:"rate"`
	Hold          string  `json:"hold"`
	Namespaces    int     `json:"namespaces"`
	Network       bool    `json:"network"`
	NoReplication bool    `json:"no_replication"`
	Delete        bool    `json:"delete"`
	DeleteRate    float64 `json:"delete_rate,omitempty"`
	ProbeRate     float64 `json:"probe_rate"`
	Prefix        string  `json:"prefix"`
	Org           string  `json:"org"`
	Orgs          int     `json:"orgs"`
	Seed          int64   `json:"seed"`
	Pool          string  `json:"pool,omitempty"`
	Node          string  `json:"node,omitempty"`
	Grant         string  `json:"grant,omitempty"`

	TStart int64 `json:"t_start"`
	TEnd   int64 `json:"t_end"`

	OperatorTag  string `json:"operator_tag"`
	RunnerCommit string `json:"runner_commit"`
	// Capsule is capsule-config.sh's file as it is; CapsuleLive what the
	// running Capsule Deployment was started with.
	Capsule        json.RawMessage   `json:"capsule"`
	CapsuleLive    map[string]string `json:"capsule_live"`
	ClusterResetAt string            `json:"cluster_reset_at,omitempty"`
	Versions       map[string]string `json:"versions"`
	Args           []string          `json:"args"`
	// NsRetryPolicy (capsule mode): what the runner retries, and why.
	NsRetryPolicy string `json:"ns_retry_policy,omitempty"`

	Result    *result        `json:"result,omitempty"`
	Leftovers map[string]int `json:"leftovers,omitempty"`
}

type result struct {
	Ready       int  `json:"ready"`
	Failed      int  `json:"failed"`
	NotUsable   int  `json:"not_usable"`
	Gone        int  `json:"gone"`
	Races       int  `json:"races"`
	TimedOut    bool `json:"timed_out"`
	Interrupted bool `json:"interrupted"`
}

func newMeta(o options, exp, config string, rep int, probeRate float64) *meta {
	m := &meta{
		Exp: exp, Config: config, Rep: rep, Mode: o.mode, N: o.n, Start: o.start, Rate: o.rate, Namespaces: o.k,
		Network: o.network, NoReplication: o.noReplication, Delete: o.del, ProbeRate: probeRate, Prefix: o.prefix, Org: o.org, Orgs: o.orgs, Seed: o.seed,
		TStart: time.Now().UnixMilli(), Args: os.Args, Capsule: json.RawMessage("null"),
		Versions: map[string]string{}, CapsuleLive: map[string]string{},
	}
	if o.del {
		m.DeleteRate = o.deleteRate
	}
	if o.isCapsule() {
		m.NsRetryPolicy = nsRetryPolicy
	}
	if o.holdEvery > 0 {
		m.Hold = strconv.Itoa(o.holdEvery) + "," + strconv.FormatFloat(o.holdFor.Seconds(), 'f', -1, 64)
	}
	if o.mode == "dedicated" {
		m.Node, m.Grant = o.node, o.grant
	} else {
		m.Pool = o.pool
	}
	m.RunnerCommit = commit
	if info, ok := debug.ReadBuildInfo(); ok && commit == "" {
		var rev, dirty string
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision":
				rev = s.Value
			case s.Key == "vcs.modified" && s.Value == "true":
				dirty = "-dirty"
			}
		}
		m.RunnerCommit = rev + dirty
	}
	return m
}

// readFiles takes in capsule-config.sh's and reset.sh's records, when present.
func (m *meta) readFiles(capsuleFile, resetFile string) {
	if b, err := os.ReadFile(capsuleFile); err == nil && json.Valid(b) {
		m.Capsule = json.RawMessage(strings.TrimSpace(string(b)))
		if m.Config == "" {
			var c struct {
				Config string `json:"capsule_config"`
			}
			_ = json.Unmarshal(b, &c)
			m.Config = c.Config
		}
	} else {
		log.Printf("no Capsule configuration record (%s): %v", capsuleFile, err)
	}
	if b, err := os.ReadFile(resetFile); err == nil {
		var r struct {
			ResetAt string `json:"reset_at"`
		}
		if json.Unmarshal(b, &r) == nil {
			m.ClusterResetAt = r.ResetAt
		}
	}
}

// readCluster records the versions running: Kubernetes, the image of every
// Deployment and DaemonSet, the operator's tag and Capsule's flags.
func (m *meta) readCluster(ctx context.Context, cs kubernetes.Interface) {
	if v, err := cs.Discovery().ServerVersion(); err == nil {
		m.Versions["kubernetes"] = v.GitVersion
	}
	images := func(key string, spec corev1.PodSpec) {
		var out []string
		for _, c := range spec.Containers {
			out = append(out, c.Image)
		}
		m.Versions[key] = strings.Join(out, " ")
	}
	if list, err := cs.AppsV1().Deployments("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, d := range list.Items {
			images(d.Namespace+"/"+d.Name, d.Spec.Template.Spec)
			m.fromDeployment(d)
		}
	}
	if list, err := cs.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, d := range list.Items {
			images(d.Namespace+"/"+d.Name, d.Spec.Template.Spec)
		}
	}
}

func (m *meta) fromDeployment(d appsv1.Deployment) {
	if len(d.Spec.Template.Spec.Containers) == 0 {
		return
	}
	c := d.Spec.Template.Spec.Containers[0]
	switch {
	case d.Namespace == "tenantry-operator" && d.Name == "tenantry-operator":
		if _, tag, ok := strings.Cut(c.Image, ":"); ok {
			m.OperatorTag = tag
		}
	case d.Namespace == "capsule-system" && d.Name == "capsule-controller-manager":
		for _, a := range c.Args {
			for _, flag := range []string{"workers", "client-connection-qps", "client-connection-burst"} {
				if v, ok := strings.CutPrefix(a, "--"+flag+"="); ok {
					m.CapsuleLive[flag] = v
				}
			}
		}
	}
}

func (m *meta) finish(r *runner, timedOut, interrupted bool) {
	m.TEnd = time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	res := &result{Ready: int(r.readyN.Load()), Failed: int(r.failedN.Load()), Gone: int(r.goneN.Load()),
		Races: r.races, TimedOut: timedOut, Interrupted: interrupted}
	res.NotUsable = len(r.ordered) - res.Ready - res.Failed
	m.Result = res
}

func (m *meta) save(dir string) {
	if err := writeJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		log.Print(err)
	}
}
