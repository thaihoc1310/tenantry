package subreconciler

import "testing"

func TestForgetApplied(t *testing.T) {
	applied.Lock()
	applied.m["a"] = appliedObject{workspaceID: "ws-1"}
	applied.m["b"] = appliedObject{workspaceID: "ws-2"}
	applied.Unlock()
	ForgetApplied("ws-1")
	applied.Lock()
	defer applied.Unlock()
	if _, ok := applied.m["a"]; ok {
		t.Error("ws-1's object is still remembered")
	}
	if _, ok := applied.m["b"]; !ok {
		t.Error("ws-2's object was forgotten")
	}
	delete(applied.m, "b")
}
