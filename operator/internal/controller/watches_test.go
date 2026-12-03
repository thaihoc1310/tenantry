package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

func TestNodeChanged(t *testing.T) {
	base := func() *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n", ResourceVersion: "1", Labels: map[string]string{"tenantry.io/compute-pool": "p"}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.Unix(1, 0)},
			}},
		}
	}
	cases := map[string]struct {
		change func(*corev1.Node)
		want   bool
	}{
		"resync": {func(*corev1.Node) {}, false},
		"status report": {func(n *corev1.Node) {
			n.ResourceVersion = "2"
			n.Status.Conditions[0].LastHeartbeatTime = metav1.Unix(2, 0)
		}, false},
		"label":     {func(n *corev1.Node) { n.Labels["tenantry.io/compute-pool"] = "q" }, true},
		"not ready": {func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }, true},
		"cordoned":  {func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		"tainted":   {func(n *corev1.Node) { n.Spec.Taints = []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}} }, true},
	}
	for name, c := range cases {
		n := base()
		c.change(n)
		if got := nodeChanged.Update(event.UpdateEvent{ObjectOld: base(), ObjectNew: n}); got != c.want {
			t.Errorf("%s: nodeChanged = %v, want %v", name, got, c.want)
		}
	}
}

// What the other watches pass: a resync (same resourceVersion) no, any
// write yes.
func TestResyncFiltered(t *testing.T) {
	old := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", ResourceVersion: "1"}}
	written := old.DeepCopy()
	written.ResourceVersion = "2"
	changed := predicate.ResourceVersionChangedPredicate{}
	if changed.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: old.DeepCopy()}) {
		t.Error("a resync passes")
	}
	if !changed.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: written}) {
		t.Error("a write does not pass")
	}
}
