//go:build lab

package isolation

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// holdFinalizer simulates a controller that leaves an object stuck in deletion.
const holdFinalizer = "optest.tenantry.io/hold"

func gone(name string) func() (bool, error) {
	return func() (bool, error) {
		err := admin.Get(ctx, client.ObjectKey{Name: name}, &v1.PlatformWorkspace{})
		return apierrors.IsNotFound(err), err
	}
}

func ready(name string) func() (bool, error) {
	return func() (bool, error) {
		ws := &v1.PlatformWorkspace{}
		err := admin.Get(ctx, client.ObjectKey{Name: name}, ws)
		return ws.Status.Phase == v1.PhaseReady, err
	}
}

func waitForHeldPod(t *testing.T, workspace string, pod *corev1.Pod) {
	t.Helper()
	waitFor(t, "Deleting names the stuck Namespace", 2*time.Minute, func() (bool, error) {
		ws := &v1.PlatformWorkspace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: workspace}, ws); err != nil {
			return false, err
		}
		c := meta.FindStatusCondition(ws.Status.Conditions, v1.ConditionDeleting)
		if c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, pod.Namespace) {
			return false, nil
		}
		got := &corev1.Pod{}
		err := admin.Get(ctx, client.ObjectKeyFromObject(pod), got)
		return err == nil && got.DeletionTimestamp != nil && slices.Contains(got.Finalizers, holdFinalizer), err
	})
}

// Failure cases of PRODUCT-PLAN §24.5 on the cluster side.
func TestFailure(t *testing.T) {
	t.Run("controller restart preserves native provisioning", func(t *testing.T) {
		ws := workspace("optest-fail-restart", "01fail", "10.240.252.0/24")
		ws.Spec.Network = nil
		start := time.Now()
		if err := admin.Create(ctx, ws); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, ws); waitFor(t, "delete", 3*time.Minute, gone(ws.Name)) })
		ns := &corev1.Namespace{}
		nsKey := client.ObjectKey{Name: ws.Name + "-" + ws.Spec.Namespaces[0]}
		waitFor(t, "first Workspace Namespace created", time.Minute, func() (bool, error) {
			err := admin.Get(ctx, nsKey, ns)
			return err == nil && ns.Labels[v1.LabelWorkspace] == ws.Name, err
		})
		uid := ns.UID
		phaseAtKill := &v1.PlatformWorkspace{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(ws), phaseAtKill); err != nil {
			t.Fatal(err)
		}
		operatorNamespace := client.InNamespace("tenantry-operator")
		operatorLabels := client.MatchingLabels{"app.kubernetes.io/component": "operator"}
		var pods corev1.PodList
		if err := admin.List(ctx, &pods, operatorNamespace, operatorLabels); err != nil || len(pods.Items) == 0 {
			t.Fatalf("operator Pod: %v", err)
		}
		killed := time.Now()
		for i := range pods.Items {
			if err := admin.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0)); err != nil {
				t.Fatal(err)
			}
		}
		waitFor(t, "replacement operator Pod Ready", 4*time.Minute, func() (bool, error) {
			var current corev1.PodList
			if err := admin.List(ctx, &current, operatorNamespace, operatorLabels); err != nil {
				return false, err
			}
			for _, p := range current.Items {
				if p.DeletionTimestamp != nil || slices.ContainsFunc(pods.Items, func(old corev1.Pod) bool { return old.UID == p.UID }) {
					continue
				}
				for _, c := range p.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
						return true, nil
					}
				}
			}
			return false, nil
		})
		// A new generation proves the replacement reconciled the Workspace.
		got := &v1.PlatformWorkspace{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(ws), got); err != nil {
			t.Fatal(err)
		}
		before := got.DeepCopy()
		got.Spec.RetryNonce = "optest-restart"
		if err := admin.Patch(ctx, got, client.MergeFrom(before)); err != nil {
			t.Fatal(err)
		}
		generation := got.Generation
		waitFor(t, "new generation Ready after the restart", 4*time.Minute, func() (bool, error) {
			err := admin.Get(ctx, client.ObjectKeyFromObject(ws), got)
			return err == nil && got.Status.ObservedGeneration == generation && got.Status.Phase == v1.PhaseReady, err
		})
		t.Logf("killed at phase %q; Ready %s after creation, %s after the operator was killed",
			phaseAtKill.Status.Phase, time.Since(start).Round(time.Second), time.Since(killed).Round(time.Second))
		if err := admin.Get(ctx, nsKey, ns); err != nil || ns.UID != uid {
			t.Errorf("Namespace %s UID %s, want %s (%v)", nsKey.Name, ns.UID, uid, err)
		}
		var nss corev1.NamespaceList
		if err := admin.List(ctx, &nss, client.MatchingLabels{v1.LabelWorkspace: ws.Name}); err != nil || len(nss.Items) != len(ws.Spec.Namespaces) {
			t.Fatalf("Workspace Namespaces: got %d, want %d (%v)", len(nss.Items), len(ws.Spec.Namespaces), err)
		}
		owners := []rbacv1.Subject{{Kind: "Group", APIGroup: rbacv1.GroupName, Name: ws.Spec.AccessBindings[0].GroupSubject}}
		for _, suffix := range ws.Spec.Namespaces {
			key := client.ObjectKey{Namespace: ws.Name + "-" + suffix, Name: "tenantry-owner"}
			binding := &rbacv1.RoleBinding{}
			if err := admin.Get(ctx, key, binding); err != nil {
				t.Fatal(err)
			}
			if binding.RoleRef != (rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: "admin"}) || !slices.Equal(binding.Subjects, owners) {
				t.Errorf("%s: role %v and subjects %v, want ClusterRole/admin and %v", key, binding.RoleRef, binding.Subjects, owners)
			}
		}
	})

	t.Run("delete held by a stuck Pod, then released", func(t *testing.T) {
		ws := workspace("optest-fail-pod", "01fail", "10.240.252.0/24")
		ws.Spec.Network = nil
		ws.Spec.Namespaces = []string{"data"}
		ws.Spec.AccessBindings = append(ws.Spec.AccessBindings,
			v1.AccessBinding{GroupSubject: "oidc:org_01fail:group_dev", Role: v1.RoleDeveloper},
			v1.AccessBinding{GroupSubject: "oidc:org_01fail:group_viewer", Role: v1.RoleViewer},
		)
		if err := admin.Create(ctx, ws); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, ws); waitFor(t, "delete", 3*time.Minute, gone(ws.Name)) })
		waitFor(t, "Ready", 3*time.Minute, ready(ws.Name))
		ns := ws.Name + "-data"
		bindings := []string{"tenantry-owner", "tenantry-developer", "tenantry-viewer"}
		for _, name := range bindings {
			key := client.ObjectKey{Namespace: ns, Name: name}
			if err := admin.Get(ctx, key, &rbacv1.RoleBinding{}); err != nil {
				t.Fatal(err)
			}
		}
		owner := tenant(t, "01fail")
		waitFor(t, "owner can list Pods before deletion", time.Minute, func() (bool, error) {
			err := owner.List(ctx, &corev1.PodList{}, client.InNamespace(ns))
			return err == nil, err
		})
		pod := heldPod(t, ns)
		start := time.Now()
		if err := admin.Delete(ctx, ws); err != nil {
			t.Fatal(err)
		}
		waitForHeldPod(t, ws.Name, pod)
		namespace := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: ns}, namespace); err != nil || namespace.Labels[v1.LabelCordoned] != "true" {
			t.Errorf("Namespace %s cordon label %q, want true (%v)", ns, namespace.Labels[v1.LabelCordoned], err)
		}
		for _, name := range bindings {
			key := client.ObjectKey{Namespace: ns, Name: name}
			if err := admin.Get(ctx, key, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
				t.Errorf("RoleBinding %s still present or could not verify revocation: %v", key, err)
			}
		}
		waitFor(t, "owner loses Pod list access during deletion", time.Minute, func() (bool, error) {
			err := owner.List(ctx, &corev1.PodList{}, client.InNamespace(ns))
			return apierrors.IsForbidden(err), err
		})
		time.Sleep(10 * time.Second)
		if err := admin.Get(ctx, client.ObjectKeyFromObject(ws), &v1.PlatformWorkspace{}); err != nil {
			t.Fatalf("Workspace should still exist while its Namespace is held: %v", err)
		}
		releasePod(t, pod)
		waitFor(t, "deleted once the Pod is released", 3*time.Minute, gone(ws.Name))
		t.Logf("delete took %s, of which ~10s held on purpose", time.Since(start).Round(time.Second))
	})

	t.Run("force-delete does not wait for a held Namespace", func(t *testing.T) {
		ws := workspace("optest-fail-force", "01fail", "10.240.252.0/24")
		ws.Spec.Network = nil
		ws.Spec.Namespaces = []string{"data"}
		if err := admin.Create(ctx, ws); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, ws); waitFor(t, "delete", 3*time.Minute, gone(ws.Name)) })
		waitFor(t, "Ready", 3*time.Minute, ready(ws.Name))
		pod := heldPod(t, ws.Name+"-data")
		if err := admin.Delete(ctx, ws); err != nil {
			t.Fatal(err)
		}
		waitForHeldPod(t, ws.Name, pod)
		got := &v1.PlatformWorkspace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: ws.Name}, got); err != nil {
			t.Fatal(err)
		}
		before := got.DeepCopy()
		metav1.SetMetaDataAnnotation(&got.ObjectMeta, v1.AnnotationForceDelete, "true")
		if err := admin.Patch(ctx, got, client.MergeFrom(before)); err != nil {
			t.Fatal(err)
		}
		forced := time.Now()
		waitFor(t, "force-deleted", 2*time.Minute, gone(ws.Name))
		t.Logf("CR gone %s after the force-delete annotation", time.Since(forced).Round(time.Second))
		for _, reason := range []string{"ForceDelete", "ForceDeleteLeftovers"} {
			waitFor(t, reason+" Event", time.Minute, func() (bool, error) {
				var events eventsv1.EventList
				if err := admin.List(ctx, &events); err != nil {
					return false, err
				}
				for _, e := range events.Items {
					if e.Reason == reason && e.Regarding.UID == ws.UID && e.Note != "" {
						t.Logf("Event %s: %s", reason, e.Note)
						return true, nil
					}
				}
				return false, nil
			})
		}
		ns := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: pod.Namespace}, ns); err != nil || ns.Status.Phase != corev1.NamespaceTerminating {
			t.Errorf("held Namespace phase %q, want Terminating (%v)", ns.Status.Phase, err)
		}
		if err := admin.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: "tenantry-owner"}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("owner RoleBinding should be gone after force deletion: %v", err)
		}
		releasePod(t, pod)
		waitFor(t, "leftover Namespace deleted", 3*time.Minute, func() (bool, error) {
			err := admin.Get(ctx, client.ObjectKey{Name: pod.Namespace}, &corev1.Namespace{})
			return apierrors.IsNotFound(err), err
		})
	})

	t.Run("a PVC finalizer does not hold a tenant Namespace", func(t *testing.T) {
		ws := workspace("optest-fail-claim", "01fail", "10.240.252.0/24")
		ws.Spec.Network = nil
		ws.Spec.Namespaces = []string{"data"}
		if err := admin.Create(ctx, ws); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, ws); waitFor(t, "delete", 3*time.Minute, gone(ws.Name)) })
		waitFor(t, "Ready", 3*time.Minute, ready(ws.Name))
		pvc := heldPVC(t, ws.Name+"-data")
		start := time.Now()
		if err := admin.Delete(ctx, ws); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "deleted although the PVC carried a foreign finalizer", 3*time.Minute, gone(ws.Name))
		if err := admin.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
			t.Errorf("PVC should be gone after Workspace deletion: %v", err)
		}
		t.Logf("Workspace deleted with the held PVC in %s", time.Since(start).Round(time.Second))
	})
}

// heldPVC makes a bound-less PVC in ns that only goes once release drops
// its extra finalizer.
func heldPVC(t *testing.T, ns string) *corev1.PersistentVolumeClaim {
	t.Helper()
	class := "standard"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: ns, Finalizers: []string{holdFinalizer}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: &class,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Mi")}},
		},
	}
	if err := admin.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	// Even when the test fails: let the PVC go, and its NFS volume with it.
	t.Cleanup(func() {
		release(t, pvc)
		waitFor(t, "PersistentVolume of "+ns+" deleted", 3*time.Minute, func() (bool, error) {
			var pvs corev1.PersistentVolumeList
			err := admin.List(ctx, &pvs)
			for _, pv := range pvs.Items {
				if pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Namespace == ns {
					return false, err
				}
			}
			return err == nil, err
		})
	})
	return pvc
}

func release(t *testing.T, pvc *corev1.PersistentVolumeClaim) {
	t.Helper()
	got := &corev1.PersistentVolumeClaim{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(pvc), got); err != nil {
		return
	}
	var keep []string
	for _, f := range got.Finalizers {
		if f != holdFinalizer {
			keep = append(keep, f)
		}
	}
	got.Finalizers = keep
	if err := admin.Update(ctx, got); err != nil {
		t.Errorf("release PVC: %v", err)
	}
}

// heldPod makes a Pod in ns that terminates but only goes once releasePod
// drops its extra finalizer: a stuck Pod.
func heldPod(t *testing.T, ns string) *corev1.Pod {
	t.Helper()
	p := pod(ns, "held", func(p *corev1.Pod) { p.Finalizers = []string{holdFinalizer} })
	if err := admin.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { releasePod(t, p) })
	return p
}

func releasePod(t *testing.T, p *corev1.Pod) {
	t.Helper()
	got := &corev1.Pod{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(p), got); err != nil {
		return
	}
	got.Finalizers = nil
	if err := admin.Update(ctx, got); err != nil {
		t.Errorf("release Pod: %v", err)
	}
}
