package subreconciler

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

func TestServicesListsTCPServicesByName(t *testing.T) {
	svc := func(ns, name string, ports ...corev1.ServicePort) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.ServiceSpec{Ports: ports}}
	}
	tcp := func(p int32) corev1.ServicePort { return corev1.ServicePort{Port: p, Protocol: corev1.ProtocolTCP} }
	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithObjects(
		svc("a", "web", tcp(8080), tcp(80), tcp(80)),
		svc("a", "api", tcp(443)),
		svc("a", "dns", corev1.ServicePort{Port: 53, Protocol: corev1.ProtocolUDP}),
		svc("b", "db", tcp(5432)),
		svc("other", "x", tcp(1)),
	).Build()
	got, err := Services(context.Background(), c, []corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "a"}}, {ObjectMeta: metav1.ObjectMeta{Name: "b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]v1.NamespaceService{
		"a": {{Name: "api", Ports: []int32{443}}, {Name: "web", Ports: []int32{80, 8080}}},
		"b": {{Name: "db", Ports: []int32{5432}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
