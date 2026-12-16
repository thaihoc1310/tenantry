package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

const testOperatorSA = "system:serviceaccount:tenantry-system:tenantry-operator"

func makeAuthWorkspace(name string, quota int32, ownerGroup, devGroup, viewerGroup string) *v1.PlatformWorkspace {
	var bindings []v1.AccessBinding
	if ownerGroup != "" {
		bindings = append(bindings, v1.AccessBinding{GroupSubject: ownerGroup, Role: v1.RoleTenantOwner})
	}
	if devGroup != "" {
		bindings = append(bindings, v1.AccessBinding{GroupSubject: devGroup, Role: v1.RoleDeveloper})
	}
	if viewerGroup != "" {
		bindings = append(bindings, v1.AccessBinding{GroupSubject: viewerGroup, Role: v1.RoleViewer})
	}
	return &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PlatformWorkspaceSpec{
			OrganizationID: "org-01jtest",
			WorkspaceID:    "ws-" + name,
			ClusterID:      "cls-test",
			NamespaceQuota: quota,
			Compute:        v1.Compute{Mode: v1.ComputeShared, SharedPoolID: "general"},
			Network:        &v1.Network{AllocationRef: "alloc-1", CIDR: "10.200.0.0/24"},
			StorageClasses: []string{"standard", "fast-ssd"},
			AccessBindings: bindings,
		},
	}
}

func nsCreateReq(t *testing.T, ns *corev1.Namespace, user authenticationv1.UserInfo, dryRun bool) admission.Request {
	t.Helper()
	raw, err := json.Marshal(ns)
	if err != nil {
		t.Fatalf("marshal ns: %v", err)
	}
	var dr *bool
	if dryRun {
		b := true
		dr = &b
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("ns-create-" + ns.Name),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"},
			Name:      ns.Name,
			Operation: admissionv1.Create,
			UserInfo:  user,
			Object:    runtime.RawExtension{Raw: raw},
			DryRun:    dr,
		},
	}
}

func nsDeleteReq(t *testing.T, oldNS *corev1.Namespace, user authenticationv1.UserInfo) admission.Request {
	t.Helper()
	raw, err := json.Marshal(oldNS)
	if err != nil {
		t.Fatalf("marshal old ns: %v", err)
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("ns-delete-" + oldNS.Name),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"},
			Name:      oldNS.Name,
			Operation: admissionv1.Delete,
			UserInfo:  user,
			OldObject: runtime.RawExtension{Raw: raw},
		},
	}
}

func applyPatches(t *testing.T, originalRaw []byte, resp admission.Response) *corev1.Namespace {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(originalRaw, &doc); err != nil {
		t.Fatalf("unmarshal original ns: %v", err)
	}
	for _, op := range resp.Patches {
		tokens := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
		for i, tok := range tokens {
			tok = strings.ReplaceAll(tok, "~1", "/")
			tokens[i] = strings.ReplaceAll(tok, "~0", "~")
		}
		cur := doc
		for i := 0; i < len(tokens)-1; i++ {
			next, ok := cur[tokens[i]].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[tokens[i]] = next
			}
			cur = next
		}
		leaf := tokens[len(tokens)-1]
		switch op.Operation {
		case "add", "replace":
			cur[leaf] = op.Value
		case "remove":
			delete(cur, leaf)
		default:
			t.Fatalf("unsupported jsonpatch op %q on %q", op.Operation, op.Path)
		}
	}
	patchedRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal patched ns: %v", err)
	}
	var out corev1.Namespace
	if err := json.Unmarshal(patchedRaw, &out); err != nil {
		t.Fatalf("unmarshal patched ns: %v", err)
	}
	return &out
}

func TestNamespaceWebhook_CreateMutateValidateAndQuota(t *testing.T) {
	scheme := newTestScheme(t)
	wsA := makeAuthWorkspace("optest-iso-a", 3, "oidc:org:owners-a", "oidc:org:devs-a", "oidc:org:viewers-a")
	wsB := makeAuthWorkspace("optest-iso-b", 3, "oidc:org:owners-b", "oidc:org:devs-b", "oidc:org:viewers-b")

	existing1 := makeWorkspaceNS("optest-iso-a-ns1", wsA.Name)
	existing2 := makeWorkspaceNS("optest-iso-a-ns2", wsA.Name)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wsA, wsB, existing1, existing2).Build()
	tracker := NewNamespaceTracker(defaultNamespaceTTL)
	mutator := NewNamespaceMutator(c, scheme, testOperatorSA, tracker)
	validator := NewNamespaceValidator(c, scheme, testOperatorSA, tracker)
	ctx := context.Background()

	ownerA := authenticationv1.UserInfo{Username: "alice", Groups: []string{"oidc:org:owners-a"}}

	// 3rd namespace: user supplies custom labels/annotations, within quota=3.
	ns3 := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "optest-iso-a-ns3",
			Labels:      map[string]string{"app": "billing"},
			Annotations: map[string]string{"example.com/team": "payments"},
		},
	}
	req3 := nsCreateReq(t, ns3, ownerA, false)

	// Step 1: Mutating webhook allows and injects all render.NativeNamespaceLabels/Annotations.
	mutResp := mutator.Handle(ctx, req3)
	if !mutResp.Allowed {
		t.Fatalf("expected 3rd ns to be allowed by mutator, got: %+v", mutResp.Result)
	}
	mutated := applyPatches(t, req3.Object.Raw, mutResp)

	wantLabels := render.NativeNamespaceLabels(wsA)
	for k, want := range wantLabels {
		if got := mutated.Labels[k]; got != want {
			t.Errorf("mutated label %q = %q, want %q", k, got, want)
		}
	}
	if mutated.Labels["app"] != "billing" {
		t.Errorf("expected custom user label app=billing to be preserved, got %q", mutated.Labels["app"])
	}

	wantAnns := render.NativeNamespaceAnnotations(wsA)
	for k, want := range wantAnns {
		if got := mutated.Annotations[k]; got != want {
			t.Errorf("mutated annotation %q = %q, want %q", k, got, want)
		}
	}
	if mutated.Annotations["example.com/team"] != "payments" {
		t.Errorf("expected custom user annotation to be preserved, got %q", mutated.Annotations["example.com/team"])
	}

	// Step 2: Validating webhook accepts the mutated 3rd namespace (DryRun first -> no inFlight leak).
	valDryResp := validator.Handle(ctx, nsCreateReq(t, mutated, ownerA, true))
	if !valDryResp.Allowed {
		t.Fatalf("expected DryRun validation of 3rd ns to be allowed, got: %+v", valDryResp.Result)
	}
	valResp := validator.Handle(ctx, nsCreateReq(t, mutated, ownerA, false))
	if !valResp.Allowed {
		t.Fatalf("expected real validation of 3rd ns to be allowed, got: %+v", valResp.Result)
	}

	// 4th namespace (while 3rd is only in-flight) must be denied by both mutator and validator!
	ns4 := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "optest-iso-a-ns4"}}
	if resp := mutator.Handle(ctx, nsCreateReq(t, ns4, ownerA, false)); resp.Allowed {
		t.Fatalf("expected 4th ns over quota=3 to be denied by mutator")
	}
	if resp := validator.Handle(ctx, nsCreateReq(t, ns4, ownerA, false)); resp.Allowed {
		t.Fatalf("expected 4th ns over quota=3 to be denied by validator")
	}

	// Wrong prefix belonging to another workspace -> denied!
	wrongPrefix := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "optest-iso-b-mine"}}
	if resp := mutator.Handle(ctx, nsCreateReq(t, wrongPrefix, ownerA, false)); resp.Allowed {
		t.Fatalf("expected ownerA creating optest-iso-b-mine to be denied by mutator")
	}
	if resp := validator.Handle(ctx, nsCreateReq(t, wrongPrefix, ownerA, false)); resp.Allowed {
		t.Fatalf("expected ownerA creating optest-iso-b-mine to be denied by validator")
	}

	// No workspace prefix at all or trailing hyphen only -> denied!
	for _, badName := range []string{"random-ns", "optest-iso-a", "optest-iso-a-"} {
		bad := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: badName}}
		if resp := validator.Handle(ctx, nsCreateReq(t, bad, ownerA, false)); resp.Allowed {
			t.Fatalf("expected namespace %q to be denied", badName)
		}
	}
}

func TestNamespaceWebhook_LongestPrefixMatch(t *testing.T) {
	scheme := newTestScheme(t)
	wsShort := makeAuthWorkspace("org-a", 5, "oidc:owners-short", "", "")
	wsLong := makeAuthWorkspace("org-a-prod", 5, "oidc:owners-long", "", "")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wsShort, wsLong).Build()
	tracker := NewNamespaceTracker(defaultNamespaceTTL)
	mutator := NewNamespaceMutator(c, scheme, testOperatorSA, tracker)
	validator := NewNamespaceValidator(c, scheme, testOperatorSA, tracker)
	ctx := context.Background()

	ownerShort := authenticationv1.UserInfo{Username: "short-owner", Groups: []string{"oidc:owners-short"}}
	ownerLong := authenticationv1.UserInfo{Username: "long-owner", Groups: []string{"oidc:owners-long"}}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "org-a-prod-web"}}

	// ownerShort does NOT own longest-prefix match org-a-prod -> denied.
	if resp := validator.Handle(ctx, nsCreateReq(t, ns, ownerShort, false)); resp.Allowed {
		t.Fatalf("expected owner of shorter prefix org-a to be denied creating org-a-prod-web")
	}

	// ownerLong owns org-a-prod -> allowed and tagged with org-a-prod!
	req := nsCreateReq(t, ns, ownerLong, false)
	mutResp := mutator.Handle(ctx, req)
	if !mutResp.Allowed {
		t.Fatalf("expected owner of org-a-prod to be allowed, got: %+v", mutResp.Result)
	}
	mutated := applyPatches(t, req.Object.Raw, mutResp)
	if mutated.Labels[v1.LabelWorkspace] != "org-a-prod" {
		t.Fatalf("expected tenantry.io/workspace=org-a-prod, got %q", mutated.Labels[v1.LabelWorkspace])
	}
}

func TestNamespaceWebhook_RolesCordonedDeletingAndHijack(t *testing.T) {
	scheme := newTestScheme(t)
	wsNormal := makeAuthWorkspace("ws-norm", 5, "oidc:owners", "oidc:devs", "oidc:viewers")
	wsCordoned := makeAuthWorkspace("ws-cord", 5, "oidc:owners", "", "")
	wsCordoned.Spec.Cordoned = true
	now := metav1.Now()
	wsDeleting := makeAuthWorkspace("ws-del", 5, "oidc:owners", "", "")
	wsDeleting.DeletionTimestamp = &now
	wsDeleting.Finalizers = []string{v1.WorkspaceFinalizer}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wsNormal, wsCordoned, wsDeleting).Build()
	tracker := NewNamespaceTracker(defaultNamespaceTTL)
	mutator := NewNamespaceMutator(c, scheme, testOperatorSA, tracker)
	validator := NewNamespaceValidator(c, scheme, testOperatorSA, tracker)
	ctx := context.Background()

	owner := authenticationv1.UserInfo{Username: "owner", Groups: []string{"oidc:owners"}}
	dev := authenticationv1.UserInfo{Username: "dev", Groups: []string{"oidc:devs"}}
	viewer := authenticationv1.UserInfo{Username: "viewer", Groups: []string{"oidc:viewers"}}
	outsider := authenticationv1.UserInfo{Username: "outsider", Groups: []string{"oidc:other"}}

	// Developer, Viewer, Outsider denied on CREATE.
	for _, u := range []authenticationv1.UserInfo{dev, viewer, outsider} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ws-norm-app"}}
		if resp := mutator.Handle(ctx, nsCreateReq(t, ns, u, false)); resp.Allowed {
			t.Fatalf("expected %s to be denied by mutator", u.Username)
		}
		if resp := validator.Handle(ctx, nsCreateReq(t, ns, u, false)); resp.Allowed {
			t.Fatalf("expected %s to be denied by validator", u.Username)
		}
	}

	// Cordoned workspace denied on CREATE.
	if resp := validator.Handle(ctx, nsCreateReq(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ws-cord-app"}}, owner, false)); resp.Allowed {
		t.Fatalf("expected create in cordoned workspace to be denied")
	}

	// Deleting workspace denied on CREATE.
	if resp := validator.Handle(ctx, nsCreateReq(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ws-del-app"}}, owner, false)); resp.Allowed {
		t.Fatalf("expected create in deleting workspace to be denied")
	}

	// Hijack attempts denied in both mutator and validator.
	hijacks := []*corev1.Namespace{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ws-norm-ipv6",
				Annotations: map[string]string{"cni.projectcalico.org/ipv6pools": `["other"]`},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ws-norm-ipv4",
				Annotations: map[string]string{render.AnnotationIPv4Pools: `["other-ws"]`},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-norm-wrongws",
				Labels: map[string]string{v1.LabelWorkspace: "other-ws"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-norm-psa",
				Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-norm-cordoned-label",
				Labels: map[string]string{v1.LabelCordoned: "true"},
			},
		},
	}
	for _, h := range hijacks {
		if resp := mutator.Handle(ctx, nsCreateReq(t, h, owner, false)); resp.Allowed {
			t.Fatalf("expected hijack namespace %q to be denied by mutator", h.Name)
		}
		if resp := validator.Handle(ctx, nsCreateReq(t, h, owner, false)); resp.Allowed {
			t.Fatalf("expected hijack namespace %q to be denied by validator", h.Name)
		}
	}
}

func TestNamespaceWebhook_DeleteAndPrivilegedBypass(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeAuthWorkspace("ws-deltest", 3, "oidc:owners", "oidc:devs", "oidc:viewers")
	wsCordoned := makeAuthWorkspace("ws-corddel", 3, "oidc:owners", "", "")
	wsCordoned.Spec.Cordoned = true

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, wsCordoned).Build()
	tracker := NewNamespaceTracker(defaultNamespaceTTL)
	mutator := NewNamespaceMutator(c, scheme, testOperatorSA, tracker)
	validator := NewNamespaceValidator(c, scheme, testOperatorSA, tracker)
	ctx := context.Background()

	owner := authenticationv1.UserInfo{Username: "owner", Groups: []string{"oidc:owners"}}
	dev := authenticationv1.UserInfo{Username: "dev", Groups: []string{"oidc:devs"}}

	ownedNS := makeWorkspaceNS("ws-deltest-app", ws.Name)
	cordonedNS := makeWorkspaceNS("ws-corddel-app", wsCordoned.Name)
	unlabeledNS := makeWorkspaceNS("default", "")

	// TenantOwner can delete own non-cordoned workspace's Namespace.
	if resp := validator.Handle(ctx, nsDeleteReq(t, ownedNS, owner)); !resp.Allowed {
		t.Fatalf("expected owner to delete own namespace, got: %+v", resp.Result)
	}

	// Developer cannot delete.
	if resp := validator.Handle(ctx, nsDeleteReq(t, ownedNS, dev)); resp.Allowed {
		t.Fatalf("expected developer delete to be denied")
	}

	// TenantOwner cannot delete when workspace is cordoned.
	if resp := validator.Handle(ctx, nsDeleteReq(t, cordonedNS, owner)); resp.Allowed {
		t.Fatalf("expected delete in cordoned workspace to be denied")
	}

	// TenantOwner cannot delete unlabeled namespace.
	if resp := validator.Handle(ctx, nsDeleteReq(t, unlabeledNS, owner)); resp.Allowed {
		t.Fatalf("expected delete of unlabeled namespace to be denied")
	}

	// Privileged callers bypass both CREATE (without patch) and DELETE.
	privileged := []authenticationv1.UserInfo{
		{Username: testOperatorSA},
		{Username: "system:kube-controller-manager"},
		{Username: "system:serviceaccount:kube-system:namespace-controller"},
		{Username: "admin", Groups: []string{"system:masters"}},
		{Username: "kubeadm-admin", Groups: []string{"kubeadm:cluster-admins"}},
	}
	for _, u := range privileged {
		mutResp := mutator.Handle(ctx, nsCreateReq(t, unlabeledNS, u, false))
		if !mutResp.Allowed || len(mutResp.Patches) != 0 {
			t.Fatalf("expected privileged user %q to bypass mutator without patch, got allowed=%v patches=%d", u.Username, mutResp.Allowed, len(mutResp.Patches))
		}
		if resp := validator.Handle(ctx, nsCreateReq(t, unlabeledNS, u, false)); !resp.Allowed {
			t.Fatalf("expected privileged user %q to bypass CREATE validator", u.Username)
		}
		if resp := validator.Handle(ctx, nsDeleteReq(t, cordonedNS, u)); !resp.Allowed {
			t.Fatalf("expected privileged user %q to bypass DELETE validator", u.Username)
		}
	}

	// Non-operator tenant ServiceAccount must NOT be treated as privileged.
	tenantSA := authenticationv1.UserInfo{Username: "system:serviceaccount:ws-deltest-app:default"}
	if resp := validator.Handle(ctx, nsCreateReq(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ws-deltest-evil"}}, tenantSA, false)); resp.Allowed {
		t.Fatalf("expected tenant ServiceAccount CREATE to be denied")
	}
	if resp := validator.Handle(ctx, nsDeleteReq(t, ownedNS, tenantSA)); resp.Allowed {
		t.Fatalf("expected tenant ServiceAccount DELETE to be denied")
	}
}

func TestNamespaceWebhook_ConcurrentCreatesStrictlyCapped(t *testing.T) {
	scheme := newTestScheme(t)
	ws := makeAuthWorkspace("ws-conc", 3, "oidc:owners", "", "")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	tracker := NewNamespaceTracker(5 * time.Second)
	mutator := NewNamespaceMutator(c, scheme, testOperatorSA, tracker)
	validator := NewNamespaceValidator(c, scheme, testOperatorSA, tracker)
	ctx := context.Background()

	owner := authenticationv1.UserInfo{Username: "alice", Groups: []string{"oidc:owners"}}

	const total = 50
	var allowed, denied atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range total {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ws-conc-ns-%d", idx)}}
			req := nsCreateReq(t, ns, owner, false)
			<-start

			mutResp := mutator.Handle(ctx, req)
			if !mutResp.Allowed {
				denied.Add(1)
				return
			}
			mutated := applyPatches(t, req.Object.Raw, mutResp)
			if validator.Handle(ctx, nsCreateReq(t, mutated, owner, false)).Allowed {
				allowed.Add(1)
			} else {
				denied.Add(1)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 3 {
		t.Fatalf("concurrent namespace creates allowed = %d, want exactly 3 (denied=%d)", got, denied.Load())
	}
	if got := denied.Load(); got != total-3 {
		t.Fatalf("concurrent namespace creates denied = %d, want %d", got, total-3)
	}
}

func TestRegisterWithManager_NilManager(t *testing.T) {
	if _, err := RegisterWithManager(nil, testOperatorSA); err == nil {
		t.Fatalf("expected RegisterWithManager(nil, ...) to return an error")
	}
	// Verify webhook path constants are non-empty and start with '/'.
	for _, p := range []string{PathMutateNamespace, PathValidateNamespace, PathValidateQuota} {
		if len(p) == 0 || p[0] != '/' {
			t.Fatalf("invalid webhook path %q", p)
		}
	}
}
