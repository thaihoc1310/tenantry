package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/render"
)

const (
	defaultNamespaceTTL = 3 * time.Second

	annotationIPv6Pools = "cni.projectcalico.org/ipv6pools"
)

type workspaceNamespaceState struct {
	mu       sync.Mutex
	inFlight map[string]time.Time
}

// NamespaceTracker tracks per-Workspace locks and short-TTL in-flight
// Namespace creations to enforce PlatformWorkspace.Spec.NamespaceQuota under
// concurrent self-creation requests without etcd writes.
type NamespaceTracker struct {
	ttl    time.Duration
	now    func() time.Time
	states sync.Map // map[string]*workspaceNamespaceState
}

// NewNamespaceTracker creates a NamespaceTracker with the given TTL.
// A non-positive TTL defaults to 3 seconds.
func NewNamespaceTracker(ttl time.Duration) *NamespaceTracker {
	if ttl <= 0 {
		ttl = defaultNamespaceTTL
	}
	return &NamespaceTracker{
		ttl: ttl,
		now: time.Now,
	}
}

func (t *NamespaceTracker) stateFor(wsName string) *workspaceNamespaceState {
	if v, ok := t.states.Load(wsName); ok {
		return v.(*workspaceNamespaceState)
	}
	st := &workspaceNamespaceState{inFlight: make(map[string]time.Time)}
	actual, _ := t.states.LoadOrStore(wsName, st)
	return actual.(*workspaceNamespaceState)
}

// Confirm evicts an in-flight Namespace creation once it is observed in the
// informer cache.
func (t *NamespaceTracker) Confirm(wsName, nsName string) {
	if t == nil || wsName == "" || nsName == "" {
		return
	}
	v, ok := t.states.Load(wsName)
	if !ok {
		return
	}
	st := v.(*workspaceNamespaceState)
	st.mu.Lock()
	delete(st.inFlight, nsName)
	st.mu.Unlock()
}

// NamespaceMutator handles /mutate-v1-namespace for Namespace CREATE.
// For non-privileged callers, it verifies workspace prefix ownership,
// cordoned/deleting state, metadata integrity, and namespace quota, then
// injects all platform labels and annotations onto the Namespace.
type NamespaceMutator struct {
	reader     client.Reader
	decoder    admission.Decoder
	operatorSA string
	tracker    *NamespaceTracker
}

// NewNamespaceMutator builds a cache-backed Namespace CREATE mutating handler.
func NewNamespaceMutator(reader client.Reader, scheme *runtime.Scheme, operatorSA string, tracker *NamespaceTracker) *NamespaceMutator {
	if tracker == nil {
		tracker = NewNamespaceTracker(defaultNamespaceTTL)
	}
	return &NamespaceMutator{
		reader:     reader,
		decoder:    admission.NewDecoder(scheme),
		operatorSA: operatorSA,
		tracker:    tracker,
	}
}

// Handle mutates tenant-created Namespaces with all Workspace labels and
// annotations from render.NativeNamespaceLabels and render.NativeNamespaceAnnotations.
func (m *NamespaceMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create || req.SubResource != "" {
		return admission.Allowed("")
	}
	if isPrivileged(req.UserInfo, m.operatorSA) {
		return admission.Allowed("")
	}

	var ns corev1.Namespace
	if err := m.decoder.Decode(req, &ns); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	ws, denyResp, ok := authorizeNamespaceCreate(ctx, m.reader, req, &ns)
	if !ok {
		return denyResp
	}

	// Read-only quota check during mutation (reservation happens in the
	// validating webhook so mutate->validate does not self-collide).
	if denyResp, ok := checkNamespaceQuota(ctx, m.reader, m.tracker, ws, effectiveNamespaceName(&ns, req), false, true); !ok {
		return denyResp
	}

	expectedLabels := render.NativeNamespaceLabels(ws)
	expectedAnnotations := render.NativeNamespaceAnnotations(ws)

	mutated := ns.DeepCopy()
	if mutated.Labels == nil {
		mutated.Labels = make(map[string]string, len(expectedLabels))
	}
	maps.Copy(mutated.Labels, expectedLabels)

	if mutated.Annotations == nil {
		mutated.Annotations = make(map[string]string, len(expectedAnnotations))
	}
	maps.Copy(mutated.Annotations, expectedAnnotations)

	mutatedRaw, err := json.Marshal(mutated)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, mutatedRaw)
}

// NamespaceValidator handles /validate-v1-namespace for Namespace CREATE and DELETE.
type NamespaceValidator struct {
	reader     client.Reader
	decoder    admission.Decoder
	operatorSA string
	tracker    *NamespaceTracker
}

// NewNamespaceValidator builds a cache-backed Namespace CREATE/DELETE validating handler.
func NewNamespaceValidator(reader client.Reader, scheme *runtime.Scheme, operatorSA string, tracker *NamespaceTracker) *NamespaceValidator {
	if tracker == nil {
		tracker = NewNamespaceTracker(defaultNamespaceTTL)
	}
	return &NamespaceValidator{
		reader:     reader,
		decoder:    admission.NewDecoder(scheme),
		operatorSA: operatorSA,
		tracker:    tracker,
	}
}

// Handle validates Namespace CREATE and DELETE requests for non-privileged callers.
func (v *NamespaceValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.SubResource != "" {
		return admission.Allowed("")
	}
	if isPrivileged(req.UserInfo, v.operatorSA) {
		return admission.Allowed("")
	}

	switch req.Operation {
	case admissionv1.Create:
		return v.handleCreate(ctx, req)
	case admissionv1.Delete:
		return v.handleDelete(ctx, req)
	default:
		return admission.Allowed("")
	}
}

func (v *NamespaceValidator) handleCreate(ctx context.Context, req admission.Request) admission.Response {
	var ns corev1.Namespace
	if err := v.decoder.Decode(req, &ns); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	ws, denyResp, ok := authorizeNamespaceCreate(ctx, v.reader, req, &ns)
	if !ok {
		return denyResp
	}

	if denyResp, ok := checkNamespaceQuota(ctx, v.reader, v.tracker, ws, effectiveNamespaceName(&ns, req), true, isDryRun(req)); !ok {
		return denyResp
	}
	return admission.Allowed("")
}

func (v *NamespaceValidator) handleDelete(ctx context.Context, req admission.Request) admission.Response {
	var ns corev1.Namespace
	if err := v.decoder.DecodeRaw(req.OldObject, &ns); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	wsName := ns.Labels[v1.LabelWorkspace]
	if wsName == "" {
		return admission.Denied("namespace is not owned by a workspace")
	}

	var ws v1.PlatformWorkspace
	if err := v.reader.Get(ctx, client.ObjectKey{Name: wsName}, &ws); err != nil {
		if apierrors.IsNotFound(err) {
			return admission.Denied(fmt.Sprintf("workspace %q not found", wsName))
		}
		return admission.Errored(http.StatusInternalServerError, err)
	}

	if ws.Spec.Cordoned {
		return admission.Denied(fmt.Sprintf("workspace %q is cordoned", ws.Name))
	}
	if !isTenantOwner(&ws, req.UserInfo) {
		return admission.Denied(fmt.Sprintf("caller is not a TenantOwner of workspace %q", ws.Name))
	}
	return admission.Allowed("")
}

func authorizeNamespaceCreate(ctx context.Context, reader client.Reader, req admission.Request, ns *corev1.Namespace) (*v1.PlatformWorkspace, admission.Response, bool) {
	nsName := effectiveNamespaceName(ns, req)

	var wsList v1.PlatformWorkspaceList
	if err := reader.List(ctx, &wsList); err != nil {
		return nil, admission.Errored(http.StatusInternalServerError, err), false
	}

	ws := findMatchingWorkspace(wsList.Items, nsName)
	if ws == nil {
		return nil, admission.Denied("namespace name must start with an owned workspace prefix"), false
	}

	if !ws.DeletionTimestamp.IsZero() {
		return nil, admission.Denied(fmt.Sprintf("workspace %q is being deleted", ws.Name)), false
	}
	if ws.Spec.Cordoned {
		return nil, admission.Denied(fmt.Sprintf("workspace %q is cordoned", ws.Name)), false
	}
	if !isTenantOwner(ws, req.UserInfo) {
		return nil, admission.Denied(fmt.Sprintf("caller is not a TenantOwner of workspace %q", ws.Name)), false
	}
	if reason := validateNamespaceMetadata(ns, ws); reason != "" {
		return nil, admission.Denied(reason), false
	}
	return ws, admission.Response{}, true
}

func checkNamespaceQuota(
	ctx context.Context,
	reader client.Reader,
	tracker *NamespaceTracker,
	ws *v1.PlatformWorkspace,
	nsName string,
	reserve bool,
	dryRun bool,
) (admission.Response, bool) {
	if ws.Spec.NamespaceQuota <= 0 {
		return admission.Response{}, true
	}

	st := tracker.stateFor(ws.Name)
	st.mu.Lock()
	defer st.mu.Unlock()

	var nsList corev1.NamespaceList
	if err := reader.List(ctx, &nsList, client.MatchingLabels{v1.LabelWorkspace: ws.Name}); err != nil {
		return admission.Errored(http.StatusInternalServerError, err), false
	}

	cached := make(map[string]struct{}, len(nsList.Items))
	for i := range nsList.Items {
		cached[nsList.Items[i].Name] = struct{}{}
	}
	count := len(cached)

	now := tracker.now()
	for name, expiresAt := range st.inFlight {
		if !expiresAt.After(now) {
			delete(st.inFlight, name)
			continue
		}
		if _, inCache := cached[name]; inCache {
			delete(st.inFlight, name)
			continue
		}
		if name == nsName {
			continue
		}
		count++
	}

	if count >= int(ws.Spec.NamespaceQuota) {
		return admission.Denied(fmt.Sprintf(
			"workspace %q namespace quota exceeded (%d/%d)",
			ws.Name, count, ws.Spec.NamespaceQuota,
		)), false
	}

	if reserve && !dryRun && nsName != "" {
		st.inFlight[nsName] = now.Add(tracker.ttl)
	}
	return admission.Response{}, true
}

func effectiveNamespaceName(ns *corev1.Namespace, req admission.Request) string {
	if ns.Name != "" {
		return ns.Name
	}
	return req.Name
}

// isPrivileged reports whether the caller bypasses tenant Namespace admission
// checks: the operator ServiceAccount, kube-system ServiceAccounts, built-in
// Kubernetes system:* identities (excluding tenant ServiceAccounts), or
// cluster-admin groups. Mirrors webhook.yaml matchConditions.
func isPrivileged(userInfo authenticationv1.UserInfo, operatorSA string) bool {
	if operatorSA != "" && userInfo.Username == operatorSA {
		return true
	}
	if strings.HasPrefix(userInfo.Username, "system:serviceaccount:kube-system:") {
		return true
	}
	if strings.HasPrefix(userInfo.Username, "system:") && !strings.HasPrefix(userInfo.Username, "system:serviceaccount:") {
		return true
	}
	return slices.Contains(userInfo.Groups, "system:masters") ||
		slices.Contains(userInfo.Groups, "kubeadm:cluster-admins")
}

// findMatchingWorkspace selects the PlatformWorkspace with the longest name
// whose "<ws.Name>-" prefix matches nsName with at least one suffix character.
func findMatchingWorkspace(workspaces []v1.PlatformWorkspace, nsName string) *v1.PlatformWorkspace {
	var best *v1.PlatformWorkspace
	for i := range workspaces {
		ws := &workspaces[i]
		prefix := ws.Name + "-"
		if strings.HasPrefix(nsName, prefix) && len(nsName) > len(prefix) {
			if best == nil || len(ws.Name) > len(best.Name) {
				best = ws
			}
		}
	}
	return best
}

func isTenantOwner(ws *v1.PlatformWorkspace, userInfo authenticationv1.UserInfo) bool {
	for _, b := range ws.Spec.AccessBindings {
		if b.Role == v1.RoleTenantOwner && b.GroupSubject != "" && slices.Contains(userInfo.Groups, b.GroupSubject) {
			return true
		}
	}
	return false
}

// reservedPlatformLabels are managed labels that may be absent on some
// Workspaces (e.g. non-cordoned, no network, or Dedicated mode) and must never
// be forged by a tenant.
var reservedPlatformLabels = []string{
	v1.LabelCordoned,
	v1.LabelComputePool,
	render.LabelNetwork,
	render.LabelCapsuleTenant,
}

// validateNamespaceMetadata rejects forbidden annotations (such as Calico IPv6
// pools) and any attempt to hijack or forge platform labels/annotations.
func validateNamespaceMetadata(ns *corev1.Namespace, ws *v1.PlatformWorkspace) string {
	expectedLabels := render.NativeNamespaceLabels(ws)
	expectedAnnotations := render.NativeNamespaceAnnotations(ws)

	if _, exists := ns.Annotations[annotationIPv6Pools]; exists {
		return fmt.Sprintf("annotation %q is not allowed", annotationIPv6Pools)
	}
	if val, exists := ns.Annotations[render.AnnotationIPv4Pools]; exists {
		expected, ok := expectedAnnotations[render.AnnotationIPv4Pools]
		if !ok || val != expected {
			return fmt.Sprintf("annotation %q cannot be set to a different pool", render.AnnotationIPv4Pools)
		}
	}
	if val, exists := ns.Annotations[v1.AnnotationAllowedStorageClasses]; exists {
		expected, ok := expectedAnnotations[v1.AnnotationAllowedStorageClasses]
		if !ok || val != expected {
			return fmt.Sprintf("annotation %q cannot be modified", v1.AnnotationAllowedStorageClasses)
		}
	}

	annKeys := sortedKeys(expectedAnnotations)
	for _, k := range annKeys {
		if val, exists := ns.Annotations[k]; exists && val != expectedAnnotations[k] {
			return fmt.Sprintf("annotation %q does not match workspace %q", k, ws.Name)
		}
	}

	labelKeys := sortedKeys(expectedLabels)
	for _, k := range labelKeys {
		if val, exists := ns.Labels[k]; exists && val != expectedLabels[k] {
			return fmt.Sprintf("label %q does not match workspace %q", k, ws.Name)
		}
	}

	for _, k := range reservedPlatformLabels {
		if _, expected := expectedLabels[k]; expected {
			continue
		}
		if _, exists := ns.Labels[k]; exists {
			return fmt.Sprintf("label %q is reserved and cannot be set", k)
		}
	}

	return ""
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
