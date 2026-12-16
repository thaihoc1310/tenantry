package subreconciler

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// Quota keys tracked in PlatformWorkspace status.usage and status.namespaces[].usage.
const (
	ResourceRequestsCPU     = "requests.cpu"
	ResourceRequestsMemory  = "requests.memory"
	ResourceLimitsCPU       = "limits.cpu"
	ResourceLimitsMemory    = "limits.memory"
	ResourcePods            = "pods"
	ResourceRequestsStorage = "requests.storage"
)

// ComputeUsage lists Pods and PersistentVolumeClaims in every live
// non-terminating Namespace of a Workspace from the cached reader and computes
// total and per-Namespace usage for all 6 quota keys: requests.cpu,
// requests.memory, limits.cpu, limits.memory, pods, and requests.storage.
func ComputeUsage(ctx context.Context, c client.Reader, namespaces []corev1.Namespace) (v1.ResourceList, map[string]v1.ResourceList, error) {
	total := zeroUsage()
	perNamespace := make(map[string]v1.ResourceList, len(namespaces))

	for i := range namespaces {
		ns := &namespaces[i]
		if ns.DeletionTimestamp != nil {
			continue
		}
		nsUsage := zeroUsage()

		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(ns.Name)); err != nil {
			return nil, nil, err
		}
		for j := range pods.Items {
			addResourceList(nsUsage, PodResourceUsage(&pods.Items[j]))
		}

		var pvcs corev1.PersistentVolumeClaimList
		if err := c.List(ctx, &pvcs, client.InNamespace(ns.Name)); err != nil {
			return nil, nil, err
		}
		for j := range pvcs.Items {
			pvc := &pvcs.Items[j]
			if pvc.Status.Phase == corev1.ClaimLost {
				continue
			}
			if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok && !q.IsZero() {
				addQuantity(nsUsage, ResourceRequestsStorage, q)
			}
		}

		perNamespace[ns.Name] = nsUsage
		addResourceList(total, nsUsage)
	}
	return total, perNamespace, nil
}

// PodResourceUsage computes a Pod's ResourceQuota footprint matching Kubernetes
// Pod quota semantics:
//   - Terminal Pods (Succeeded/Failed) consume nothing.
//   - For each container, an omitted request defaults to its limit when set.
//   - Regular containers are summed; sequential initContainers take the peak
//     max(sum(containers), max(initContainers)); restartable sidecar
//     initContainers (RestartPolicy=Always) count alongside running containers
//     and subsequent initContainers.
//   - Pod-level requests and limits override container-derived values per resource.
//   - Pod overhead (if set) is added to requests (and limits if non-zero).
//   - Every non-terminal Pod consumes pods=1.
func PodResourceUsage(pod *corev1.Pod) v1.ResourceList {
	if pod == nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return nil
	}

	var reqCPU, reqMem, limCPU, limMem resource.Quantity
	for i := range pod.Spec.Containers {
		cReqCPU, cReqMem, cLimCPU, cLimMem := containerResources(&pod.Spec.Containers[i])
		addToQuantity(&reqCPU, cReqCPU)
		addToQuantity(&reqMem, cReqMem)
		addToQuantity(&limCPU, cLimCPU)
		addToQuantity(&limMem, cLimMem)
	}

	var sidecarReqCPU, sidecarReqMem, sidecarLimCPU, sidecarLimMem resource.Quantity
	var maxInitReqCPU, maxInitReqMem, maxInitLimCPU, maxInitLimMem resource.Quantity
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		cReqCPU, cReqMem, cLimCPU, cLimMem := containerResources(ic)
		if ic.RestartPolicy != nil && *ic.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			addToQuantity(&reqCPU, cReqCPU)
			addToQuantity(&reqMem, cReqMem)
			addToQuantity(&limCPU, cLimCPU)
			addToQuantity(&limMem, cLimMem)

			addToQuantity(&sidecarReqCPU, cReqCPU)
			addToQuantity(&sidecarReqMem, cReqMem)
			addToQuantity(&sidecarLimCPU, cLimCPU)
			addToQuantity(&sidecarLimMem, cLimMem)

			maxQuantity(&maxInitReqCPU, sidecarReqCPU)
			maxQuantity(&maxInitReqMem, sidecarReqMem)
			maxQuantity(&maxInitLimCPU, sidecarLimCPU)
			maxQuantity(&maxInitLimMem, sidecarLimMem)
		} else {
			peakReqCPU := sidecarReqCPU.DeepCopy()
			addToQuantity(&peakReqCPU, cReqCPU)
			peakReqMem := sidecarReqMem.DeepCopy()
			addToQuantity(&peakReqMem, cReqMem)
			peakLimCPU := sidecarLimCPU.DeepCopy()
			addToQuantity(&peakLimCPU, cLimCPU)
			peakLimMem := sidecarLimMem.DeepCopy()
			addToQuantity(&peakLimMem, cLimMem)

			maxQuantity(&maxInitReqCPU, peakReqCPU)
			maxQuantity(&maxInitReqMem, peakReqMem)
			maxQuantity(&maxInitLimCPU, peakLimCPU)
			maxQuantity(&maxInitLimMem, peakLimMem)
		}
	}

	maxQuantity(&reqCPU, maxInitReqCPU)
	maxQuantity(&reqMem, maxInitReqMem)
	maxQuantity(&limCPU, maxInitLimCPU)
	maxQuantity(&limMem, maxInitLimMem)

	// Kubernetes 1.36 Pod-level resource budgets (KEP-2837): any key present in
	// pod.Spec.Resources takes precedence over the container-derived value.
	if pod.Spec.Resources != nil {
		if q, ok := pod.Spec.Resources.Limits[corev1.ResourceCPU]; ok {
			limCPU = q.DeepCopy()
		}
		if q, ok := pod.Spec.Resources.Limits[corev1.ResourceMemory]; ok {
			limMem = q.DeepCopy()
		}
		if q, ok := pod.Spec.Resources.Requests[corev1.ResourceCPU]; ok {
			reqCPU = q.DeepCopy()
		} else if q, ok := pod.Spec.Resources.Limits[corev1.ResourceCPU]; ok && reqCPU.IsZero() {
			reqCPU = q.DeepCopy()
		}
		if q, ok := pod.Spec.Resources.Requests[corev1.ResourceMemory]; ok {
			reqMem = q.DeepCopy()
		} else if q, ok := pod.Spec.Resources.Limits[corev1.ResourceMemory]; ok && reqMem.IsZero() {
			reqMem = q.DeepCopy()
		}
	}

	if len(pod.Spec.Overhead) > 0 {
		if ohCPU, ok := pod.Spec.Overhead[corev1.ResourceCPU]; ok && ohCPU.Sign() > 0 {
			addToQuantity(&reqCPU, ohCPU)
			if limCPU.Sign() > 0 {
				addToQuantity(&limCPU, ohCPU)
			}
		}
		if ohMem, ok := pod.Spec.Overhead[corev1.ResourceMemory]; ok && ohMem.Sign() > 0 {
			addToQuantity(&reqMem, ohMem)
			if limMem.Sign() > 0 {
				addToQuantity(&limMem, ohMem)
			}
		}
	}

	out := v1.ResourceList{
		ResourcePods: *resource.NewQuantity(1, resource.DecimalSI),
	}
	if reqCPU.Sign() > 0 {
		out[ResourceRequestsCPU] = reqCPU
	}
	if reqMem.Sign() > 0 {
		out[ResourceRequestsMemory] = reqMem
	}
	if limCPU.Sign() > 0 {
		out[ResourceLimitsCPU] = limCPU
	}
	if limMem.Sign() > 0 {
		out[ResourceLimitsMemory] = limMem
	}
	return out
}

func containerResources(c *corev1.Container) (reqCPU, reqMem, limCPU, limMem resource.Quantity) {
	if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		limCPU = q.DeepCopy()
	}
	if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		limMem = q.DeepCopy()
	}
	if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
		reqCPU = q.DeepCopy()
	} else if limCPU.Sign() > 0 {
		// Kubernetes defaults omitted CPU request to CPU limit.
		reqCPU = limCPU.DeepCopy()
	}
	if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
		reqMem = q.DeepCopy()
	} else if limMem.Sign() > 0 {
		// Kubernetes defaults omitted memory request to memory limit.
		reqMem = limMem.DeepCopy()
	}
	return reqCPU, reqMem, limCPU, limMem
}

func zeroUsage() v1.ResourceList {
	z := *resource.NewQuantity(0, resource.DecimalSI)
	return v1.ResourceList{
		ResourceRequestsCPU:     z.DeepCopy(),
		ResourceRequestsMemory:  z.DeepCopy(),
		ResourceLimitsCPU:       z.DeepCopy(),
		ResourceLimitsMemory:    z.DeepCopy(),
		ResourcePods:            z.DeepCopy(),
		ResourceRequestsStorage: z.DeepCopy(),
	}
}

func addResourceList(dst, src v1.ResourceList) {
	for k, q := range src {
		if q.IsZero() {
			continue
		}
		addQuantity(dst, k, q)
	}
}

func addQuantity(dst v1.ResourceList, key string, q resource.Quantity) {
	cur := dst[key]
	addToQuantity(&cur, q)
	dst[key] = cur
}

func addToQuantity(dst *resource.Quantity, q resource.Quantity) {
	if q.IsZero() {
		return
	}
	if dst.IsZero() {
		*dst = q.DeepCopy()
		return
	}
	dst.Add(q)
}

func maxQuantity(dst *resource.Quantity, cand resource.Quantity) {
	if cand.Cmp(*dst) > 0 {
		*dst = cand.DeepCopy()
	}
}
