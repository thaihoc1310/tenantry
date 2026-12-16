package main

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"

	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

func TestQuotaShares(t *testing.T) {
	for key, q := range resources {
		sum := quotaShare(key, q, 0, 2)
		other := quotaShare(key, q, 1, 2)
		if sum.Cmp(other) != 0 {
			t.Errorf("%s is uneven: %s and %s", key, sum.String(), other.String())
		}
		sum.Add(other)
		if sum.Cmp(q) != 0 {
			t.Errorf("%s shares sum to %s, want %s", key, sum.String(), q.String())
		}
	}
	if got := quotaShare("pods", resource.MustParse("4"), 1, 3); got.Value() != 1 {
		t.Errorf("second namespace got %s pods, want 1", got.String())
	}
}

func TestCapsuleDefaultWorkload(t *testing.T) {
	ctx := context.Background()
	admin := fake.NewSimpleDynamicClient(runtime.NewScheme())
	owner := fake.NewSimpleDynamicClient(runtime.NewScheme())
	r := &runner{
		options: options{mode: "capsule-default", org: "org-bench", orgs: 30, k: 2, network: true, cidrBase: netip.MustParseAddr("10.64.0.0")},
		dyn:     admin,
		owners:  map[string]dynamic.Interface{"org-bench-02": owner},
	}
	it := newItem(31, "test-00031")
	if err := r.create(ctx, it); err != nil {
		t.Fatal(err)
	}
	tenant, err := admin.Resource(tenGVR).Get(ctx, it.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owners, _, err := unstructured.NestedSlice(tenant.Object, "spec", "owners")
	if err != nil || len(owners) != 1 || owners[0].(map[string]any)["name"] != "oidc:bench-02:group_owner" {
		t.Fatalf("unexpected owners: %v (%v)", owners, err)
	}
	pool, err := admin.Resource(poolGVR).Get(ctx, it.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(pool.Object, "spec", "cidr"); got != "10.64.7.192/26" {
		t.Fatalf("bad pool CIDR: %s", got)
	}
	bound := false
	rules, _, _ := unstructured.NestedSlice(tenant.Object, "spec", "rules")
	for _, raw := range rules {
		rule := raw.(map[string]any)
		if action, _, _ := unstructured.NestedString(rule, "enforce", "action"); action != "allow" {
			continue
		}
		metadata, _, _ := unstructured.NestedSlice(rule, "enforce", "metadata")
		for _, m := range metadata {
			// Capsule's managed-metadata rule: {"<key>": {"managed": "<value>"}}.
			if a, exists, _ := unstructured.NestedString(m.(map[string]any), "annotations", render.AnnotationIPv4Pools, "managed"); exists {
				bound = a == `["test-00031"]`
			}
		}
	}
	if !bound {
		t.Fatal("Capsule missing pool annotation")
	}
	rep, err := admin.Resource(gtrGVR).Get(ctx, it.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, exists, _ := unstructured.NestedFieldNoCopy(rep.Object, "spec", "resyncPeriod"); exists {
		t.Fatal("Capsule default workload overrides the CRD resyncPeriod")
	}
	hasNetworkPolicy := false
	for _, key := range replicated(rep) {
		hasNetworkPolicy = hasNetworkPolicy || strings.HasPrefix(key, "NetworkPolicy/")
	}
	if !hasNetworkPolicy {
		t.Fatal("Capsule default workload dropped replicated NetworkPolicies")
	}
	if len(owner.Actions()) != 2 {
		t.Fatalf("got %d namespace actions as owner, want 2", len(owner.Actions()))
	}
}
