package subreconciler

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// maxServices bounds what one Namespace adds to the Workspace's status.
const maxServices = 50

// Services lists, per live Namespace, its Services with a TCP port (sorted
// by name, at most maxServices), the ones a Route can send traffic to.
// shortcut: a Namespace with more than 50 Services lists the first 50 by name; the form still takes any name typed.
func Services(ctx context.Context, c client.Reader, namespaces []corev1.Namespace) (map[string][]v1.NamespaceService, error) {
	out := map[string][]v1.NamespaceService{}
	for _, ns := range namespaces {
		if ns.DeletionTimestamp != nil {
			continue
		}
		var list corev1.ServiceList
		if err := c.List(ctx, &list, client.InNamespace(ns.Name)); err != nil {
			return nil, err
		}
		var svcs []v1.NamespaceService
		for _, s := range list.Items {
			if s.DeletionTimestamp != nil {
				continue
			}
			var ports []int32
			for _, p := range s.Spec.Ports {
				if p.Protocol == corev1.ProtocolTCP || p.Protocol == "" {
					ports = append(ports, p.Port)
				}
			}
			if len(ports) == 0 {
				continue
			}
			slices.Sort(ports)
			svcs = append(svcs, v1.NamespaceService{Name: s.Name, Ports: slices.Compact(ports)})
		}
		slices.SortFunc(svcs, func(a, b v1.NamespaceService) int { return strings.Compare(a.Name, b.Name) })
		if len(svcs) > maxServices {
			svcs = svcs[:maxServices]
		}
		if len(svcs) > 0 {
			out[ns.Name] = svcs
		}
	}
	return out, nil
}
