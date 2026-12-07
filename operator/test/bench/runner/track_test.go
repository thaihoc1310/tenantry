package main

import (
	"net/netip"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func cond(typ, status, reason string) any {
	return map[string]any{"type": typ, "status": status, "reason": reason}
}

// A condition's time is when it last became True, in the state it ends in:
// ProxyAccessReady True/NoNamespace early, then True/Reconciled, is stamped
// at the second; a flip True → False → True at the last True; unchanged
// updates do not move it.
func TestStampConditions(t *testing.T) {
	at, seen := map[string]time.Time{}, map[string]string{}
	t0 := time.Unix(1000, 0)
	tick := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	stampConditions(at, seen, []any{cond("ProxyAccessReady", "True", "NoNamespace"), cond("PolicyReady", "False", "Progressing")}, tick(0))
	stampConditions(at, seen, []any{cond("ProxyAccessReady", "True", "NoNamespace"), cond("PolicyReady", "True", "Reconciled")}, tick(1))
	stampConditions(at, seen, []any{cond("ProxyAccessReady", "True", "Reconciled"), cond("PolicyReady", "False", "Progressing")}, tick(2))
	stampConditions(at, seen, []any{cond("ProxyAccessReady", "True", "Reconciled"), cond("PolicyReady", "True", "Reconciled")}, tick(3))
	stampConditions(at, seen, []any{cond("ProxyAccessReady", "True", "Reconciled"), cond("PolicyReady", "True", "Reconciled")}, tick(4))
	if !at["ProxyAccessReady"].Equal(tick(2)) {
		t.Errorf("ProxyAccessReady at %v, want the True/Reconciled at %v", at["ProxyAccessReady"], tick(2))
	}
	if !at["PolicyReady"].Equal(tick(3)) {
		t.Errorf("PolicyReady at %v, want the last True at %v", at["PolicyReady"], tick(3))
	}
	stampConditions(at, seen, []any{cond("NetworkReady", "False", "Progressing")}, tick(5))
	if _, ok := at["NetworkReady"]; ok {
		t.Error("a False condition got a time")
	}
}

func TestInRace(t *testing.T) {
	gtr := func(ready string, messages ...string) *unstructured.Unstructured {
		var items []any
		for _, m := range messages {
			items = append(items, map[string]any{"status": map[string]any{"status": "False", "message": m}})
		}
		items = append(items, map[string]any{"status": map[string]any{"status": "True"}})
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"conditions":     []any{cond("Ready", ready, "Failed")},
			"processedItems": items,
		}}}
	}
	for _, tc := range []struct {
		name string
		u    *unstructured.Unstructured
		want bool
	}{
		{"Ready", gtr("True"), false},
		{"race: AlreadyExists", gtr("False", `limitranges "tenantry-defaults" already exists`), true},
		{"race: Conflict and terminating", gtr("False", "the object has been modified; please apply your changes", "because it is being terminated"), true},
		{"race: stale metadata patch", gtr("False", "applying managed metadata failed: the server rejected our request due to an error in our request"), true},
		{"a real failure among races", gtr("False", "already exists", "forbidden"), false},
		{"False without a failed item", gtr("False"), false},
	} {
		if got := inRace(tc.u); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBlock(t *testing.T) {
	for idx, want := range map[int]string{0: "10.64.0.0/26", 1: "10.64.0.64/26", 4: "10.64.1.0/26", 1023: "10.64.255.192/26", 1024: "10.65.0.0/26"} {
		if got := block(netip.MustParseAddr("10.64.0.0"), idx); got != want {
			t.Errorf("block %d: %s, want %s", idx, got, want)
		}
	}
}
