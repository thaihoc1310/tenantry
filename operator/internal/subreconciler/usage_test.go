package subreconciler

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

func newFakeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func assertQty(t *testing.T, rl v1.ResourceList, key, want string) {
	t.Helper()
	got, ok := rl[key]
	if !ok {
		t.Fatalf("key %q missing from %v", key, rl)
	}
	wantQ := resource.MustParse(want)
	if got.Cmp(wantQ) != 0 {
		t.Errorf("%s = %s, want %s", key, got.String(), want)
	}
}

func TestPodResourceUsage(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways

	t.Run("terminal pods skipped", func(t *testing.T) {
		for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
			p := &corev1.Pod{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "c", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}}},
				Status: corev1.PodStatus{Phase: phase},
			}
			if got := PodResourceUsage(p); got != nil {
				t.Errorf("phase %s: got %v, want nil", phase, got)
			}
		}
	})

	t.Run("max of sum(containers) and max(initContainers)", func(t *testing.T) {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "init-small", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
					}},
					{Name: "init-big-cpu", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("600m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("800m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					}},
				},
				Containers: []corev1.Container{
					{Name: "a", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("400m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
					}},
					{Name: "b", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
					}},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		got := PodResourceUsage(p)
		// containers sum: reqCPU=450m, reqMem=256Mi, limCPU=900m, limMem=512Mi
		// init max:       reqCPU=600m, reqMem=512Mi, limCPU=1,    limMem=1Gi
		assertQty(t, got, ResourceRequestsCPU, "600m")
		assertQty(t, got, ResourceRequestsMemory, "512Mi")
		assertQty(t, got, ResourceLimitsCPU, "1")
		assertQty(t, got, ResourceLimitsMemory, "1Gi")
		assertQty(t, got, ResourcePods, "1")
	})

	t.Run("restartable sidecar init container adds to containers", func(t *testing.T) {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "sidecar", RestartPolicy: &always, Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					}},
					{Name: "setup", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
					}},
				},
				Containers: []corev1.Container{
					{Name: "app", Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
					}},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		got := PodResourceUsage(p)
		// sidecar+setup = 600m > sidecar+app = 400m
		assertQty(t, got, ResourceRequestsCPU, "600m")
		// sidecar+app = 320Mi
		assertQty(t, got, ResourceRequestsMemory, "320Mi")
		assertQty(t, got, ResourceLimitsCPU, "700m")
		assertQty(t, got, ResourceLimitsMemory, "640Mi")
		assertQty(t, got, ResourcePods, "1")
	})
}

func TestComputeUsage(t *testing.T) {
	now := metav1.NewTime(time.Now())
	nsA := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-app-a"}}
	nsB := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-app-b"}}
	nsTerm := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-app-term", DeletionTimestamp: &now, Finalizers: []string{"kubernetes"}}}

	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithObjects(
		&nsA, &nsB, &nsTerm,
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "acme-app-a"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				},
			}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "acme-app-a"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			}}},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "acme-app-b"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				},
			}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ignored-in-term", Namespace: "acme-app-term"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
				},
			}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-a", Namespace: "acme-app-a"},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "lost-a", Namespace: "acme-app-a"},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("50Gi")},
			}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimLost},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-b", Namespace: "acme-app-b"},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("5Gi")},
			}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
		},
	).Build()

	total, perNS, err := ComputeUsage(context.Background(), c, []corev1.Namespace{nsA, nsB, nsTerm})
	if err != nil {
		t.Fatalf("ComputeUsage: %v", err)
	}
	if _, ok := perNS["acme-app-term"]; ok {
		t.Error("terminating namespace should be skipped")
	}
	assertQty(t, perNS["acme-app-a"], ResourceRequestsCPU, "250m")
	assertQty(t, perNS["acme-app-a"], ResourceRequestsMemory, "128Mi")
	assertQty(t, perNS["acme-app-a"], ResourceLimitsCPU, "500m")
	assertQty(t, perNS["acme-app-a"], ResourceLimitsMemory, "256Mi")
	assertQty(t, perNS["acme-app-a"], ResourcePods, "1")
	assertQty(t, perNS["acme-app-a"], ResourceRequestsStorage, "10Gi")

	assertQty(t, perNS["acme-app-b"], ResourceRequestsCPU, "500m")
	assertQty(t, perNS["acme-app-b"], ResourceRequestsMemory, "256Mi")
	assertQty(t, perNS["acme-app-b"], ResourceLimitsCPU, "1")
	assertQty(t, perNS["acme-app-b"], ResourceLimitsMemory, "512Mi")
	assertQty(t, perNS["acme-app-b"], ResourcePods, "1")
	assertQty(t, perNS["acme-app-b"], ResourceRequestsStorage, "5Gi")

	assertQty(t, total, ResourceRequestsCPU, "750m")
	assertQty(t, total, ResourceRequestsMemory, "384Mi")
	assertQty(t, total, ResourceLimitsCPU, "1500m")
	assertQty(t, total, ResourceLimitsMemory, "768Mi")
	assertQty(t, total, ResourcePods, "2")
	assertQty(t, total, ResourceRequestsStorage, "15Gi")
}
