package observe

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

func TestNamespaces(t *testing.T) {
	ws := &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-solar"},
		Spec:       v1.PlatformWorkspaceSpec{Namespaces: []string{"frontend"}},
	}
	existing := []corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-solar-scratch"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-solar-frontend"}},
	}
	usage := map[string]v1.ResourceList{
		"acme-solar-frontend": {"pods": resource.MustParse("2")},
		"acme-solar-scratch":  {"pods": resource.MustParse("0")},
	}
	got := Namespaces(ws, existing, usage)
	want := []v1.NamespaceStatus{
		{Name: "acme-solar-frontend", Source: v1.SourcePortal, Usage: usage["acme-solar-frontend"]},
		{Name: "acme-solar-scratch", Source: v1.SourceKubectl, Usage: usage["acme-solar-scratch"]},
	}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Fatalf("Namespaces() = %+v, want %+v", got, want)
	}
}
