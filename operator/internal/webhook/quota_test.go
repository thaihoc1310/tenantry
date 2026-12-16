package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatalf("add tenantry v1alpha1 to scheme: %v", err)
	}
	return s
}

func makeWorkspace(name string, resources v1.ResourceList) *v1.PlatformWorkspace {
	return &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PlatformWorkspaceSpec{
			OrganizationID: "org-01jabc",
			WorkspaceID:    "ws-" + name,
			ClusterID:      "cls-1",
			NamespaceQuota: 3,
			Resources:      resources,
			Compute:        v1.Compute{Mode: v1.ComputeShared, SharedPoolID: "general"},
		},
	}
}

func makeWorkspaceNS(name, wsName string) *corev1.Namespace {
	labels := map[string]string{}
	if wsName != "" {
		labels[v1.LabelWorkspace] = wsName
	}
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}
}

func makePod(ns, name, reqCPU, reqMem, limCPU, limMem string) *corev1.Pod {
	reqs := corev1.ResourceList{}
	lims := corev1.ResourceList{}
	if reqCPU != "" {
		reqs[corev1.ResourceCPU] = resource.MustParse(reqCPU)
	}
	if reqMem != "" {
		reqs[corev1.ResourceMemory] = resource.MustParse(reqMem)
	}
	if limCPU != "" {
		lims[corev1.ResourceCPU] = resource.MustParse(limCPU)
	}
	if limMem != "" {
		lims[corev1.ResourceMemory] = resource.MustParse(limMem)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "nginx:1.27",
				Resources: corev1.ResourceRequirements{
					Requests: reqs,
					Limits:   lims,
				},
			}},
		},
	}
}

func makePVC(ns, name, storage string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
	}
	if storage != "" {
		pvc.Spec.Resources.Requests = corev1.ResourceList{
			corev1.ResourceStorage: resource.MustParse(storage),
		}
	}
	return pvc
}

func podCreateReq(t *testing.T, pod *corev1.Pod, dryRun bool) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	var dr *bool
	if dryRun {
		b := true
		dr = &b
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("req-" + pod.Namespace + "-" + pod.Name),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Namespace: pod.Namespace,
			Name:      pod.Name,
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
			DryRun:    dr,
		},
	}
}

func pvcReq(t *testing.T, op admissionv1.Operation, pvc, oldPVC *corev1.PersistentVolumeClaim, dryRun bool) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pvc)
	if err != nil {
		t.Fatalf("marshal pvc: %v", err)
	}
	var oldRaw []byte
	if oldPVC != nil {
		oldRaw, err = json.Marshal(oldPVC)
		if err != nil {
			t.Fatalf("marshal old pvc: %v", err)
		}
	}
	var dr *bool
	if dryRun {
		b := true
		dr = &b
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("req-pvc-" + pvc.Namespace + "-" + pvc.Name),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"},
			Namespace: pvc.Namespace,
			Name:      pvc.Name,
			Operation: op,
			Object:    runtime.RawExtension{Raw: raw},
			OldObject: runtime.RawExtension{Raw: oldRaw},
			DryRun:    dr,
		},
	}
}

func TestQuotaValidator_SharedAcrossTwoNamespaces_T19(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-t19", v1.ResourceList{
		"requests.cpu":     resource.MustParse("1"),
		"requests.memory":  resource.MustParse("1Gi"),
		"limits.cpu":       resource.MustParse("2"),
		"limits.memory":    resource.MustParse("2Gi"),
		"pods":             resource.MustParse("5"),
		"requests.storage": resource.MustParse("2Gi"),
	})
	ns1 := makeWorkspaceNS("ws-t19-a", ws.Name)
	ns2 := makeWorkspaceNS("ws-t19-b", ws.Name)
	unlabeledNS := makeWorkspaceNS("kube-system", "")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns1, ns2, unlabeledNS).Build()
	tracker := NewQuotaTracker(defaultQuotaTTL)
	v := NewQuotaValidator(c, nil, scheme, tracker)
	ctx := context.Background()

	// Unlabeled namespace bypasses quota completely.
	resp := v.Handle(ctx, podCreateReq(t, makePod("kube-system", "big", "10", "10Gi", "10", "10Gi"), false))
	if !resp.Allowed {
		t.Fatalf("expected unlabeled namespace pod to be allowed, got denied: %v", resp.Result)
	}

	// T19: Pod requesting 2 CPU (> 1 CPU limit) denied with clear message.
	resp = v.Handle(ctx, podCreateReq(t, makePod("ws-t19-a", "too-big", "2", "256Mi", "2", "512Mi"), false))
	if resp.Allowed {
		t.Fatalf("expected 2 CPU pod to be denied when workspace limit is 1 CPU")
	}
	if resp.Result == nil || !strings.Contains(resp.Result.Message, "requests.cpu") {
		t.Fatalf("expected denial message to mention requests.cpu, got: %+v", resp.Result)
	}

	// Pod 1 in ns1: 600m CPU, 512Mi memory -> allowed.
	pod1 := makePod("ws-t19-a", "pod-1", "600m", "512Mi", "1", "1Gi")
	if resp := v.Handle(ctx, podCreateReq(t, pod1, false)); !resp.Allowed {
		t.Fatalf("expected pod-1 to be allowed, got: %+v", resp.Result)
	}
	// Simulate informer cache catching up with pod-1.
	if err := c.Create(ctx, pod1); err != nil {
		t.Fatalf("create pod-1 in fake cache: %v", err)
	}

	// Pod 2 in ns2: 500m CPU -> 600m + 500m = 1100m > 1 CPU -> denied across namespaces.
	pod2 := makePod("ws-t19-b", "pod-2", "500m", "256Mi", "500m", "512Mi")
	resp = v.Handle(ctx, podCreateReq(t, pod2, false))
	if resp.Allowed {
		t.Fatalf("expected cross-namespace pod-2 (500m on top of 600m) to be denied")
	}
	if !strings.Contains(resp.Result.Message, "requests.cpu") {
		t.Fatalf("expected requests.cpu in denial message, got: %s", resp.Result.Message)
	}

	// Pod 3 in ns2: 400m CPU -> 600m + 400m = 1000m <= 1 CPU -> allowed (also verifies pod-1 not double-counted!).
	pod3 := makePod("ws-t19-b", "pod-3", "400m", "512Mi", "1", "1Gi")
	if resp := v.Handle(ctx, podCreateReq(t, pod3, false)); !resp.Allowed {
		t.Fatalf("expected pod-3 (exact fit) to be allowed, got: %+v", resp.Result)
	}

	// T19: PVC requesting 5Gi (> 2Gi limit) denied.
	resp = v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-t19-a", "huge-pvc", "5Gi"), nil, false))
	if resp.Allowed {
		t.Fatalf("expected 5Gi PVC to be denied when workspace limit is 2Gi")
	}
	if resp.Result == nil || !strings.Contains(resp.Result.Message, "requests.storage") {
		t.Fatalf("expected denial message to mention requests.storage, got: %+v", resp.Result)
	}

	// PVC 1 in ns1: 1Gi -> allowed.
	pvc1 := makePVC("ws-t19-a", "pvc-1", "1Gi")
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, pvc1, nil, false)); !resp.Allowed {
		t.Fatalf("expected pvc-1 to be allowed, got: %+v", resp.Result)
	}
	if err := c.Create(ctx, pvc1); err != nil {
		t.Fatalf("create pvc-1 in fake cache: %v", err)
	}

	// PVC 2 in ns2: 1Gi -> 1Gi + 1Gi = 2Gi <= 2Gi -> allowed.
	pvc2 := makePVC("ws-t19-b", "pvc-2", "1Gi")
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, pvc2, nil, false)); !resp.Allowed {
		t.Fatalf("expected pvc-2 (exact fit) to be allowed, got: %+v", resp.Result)
	}

	// PVC 3 in ns2: 1Mi -> 2Gi + 1Mi > 2Gi -> denied (even while pvc-2 is still only inFlight).
	pvc3 := makePVC("ws-t19-b", "pvc-3", "1Mi")
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, pvc3, nil, false)); resp.Allowed {
		t.Fatalf("expected pvc-3 to be denied while pvc-2 is in-flight")
	}
}

func TestQuotaValidator_DryRunDoesNotLeakInFlight(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-dry", v1.ResourceList{
		"requests.cpu":     resource.MustParse("1"),
		"requests.storage": resource.MustParse("1Gi"),
	})
	ns := makeWorkspaceNS("ws-dry-a", ws.Name)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// DryRun over quota must still be denied.
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-dry-a", "p-over", "2", "128Mi", "2", "128Mi"), true)); resp.Allowed {
		t.Fatalf("expected DryRun over-quota pod to be denied")
	}

	// DryRun within quota must be allowed and NOT reserve capacity.
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-dry-a", "p-dry", "1", "128Mi", "1", "128Mi"), true)); !resp.Allowed {
		t.Fatalf("expected DryRun pod within quota to be allowed, got: %+v", resp.Result)
	}

	// Real Pod taking the full 1 CPU must still succeed because DryRun didn't reserve.
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-dry-a", "p-real", "1", "128Mi", "1", "128Mi"), false)); !resp.Allowed {
		t.Fatalf("expected real pod after DryRun to be allowed, got: %+v", resp.Result)
	}

	// Same for PVC DryRun.
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-dry-a", "v-dry", "1Gi"), nil, true)); !resp.Allowed {
		t.Fatalf("expected DryRun PVC to be allowed, got: %+v", resp.Result)
	}
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-dry-a", "v-real", "1Gi"), nil, false)); !resp.Allowed {
		t.Fatalf("expected real PVC after DryRun to be allowed, got: %+v", resp.Result)
	}
}

func TestQuotaValidator_TerminalPodsExcluded(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-term", v1.ResourceList{
		"requests.cpu": resource.MustParse("500m"),
		"pods":         resource.MustParse("1"),
	})
	ns := makeWorkspaceNS("ws-term-a", ws.Name)

	succeeded := makePod("ws-term-a", "done", "4", "4Gi", "4", "4Gi")
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := makePod("ws-term-a", "err", "4", "4Gi", "4", "4Gi")
	failed.Status.Phase = corev1.PodFailed

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns, succeeded, failed).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// Both cached pods are terminal, so a new 500m Pod fits cleanly.
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-term-a", "active", "500m", "128Mi", "500m", "128Mi"), false)); !resp.Allowed {
		t.Fatalf("expected pod to be allowed when only terminal pods exist, got: %+v", resp.Result)
	}
}

func TestQuotaValidator_PVCUpdateSemantics(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-pvc", v1.ResourceList{
		"requests.storage": resource.MustParse("3Gi"),
	})
	ns := makeWorkspaceNS("ws-pvc-a", ws.Name)
	existing := makePVC("ws-pvc-a", "data", "2Gi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns, existing).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// Shrinking PVC is allowed immediately.
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Update, makePVC("ws-pvc-a", "data", "1Gi"), existing, false)); !resp.Allowed {
		t.Fatalf("expected PVC shrink to be allowed, got: %+v", resp.Result)
	}

	// Unchanged PVC is allowed immediately.
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Update, makePVC("ws-pvc-a", "data", "2Gi"), existing, false)); !resp.Allowed {
		t.Fatalf("expected unchanged PVC update to be allowed, got: %+v", resp.Result)
	}

	// Expanding 2Gi -> 4Gi (+2Gi) exceeds 3Gi limit -> denied.
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Update, makePVC("ws-pvc-a", "data", "4Gi"), existing, false)); resp.Allowed {
		t.Fatalf("expected PVC expansion 2Gi->4Gi to be denied when limit is 3Gi")
	}

	// Expanding 2Gi -> 2500Mi (+500Mi) fits -> allowed and reserved in-flight.
	step1 := makePVC("ws-pvc-a", "data", "2500Mi")
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Update, step1, existing, false)); !resp.Allowed {
		t.Fatalf("expected PVC expansion 2Gi->2500Mi to be allowed, got: %+v", resp.Result)
	}

	// Before cache catches up, a new 1Gi PVC should be denied (2500Mi + 1Gi > 3Gi).
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-pvc-a", "other", "1Gi"), nil, false)); resp.Allowed {
		t.Fatalf("expected new 1Gi PVC to be denied while 2500Mi expansion is in-flight")
	}

	// A second expansion 2500Mi -> 3Gi (+572Mi) still fits (total = 3Gi <= 3Gi).
	step2 := makePVC("ws-pvc-a", "data", "3Gi")
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Update, step2, step1, false)); !resp.Allowed {
		t.Fatalf("expected second PVC expansion 2500Mi->3Gi to be allowed, got: %+v", resp.Result)
	}

	// Once cache catches up to 3Gi, the in-flight update entry is evicted without double-counting.
	updated := existing.DeepCopy()
	updated.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("3Gi")
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update pvc in fake cache: %v", err)
	}
	// Raise limit to 4Gi and verify a 1Gi PVC succeeds (proving 3Gi wasn't double-counted).
	wsUpd := ws.DeepCopy()
	wsUpd.Spec.Resources["requests.storage"] = resource.MustParse("4Gi")
	if err := c.Update(ctx, wsUpd); err != nil {
		t.Fatalf("update workspace in fake cache: %v", err)
	}
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-pvc-a", "extra", "1Gi"), nil, false)); !resp.Allowed {
		t.Fatalf("expected 1Gi PVC to fit after cache caught up to 3Gi and limit raised to 4Gi, got: %+v", resp.Result)
	}
}

func TestQuotaValidator_PodResourceCalculationAndInitContainers(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app-1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("400m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
				{
					// Limit specified without Request -> Kubernetes defaults Request = Limit.
					Name: "app-2",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("300m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
			InitContainers: []corev1.Container{
				{
					Name: "init-heavy-cpu",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("900m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
				},
				{
					Name:          "sidecar",
					RestartPolicy: &always,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
				},
			},
		},
	}

	got := PodResources(pod)
	// Running containers + sidecar:
	//   reqCPU = 200m + 300m + 100m = 600m; init-heavy-cpu = 900m -> max = 900m
	//   reqMem = 128Mi + 256Mi + 128Mi = 512Mi; init-heavy-cpu = 64Mi -> max = 512Mi
	//   limCPU = 400m + 300m + 200m = 900m; init-heavy-cpu = 1000m -> max = 1000m
	//   limMem = 256Mi + 256Mi + 128Mi = 640Mi; init-heavy-cpu = 128Mi -> max = 640Mi
	want := map[string]string{
		"requests.cpu":    "900m",
		"requests.memory": "512Mi",
		"limits.cpu":      "1",
		"limits.memory":   "640Mi",
		"pods":            "1",
	}
	for k, wantStr := range want {
		w := resource.MustParse(wantStr)
		if g, ok := got[k]; !ok || g.Cmp(w) != 0 {
			t.Errorf("PodResources[%s] = %s (ok=%v), want %s", k, g.String(), ok, w.String())
		}
	}
}

func TestQuotaValidator_ConfirmAndTTLExpiry(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-ttl", v1.ResourceList{
		"requests.cpu":     resource.MustParse("1"),
		"requests.storage": resource.MustParse("1Gi"),
	})
	ns := makeWorkspaceNS("ws-ttl-a", ws.Name)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns).Build()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	tracker := NewQuotaTracker(2 * time.Second)
	tracker.now = func() time.Time { return now }
	v := NewQuotaValidator(c, nil, scheme, tracker)
	ctx := context.Background()

	// Admit pod and PVC with identical ns/name ("ws-ttl-a/shared") — must not collide.
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-ttl-a", "shared", "1", "128Mi", "1", "128Mi"), false)); !resp.Allowed {
		t.Fatalf("expected pod to be allowed, got: %+v", resp.Result)
	}
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-ttl-a", "shared", "1Gi"), nil, false)); !resp.Allowed {
		t.Fatalf("expected pvc with same name as pod to be allowed, got: %+v", resp.Result)
	}

	// ConfirmPod must evict only the pod reservation, leaving the PVC reservation intact.
	tracker.ConfirmPod(ws.Name, "ws-ttl-a", "shared")
	if resp := v.Handle(ctx, podCreateReq(t, makePod("ws-ttl-a", "other-pod", "1", "128Mi", "1", "128Mi"), false)); !resp.Allowed {
		t.Fatalf("expected pod to succeed after ConfirmPod, got: %+v", resp.Result)
	}
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-ttl-a", "other-pvc", "1Gi"), nil, false)); resp.Allowed {
		t.Fatalf("expected other-pvc to still be denied while shared PVC is unconfirmed")
	}

	// Advance clock past TTL -> both stale reservations expire.
	now = now.Add(3 * time.Second)
	if resp := v.Handle(ctx, pvcReq(t, admissionv1.Create, makePVC("ws-ttl-a", "other-pvc", "1Gi"), nil, false)); !resp.Allowed {
		t.Fatalf("expected other-pvc to succeed after TTL expiry, got: %+v", resp.Result)
	}
}

func TestQuotaValidator_ConcurrentBurstRespectsExactQuota(t *testing.T) {
	scheme := newTestScheme(t)
	wsA := makeWorkspace("ws-burst-a", v1.ResourceList{
		"requests.cpu": resource.MustParse("1"), // allows exactly 10 pods of 100m
		"pods":         resource.MustParse("20"),
	})
	wsB := makeWorkspace("ws-burst-b", v1.ResourceList{
		"requests.cpu": resource.MustParse("500m"), // allows exactly 5 pods of 100m
	})
	objs := []client.Object{
		wsA,
		wsB,
		makeWorkspaceNS("ws-burst-a-ns1", wsA.Name),
		makeWorkspaceNS("ws-burst-a-ns2", wsA.Name),
		makeWorkspaceNS("ws-burst-b-ns1", wsB.Name),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(5*time.Second))
	ctx := context.Background()

	const goroutinesPerWS = 50
	var allowedA, deniedA atomic.Int32
	var allowedB, deniedB atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range goroutinesPerWS {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			ns := "ws-burst-a-ns1"
			if idx%2 == 1 {
				ns = "ws-burst-a-ns2"
			}
			pod := makePod(ns, fmt.Sprintf("pod-%d", idx), "100m", "64Mi", "200m", "128Mi")
			req := podCreateReq(t, pod, false)
			<-start
			if v.Handle(ctx, req).Allowed {
				allowedA.Add(1)
			} else {
				deniedA.Add(1)
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			pod := makePod("ws-burst-b-ns1", fmt.Sprintf("pod-%d", idx), "100m", "64Mi", "200m", "128Mi")
			req := podCreateReq(t, pod, false)
			<-start
			if v.Handle(ctx, req).Allowed {
				allowedB.Add(1)
			} else {
				deniedB.Add(1)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if got := allowedA.Load(); got != 10 {
		t.Fatalf("ws-burst-a allowed = %d, want exactly 10 (denied=%d)", got, deniedA.Load())
	}
	if got := deniedA.Load(); got != goroutinesPerWS-10 {
		t.Fatalf("ws-burst-a denied = %d, want %d", got, goroutinesPerWS-10)
	}
	if got := allowedB.Load(); got != 5 {
		t.Fatalf("ws-burst-b allowed = %d, want exactly 5 (denied=%d)", got, deniedB.Load())
	}
	if got := deniedB.Load(); got != goroutinesPerWS-5 {
		t.Fatalf("ws-burst-b denied = %d, want %d", got, goroutinesPerWS-5)
	}
}

func TestQuotaValidator_PodLevelResourcesAndOverhead(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-podlvl", v1.ResourceList{
		"requests.cpu":    resource.MustParse("1"),
		"requests.memory": resource.MustParse("1Gi"),
		"limits.cpu":      resource.MustParse("2"),
		"limits.memory":   resource.MustParse("2Gi"),
	})
	ns := makeWorkspaceNS("ws-podlvl-a", ws.Name)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// 1. Verify Pod-level request (2 CPU) takes precedence over small container request (100m)
	// and is denied specifically on requests.cpu when Workspace quota is 1 CPU.
	reqOnlyPod := makePod("ws-podlvl-a", "pod-level-req", "100m", "128Mi", "200m", "256Mi")
	reqOnlyPod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("2"),
		},
	}
	resp := v.Handle(ctx, podCreateReq(t, reqOnlyPod, false))
	if resp.Allowed {
		t.Fatalf("expected pod with 2 CPU pod-level request to be denied when workspace limit is 1 CPU")
	}
	if resp.Result == nil || !strings.Contains(resp.Result.Message, "requests.cpu") || !strings.Contains(resp.Result.Message, "requested 2") {
		t.Fatalf("expected denial message to mention requests.cpu and requested 2, got: %+v", resp.Result)
	}

	// 2. Verify Pod-level Requests + Limits + Overhead calculation.
	pod := makePod("ws-podlvl-a", "pod-level-big", "100m", "128Mi", "200m", "256Mi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("2"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("3"),
		},
	}
	pod.Spec.Overhead = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("64Mi"),
	}

	got := PodResources(pod)
	want := map[string]string{
		"requests.cpu":    "2100m", // 2 (pod-level) + 100m (overhead)
		"requests.memory": "192Mi", // 128Mi (container) + 64Mi (overhead)
		"limits.cpu":      "3100m", // 3 (pod-level) + 100m (overhead)
		"limits.memory":   "320Mi", // 256Mi (container) + 64Mi (overhead)
		"pods":            "1",
	}
	for k, wantStr := range want {
		w := resource.MustParse(wantStr)
		if g, ok := got[k]; !ok || g.Cmp(w) != 0 {
			t.Errorf("PodResources[%s] = %s (ok=%v), want %s", k, g.String(), ok, w.String())
		}
	}

	resp = v.Handle(ctx, podCreateReq(t, pod, false))
	if resp.Allowed {
		t.Fatalf("expected pod with 3100m pod-level+overhead limit to be denied")
	}
	if resp.Result == nil || !strings.Contains(resp.Result.Message, "limits.cpu") {
		t.Fatalf("expected denial message to mention limits.cpu, got: %+v", resp.Result)
	}

	// Pod-level Limit without Request and zero container requests defaults req = lim.
	limOnlyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ws-podlvl-a", Name: "lim-only"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx:1.27"}},
			Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
			},
		},
	}
	if resp := v.Handle(ctx, podCreateReq(t, limOnlyPod, false)); resp.Allowed {
		t.Fatalf("expected pod with 1500m pod-level limit (defaulted request) to be denied against 1 CPU quota")
	}
}

type countingReader struct {
	client.Reader
	gets atomic.Int32
	err  error
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.gets.Add(1)
	if r.err != nil {
		return r.err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestQuotaValidator_CacheMissFallbackAndFailClosed(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-miss", v1.ResourceList{
		"requests.cpu": resource.MustParse("1"),
	})
	ns := makeWorkspaceNS("ws-miss-fresh", ws.Name)

	// Empty cache reader simulates a newly created Namespace/Workspace not yet synced to informer.
	emptyCache := fake.NewClientBuilder().WithScheme(scheme).Build()
	populatedAPI := &countingReader{
		Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns).Build(),
	}
	v := NewQuotaValidator(emptyCache, populatedAPI, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// Over-quota pod in fresh namespace must be DENIED via apiReader fallback.
	resp := v.Handle(ctx, podCreateReq(t, makePod("ws-miss-fresh", "big", "2", "128Mi", "2", "128Mi"), false))
	if resp.Allowed {
		t.Fatalf("expected over-quota pod to be denied via apiReader cache-miss fallback")
	}
	if populatedAPI.gets.Load() == 0 {
		t.Fatalf("expected apiReader.Get to be called on cache miss")
	}

	// Within-quota pod in fresh namespace must be ALLOWED via apiReader fallback.
	resp = v.Handle(ctx, podCreateReq(t, makePod("ws-miss-fresh", "small", "500m", "128Mi", "500m", "128Mi"), false))
	if !resp.Allowed {
		t.Fatalf("expected within-quota pod to be allowed via apiReader fallback, got: %+v", resp.Result)
	}

	// Hot path check: once objects are in cache, apiReader MUST NOT be called.
	hotCache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns).Build()
	hotAPI := &countingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).Build()}
	vHot := NewQuotaValidator(hotCache, hotAPI, scheme, NewQuotaTracker(defaultQuotaTTL))
	if resp := vHot.Handle(ctx, podCreateReq(t, makePod("ws-miss-fresh", "cached", "500m", "128Mi", "500m", "128Mi"), false)); !resp.Allowed {
		t.Fatalf("expected hot-path pod to be allowed, got: %+v", resp.Result)
	}
	if hotAPI.gets.Load() != 0 {
		t.Fatalf("expected 0 apiReader calls on cache hit, got %d", hotAPI.gets.Load())
	}

	// Fail-closed 1: Namespace missing from BOTH cache and apiReader -> DENIED.
	vMissingNS := NewQuotaValidator(emptyCache, emptyCache, scheme, NewQuotaTracker(defaultQuotaTTL))
	if resp := vMissingNS.Handle(ctx, podCreateReq(t, makePod("ghost-ns", "p", "100m", "64Mi", "100m", "64Mi"), false)); resp.Allowed {
		t.Fatalf("expected fail-closed denial when Namespace is missing from cache and apiReader")
	}

	// Fail-closed 2: Managed Namespace exists, but its PlatformWorkspace is missing from BOTH cache and apiReader -> DENIED.
	nsOnly := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	vMissingWS := NewQuotaValidator(nsOnly, nsOnly, scheme, NewQuotaTracker(defaultQuotaTTL))
	if resp := vMissingWS.Handle(ctx, podCreateReq(t, makePod("ws-miss-fresh", "p", "100m", "64Mi", "100m", "64Mi"), false)); resp.Allowed {
		t.Fatalf("expected fail-closed denial when PlatformWorkspace is missing from cache and apiReader")
	}

	// Fail-closed 3: Managed Namespace exists in cache, PlatformWorkspace misses cache and apiReader errors -> DENIED.
	errAPI := &countingReader{Reader: emptyCache, err: errors.New("apiserver unavailable")}
	vErrWS := NewQuotaValidator(nsOnly, errAPI, scheme, NewQuotaTracker(defaultQuotaTTL))
	if resp := vErrWS.Handle(ctx, podCreateReq(t, makePod("ws-miss-fresh", "p", "100m", "64Mi", "100m", "64Mi"), false)); resp.Allowed {
		t.Fatalf("expected fail-closed denial when apiReader errors resolving PlatformWorkspace")
	}
}

func podResizeReq(t *testing.T, newPod, oldPod *corev1.Pod, dryRun bool) admission.Request {
	t.Helper()
	raw, err := json.Marshal(newPod)
	if err != nil {
		t.Fatalf("marshal new pod: %v", err)
	}
	oldRaw, err := json.Marshal(oldPod)
	if err != nil {
		t.Fatalf("marshal old pod: %v", err)
	}
	var dr *bool
	if dryRun {
		b := true
		dr = &b
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:         types.UID("req-resize-" + newPod.Namespace + "-" + newPod.Name),
			Kind:        metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			SubResource: "resize",
			Namespace:   newPod.Namespace,
			Name:        newPod.Name,
			Operation:   admissionv1.Update,
			Object:      runtime.RawExtension{Raw: raw},
			OldObject:   runtime.RawExtension{Raw: oldRaw},
			DryRun:      dr,
		},
	}
}

func TestQuotaValidator_PodResizeSubresource(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeWorkspace("ws-resize", v1.ResourceList{
		"requests.cpu": resource.MustParse("1"),
		"pods":         resource.MustParse("1"),
	})
	ns := makeWorkspaceNS("ws-resize-a", ws.Name)
	existing := makePod("ws-resize-a", "app", "400m", "128Mi", "400m", "128Mi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, ns, existing).Build()
	v := NewQuotaValidator(c, nil, scheme, NewQuotaTracker(defaultQuotaTTL))
	ctx := context.Background()

	// Shrinking resize (400m -> 200m) allowed immediately.
	shrunk := makePod("ws-resize-a", "app", "200m", "128Mi", "200m", "128Mi")
	if resp := v.Handle(ctx, podResizeReq(t, shrunk, existing, false)); !resp.Allowed {
		t.Fatalf("expected shrinking pod resize to be allowed, got: %+v", resp.Result)
	}

	// Growing resize beyond quota (400m -> 1200m, delta +800m -> total 1200m > 1 CPU) denied.
	tooBig := makePod("ws-resize-a", "app", "1200m", "128Mi", "1200m", "128Mi")
	if resp := v.Handle(ctx, podResizeReq(t, tooBig, existing, false)); resp.Allowed {
		t.Fatalf("expected over-quota pod resize to be denied")
	}

	// Growing resize within quota (400m -> 800m, delta +400m -> total 800m <= 1 CPU) allowed even though pods=1/1!
	step1 := makePod("ws-resize-a", "app", "800m", "128Mi", "800m", "128Mi")
	if resp := v.Handle(ctx, podResizeReq(t, step1, existing, false)); !resp.Allowed {
		t.Fatalf("expected within-quota pod resize to be allowed, got: %+v", resp.Result)
	}

	// Second resize before cache catches up (800m -> 1200m) must see 400m cached + 400m inFlight + 400m delta = 1200m > 1 CPU -> denied!
	if resp := v.Handle(ctx, podResizeReq(t, tooBig, step1, false)); resp.Allowed {
		t.Fatalf("expected second over-quota pod resize before cache sync to be denied")
	}
}
