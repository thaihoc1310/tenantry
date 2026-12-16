package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// testPod is a Pod in ns with the status the scheduler (or the kubelet)
// would have written; envtest runs neither.
func testPod(t *testing.T, ns, name string, phase corev1.PodPhase, scheduled *corev1.PodCondition) *corev1.Pod {
	t.Helper()
	ctx := context.Background()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "docker.io/library/pause:3.10"}}},
	}
	if err := testClient.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Status.Phase = phase
	if scheduled != nil {
		p.Status.Conditions = []corev1.PodCondition{*scheduled}
	}
	if err := testClient.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func unschedulableSince(at time.Time, message string) *corev1.PodCondition {
	return &corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		Message: message, LastTransitionTime: metav1.NewTime(at),
	}
}

func namespaceUnschedulable(ws *v1.PlatformWorkspace) map[string]int32 {
	out := map[string]int32{}
	for _, ns := range ws.Status.Namespaces {
		out[ns.Name] = ns.UnschedulablePods
	}
	return out
}

// Pods the scheduler cannot place are counted per Namespace and in total,
// with the message of the one waiting the longest; a gated Pod or one
// starting its containers is not. Placed or deleted, they leave the count,
// and at 0 status.scheduling goes. The Workspace stays Ready throughout, and
// a pass with nothing changed writes nothing.
func TestWorkspaceScheduling(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	r := newWorkspaceReconciler()
	ws := newWorkspace("acme-sched")
	ws.Spec.Namespaces = []string{"frontend", "backend"}
	if err := testClient.Create(ctx, ws); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-sched")
	ws = getWorkspace(t, "acme-sched")
	if ws.Status.Phase != v1.PhaseReady || ws.Status.Scheduling != nil {
		t.Fatalf("before any Pod: phase %s, scheduling %+v", ws.Status.Phase, ws.Status.Scheduling)
	}
	conditionsBefore := ws.Status.Conditions

	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	oldest := testPod(t, "acme-sched-frontend", "web-0", corev1.PodPending, unschedulableSince(t0, "0/4 nodes are available: 2 Insufficient cpu."))
	second := testPod(t, "acme-sched-frontend", "web-1", corev1.PodPending, unschedulableSince(t0.Add(time.Minute), "0/4 nodes are available: 2 Insufficient memory."))
	other := testPod(t, "acme-sched-backend", "api-0", corev1.PodPending, unschedulableSince(t0.Add(2*time.Minute), "0/4 nodes are available: 2 Insufficient cpu."))
	testPod(t, "acme-sched-backend", "gated", corev1.PodPending, &corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonSchedulingGated,
	})
	testPod(t, "acme-sched-backend", "starting", corev1.PodPending, &corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
	})

	reconcileOnce(t, r, "acme-sched")
	ws = getWorkspace(t, "acme-sched")
	s := ws.Status.Scheduling
	if s == nil || s.UnschedulablePods != 3 {
		t.Fatalf("scheduling %+v, want 3 Pods", s)
	}
	if s.Message != "0/4 nodes are available: 2 Insufficient cpu." || s.Since == nil || !s.Since.Time.Equal(t0) {
		t.Errorf("message %q since %v, want web-0's, at %v", s.Message, s.Since, t0)
	}
	if got := namespaceUnschedulable(ws); got["acme-sched-frontend"] != 2 || got["acme-sched-backend"] != 1 {
		t.Errorf("per Namespace %v, want frontend 2 and backend 1", got)
	}
	if ws.Status.Phase != v1.PhaseReady {
		t.Errorf("phase %s with Pods unschedulable, want Ready", ws.Status.Phase)
	}
	for _, c := range conditionsBefore {
		if after := condition(ws, c.Type); after.Status != c.Status || after.Reason != c.Reason || !after.LastTransitionTime.Equal(&c.LastTransitionTime) {
			t.Errorf("condition %s changed: %+v → %+v", c.Type, c, after)
		}
	}

	// Nothing changed: nothing is written.
	rv := ws.ResourceVersion
	reconcileOnce(t, r, "acme-sched")
	if got := getWorkspace(t, "acme-sched").ResourceVersion; got != rv {
		t.Errorf("a pass with nothing changed wrote the status: resourceVersion %s → %s", rv, got)
	}

	// The oldest is placed: the next one's message and time.
	oldest.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
	if err := testClient.Status().Update(ctx, oldest); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "acme-sched")
	s = getWorkspace(t, "acme-sched").Status.Scheduling
	if s == nil || s.UnschedulablePods != 2 || s.Message != "0/4 nodes are available: 2 Insufficient memory." {
		t.Errorf("after web-0 is placed: %+v", s)
	}

	// The others are deleted: back to nothing.
	for _, p := range []*corev1.Pod{second, other} {
		if err := testClient.Delete(ctx, p, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
	}
	reconcileOnce(t, r, "acme-sched")
	ws = getWorkspace(t, "acme-sched")
	if ws.Status.Scheduling != nil {
		t.Errorf("after the rest are deleted: scheduling %+v, want nil", ws.Status.Scheduling)
	}
	for ns, n := range namespaceUnschedulable(ws) {
		if n != 0 {
			t.Errorf("%s still counts %d", ns, n)
		}
	}
	if ws.Status.Phase != v1.PhaseReady {
		t.Errorf("phase %s, want Ready", ws.Status.Phase)
	}
}

// Only events that can change status.usage or status.scheduling wake the Workspace.
func TestPodChanged(t *testing.T) {
	pending := func(c *corev1.PodCondition) *corev1.Pod {
		p := &corev1.Pod{
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		if c != nil {
			p.Status.Conditions = []corev1.PodCondition{*c}
		}
		return p
	}
	stuck := pending(unschedulableSince(time.Now(), "0/4 nodes are available: 2 Insufficient cpu."))
	stuckOther := pending(unschedulableSince(time.Now(), "0/4 nodes are available: 2 Insufficient memory."))
	fresh := pending(nil)
	placed := pending(&corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue})
	running := placed.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	resized := running.DeepCopy()
	resized.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("200m")
	succeeded := running.DeepCopy()
	succeeded.Status.Phase = corev1.PodSucceeded
	deleting := stuck.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	for _, tc := range []struct {
		name      string
		got, want bool
	}{
		{"a new active Pod changes usage", podChanged.Create(event.CreateEvent{Object: fresh}), true},
		{"a new Succeeded Pod does not", podChanged.Create(event.CreateEvent{Object: succeeded}), false},
		{"a new unschedulable Pod", podChanged.Create(event.CreateEvent{Object: stuck}), true},
		{"becomes unschedulable", podChanged.Update(event.UpdateEvent{ObjectOld: fresh, ObjectNew: stuck}), true},
		{"its message changes", podChanged.Update(event.UpdateEvent{ObjectOld: stuck, ObjectNew: stuckOther}), true},
		{"unchanged", podChanged.Update(event.UpdateEvent{ObjectOld: stuck, ObjectNew: stuck.DeepCopy()}), false},
		{"placed", podChanged.Update(event.UpdateEvent{ObjectOld: stuck, ObjectNew: placed}), true},
		{"placed Pod starts (usage & scheduling unchanged)", podChanged.Update(event.UpdateEvent{ObjectOld: placed, ObjectNew: running}), false},
		{"in-place resize changes usage", podChanged.Update(event.UpdateEvent{ObjectOld: running, ObjectNew: resized}), true},
		{"transitions to Succeeded", podChanged.Update(event.UpdateEvent{ObjectOld: running, ObjectNew: succeeded}), true},
		{"being deleted", podChanged.Update(event.UpdateEvent{ObjectOld: stuck, ObjectNew: deleting}), true},
		{"an active Pod goes", podChanged.Delete(event.DeleteEvent{Object: running}), true},
		{"a terminal Pod goes", podChanged.Delete(event.DeleteEvent{Object: succeeded}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestPVCChanged(t *testing.T) {
	base := func(size string, phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: phase},
		}
	}
	bound := base("10Gi", corev1.ClaimBound)
	grown := base("20Gi", corev1.ClaimBound)
	lost := base("10Gi", corev1.ClaimLost)
	deleting := bound.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	for _, tc := range []struct {
		name      string
		got, want bool
	}{
		{"create active PVC", pvcChanged.Create(event.CreateEvent{Object: bound}), true},
		{"create Lost PVC", pvcChanged.Create(event.CreateEvent{Object: lost}), false},
		{"unchanged update", pvcChanged.Update(event.UpdateEvent{ObjectOld: bound, ObjectNew: bound.DeepCopy()}), false},
		{"storage expanded", pvcChanged.Update(event.UpdateEvent{ObjectOld: bound, ObjectNew: grown}), true},
		{"becomes Lost", pvcChanged.Update(event.UpdateEvent{ObjectOld: bound, ObjectNew: lost}), true},
		{"deletionTimestamp set", pvcChanged.Update(event.UpdateEvent{ObjectOld: bound, ObjectNew: deleting}), true},
		{"delete active PVC", pvcChanged.Delete(event.DeleteEvent{Object: bound}), true},
		{"delete Lost PVC", pvcChanged.Delete(event.DeleteEvent{Object: lost}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestActivePodsCacheOptionsTransform(t *testing.T) {
	opts := ActivePodsCacheOptions()
	if opts.Field == nil || opts.Field.String() != "status.phase!=Succeeded,status.phase!=Failed" {
		t.Fatalf("Field selector = %v, want status.phase!=Succeeded,status.phase!=Failed", opts.Field)
	}
	if opts.Transform == nil {
		t.Fatal("Transform is nil")
	}

	always := corev1.ContainerRestartPolicyAlways
	full := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-0", Namespace: "acme-app", Labels: map[string]string{"app": "web"},
			Annotations:   map[string]string{corev1.LastAppliedConfigAnnotation: "{huge}", "keep": "yes"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
		},
		Spec: corev1.PodSpec{
			NodeName: "worker-1",
			Volumes:  []corev1.Volume{{Name: "big-vol"}},
			Resources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("600m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
			Overhead: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("25m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			InitContainers: []corev1.Container{{
				Name: "sidecar", Image: "proxy:1", Env: []corev1.EnvVar{{Name: "SECRET", Value: "big"}},
				RestartPolicy: &always,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
				},
			}},
			Containers: []corev1.Container{{
				Name: "app", Image: "nginx:1.27", Env: []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.240.0.5",
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
			}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true}},
		},
	}

	got, err := opts.Transform(full)
	if err != nil {
		t.Fatalf("Transform: %v", err)
	}
	p := got.(*corev1.Pod)
	if p.Name != "web-0" || p.Namespace != "acme-app" || p.Labels["app"] != "web" || p.Annotations["keep"] != "yes" {
		t.Errorf("metadata lost: %+v", p.ObjectMeta)
	}
	if len(p.ManagedFields) != 0 || p.Annotations[corev1.LastAppliedConfigAnnotation] != "" {
		t.Errorf("heavy metadata not stripped: managedFields=%v annotations=%v", p.ManagedFields, p.Annotations)
	}
	if p.Spec.NodeName != "worker-1" || len(p.Spec.Volumes) != 0 {
		t.Errorf("spec trim wrong: nodeName=%q volumes=%v", p.Spec.NodeName, p.Spec.Volumes)
	}
	if len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Image != "" || len(p.Spec.Containers[0].Env) != 0 {
		t.Errorf("container heavy fields not stripped: %+v", p.Spec.Containers)
	}
	if q := p.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]; q.String() != "250m" {
		t.Errorf("container resources lost: %+v", p.Spec.Containers[0].Resources)
	}
	if len(p.Spec.InitContainers) != 1 || p.Spec.InitContainers[0].RestartPolicy == nil || *p.Spec.InitContainers[0].RestartPolicy != always {
		t.Errorf("initContainer metadata/restartPolicy lost: %+v", p.Spec.InitContainers)
	}
	usage := podUsage(p)
	for key, want := range map[string]string{
		"requests.cpu": "625m", "limits.cpu": "1025m",
		"requests.memory": "160Mi", "limits.memory": "288Mi",
	} {
		if got := usage[key]; got.Cmp(resource.MustParse(want)) != 0 {
			t.Errorf("cached pod usage %s = %s, want %s", key, got.String(), want)
		}
	}
	if p.Status.Phase != corev1.PodRunning || len(p.Status.Conditions) != 1 || p.Status.PodIP != "" || len(p.Status.ContainerStatuses) != 0 {
		t.Errorf("status trim wrong: %+v", p.Status)
	}
}

// The manager's cache holds active (non-Succeeded, non-Failed) Pods and drops
// terminal Pods once they finish.
func TestActivePodsCache(t *testing.T) {
	needEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := cache.New(testCfg, cache.Options{Scheme: testScheme, ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: ActivePodsCacheOptions()}})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = c.Start(ctx) }()
	if !c.WaitForCacheSync(ctx) {
		t.Fatal("cache did not sync")
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "active-cache"}}
	if err := testClient.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	testPod(t, ns.Name, "waiting", corev1.PodPending, unschedulableSince(time.Now(), "no room"))
	running := testPod(t, ns.Name, "running", corev1.PodRunning, nil)
	testPod(t, ns.Name, "done", corev1.PodSucceeded, nil)
	testPod(t, ns.Name, "failed", corev1.PodFailed, nil)
	cached := func() map[string]bool {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(ns.Name)); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, p := range pods.Items {
			out[p.Name] = true
		}
		return out
	}
	waitUntil := func(what string, ok func(map[string]bool) bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			got := cached()
			if ok(got) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: cache holds %v", what, got)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitUntil("active Pods in, terminal Pods out", func(m map[string]bool) bool {
		return m["waiting"] && m["running"] && !m["done"] && !m["failed"] && len(m) == 2
	})
	running.Status.Phase = corev1.PodSucceeded
	if err := testClient.Status().Update(ctx, running); err != nil {
		t.Fatal(err)
	}
	waitUntil("a Pod becoming Succeeded leaves the cache", func(m map[string]bool) bool {
		return m["waiting"] && !m["running"] && len(m) == 1
	})
}
