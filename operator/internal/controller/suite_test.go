package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// One envtest API server for the package: our CRDs plus Calico CRDs
// (config/crd/external). Tests finish Namespace deletions themselves since
// envtest does not run kube-controller-manager.
var (
	testCfg    *rest.Config
	testClient client.Client
	testScheme = runtime.NewScheme()
)

const operatorSA = "system:serviceaccount:tenantry-operator:tenantry-operator"

const (
	testPool     = "test-pool"
	testPoolNode = "test-pool-node"
)

// createReadyNode creates a Ready node with 4 CPU, 8Gi and 110 Pods.
func createReadyNode(name string, labels map[string]string) error {
	ctx := context.Background()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	if err := testClient.Create(ctx, n); err != nil {
		return err
	}
	n.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourcePods: resource.MustParse("110"),
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	return testClient.Status().Update(ctx, n)
}

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		// go test ./... without make operator-test: the envtest tests skip.
		os.Exit(m.Run())
	}
	if err := clientgoscheme.AddToScheme(testScheme); err != nil {
		panic(err)
	}
	if err := v1.AddToScheme(testScheme); err != nil {
		panic(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("..", "..", "config", "crd", "external")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		panic(err)
	}
	testCfg = cfg
	testClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	if err != nil {
		panic(err)
	}
	// The shared pool of the Workspaces in these tests: one Ready node.
	if err := createReadyNode(testPoolNode, map[string]string{v1.LabelComputePool: testPool}); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = env.Stop()
	os.Exit(code)
}

func needEnv(t *testing.T) {
	t.Helper()
	if testClient == nil {
		t.Skip("KUBEBUILDER_ASSETS is not set: run make operator-test")
	}
}

func newWorkspaceReconciler() *PlatformWorkspaceReconciler {
	return &PlatformWorkspaceReconciler{
		Client:       testClient,
		Recorder:     events.NewFakeRecorder(100),
		BlockedAfter: 10 * time.Minute,
		APIReader:    testClient,
	}
}

func reconcileOnce(t *testing.T, r interface {
	Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
}, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	return res
}

// finishNamespaceDeletion plays the namespace controller, which envtest lacks.
func finishNamespaceDeletion(t *testing.T, name string) {
	t.Helper()
	ns := &corev1.Namespace{}
	if err := testClient.Get(context.Background(), client.ObjectKey{Name: name}, ns); err != nil {
		t.Fatalf("get Namespace %s: %v", name, err)
	}
	ns.Spec.Finalizers = nil
	if err := testClient.SubResource("finalize").Update(context.Background(), ns); err != nil {
		t.Fatalf("finalize Namespace %s: %v", name, err)
	}
}
