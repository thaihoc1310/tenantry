package main

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

func TestEdgeLeafUsesCRDDefaults(t *testing.T) {
	leaf := edgeLeaf("edge-00000")
	if leaf.GetNamespace() != "edge-00000" || leaf.GetName() != "edge-00000-n1" {
		t.Fatalf("leaf %s/%s, want edge-00000/edge-00000-n1", leaf.GetNamespace(), leaf.GetName())
	}
	inheritance, found, err := unstructured.NestedMap(leaf.Object, "spec", "workspace", "inheritance")
	if err != nil || !found || len(inheritance) != 0 {
		t.Fatalf("expected an empty inheritance map to activate CRD defaults, got %v, %v, %v", inheritance, found, err)
	}
	alloc, _, _ := unstructured.NestedMap(leaf.Object, "spec", "workspace", "resourceallocation")
	if !reflect.DeepEqual(alloc, edgeQuantity(1, 2)) {
		t.Fatalf("leaf allocation %v, want half the Workspace", alloc)
	}
}

func TestEdgeTenantOwnedByOrganization(t *testing.T) {
	tenant := edgeTenantObject("edge-00000", "org-bench-07")
	email, _, _ := unstructured.NestedString(tenant.Object, "spec", "contact", "email")
	if tenant.GetName() != "edge-00000" || email != "org-bench-07@example.invalid" {
		t.Fatalf("tenant %s owned by %s", tenant.GetName(), email)
	}
}

func TestEdgeCoreObjects(t *testing.T) {
	ws := &v1.PlatformWorkspace{}
	ws.Name, ws.Spec.Network = "edge-00000", &v1.Network{}
	core, child := edgeNamespaces(ws.Name)
	objs, err := edgeCoreObjects(ws, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 6 {
		t.Fatalf("got %d objects, want the LimitRange and five NetworkPolicies", len(objs))
	}
	same := false
	for _, o := range objs {
		if o.GetNamespace() != core {
			t.Fatalf("%s %s targets %s, want %s", o.GetKind(), o.GetName(), o.GetNamespace(), core)
		}
		if o.GetKind() == "LimitRange" && o.GetName() != render.LimitRangeName {
			t.Fatalf("LimitRange %s", o.GetName())
		}
		if o.GetName() != "tenant-allow-same-workspace" {
			continue
		}
		same = true
		for _, rule := range []struct{ direction, peerKey string }{{"ingress", "from"}, {"egress", "to"}} {
			rules, _, _ := unstructured.NestedSlice(o.Object, "spec", rule.direction)
			peer := rules[0].(map[string]any)[rule.peerKey].([]any)[0].(map[string]any)
			expressions, _, _ := unstructured.NestedSlice(peer, "namespaceSelector", "matchExpressions")
			want := []any{map[string]any{"key": "kubernetes.io/metadata.name", "operator": "In", "values": []any{core, child}}}
			if !reflect.DeepEqual(expressions, want) {
				t.Fatalf("unexpected %s selector %v", rule.direction, peer)
			}
		}
	}
	if !same {
		t.Fatal("missing same-Workspace NetworkPolicy")
	}
	objs, err = edgeCoreObjects(ws, false)
	if err != nil || len(objs) != 1 || objs[0].GetKind() != "LimitRange" {
		t.Fatalf("without -network: %v, %v", objs, err)
	}
}

func TestEdgeChildName(t *testing.T) {
	// alpha.5 GenerateChildName, checked against the 16/12 pilot's namespaces.
	if leaf := edgeChildName("edge-00000-5c3906e3", "edge-00000-n0"); leaf != "edge-00000-n0-960e088c" {
		t.Fatalf("unexpected leaf namespace %s", leaf)
	}
	core, child := edgeNamespaces("edge-00000")
	if core != "edge-00000" || child != edgeChildName("edge-00000", "edge-00000-n1") {
		t.Fatalf("namespaces %s, %s", core, child)
	}
}

func TestEdgeQuotaMatchesAppliedHardValues(t *testing.T) {
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	edge := edgeState{stores: map[schema.GroupVersionResource]cache.Store{edgeRQ: store}}
	q := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "sub-quota", "namespace": "leaf"},
		"spec":     map[string]any{"hard": edgeQuantity(1, 2)},
	}}
	if err := store.Add(q); err != nil {
		t.Fatal(err)
	}
	if edge.quotaMatches("leaf", "sub-quota", edgeQuantity(1, 2)) {
		t.Fatal("quota was counted ready before its hard values were observed in status")
	}
	q = q.DeepCopy()
	q.Object["status"] = map[string]any{"hard": map[string]any{"requests.cpu": "50m", "requests.memory": "67108864", "pods": "2"}}
	if err := store.Update(q); err != nil {
		t.Fatal(err)
	}
	if !edge.quotaMatches("leaf", "sub-quota", edgeQuantity(1, 2)) {
		t.Fatal("applied 50m CPU / 64Mi RAM / 2 pod quota should match")
	}
	if edge.quotaMatches("leaf", "sub-quota", edgeQuantity(1, 1)) {
		t.Fatal("half the quota must not match the whole Workspace")
	}
}
