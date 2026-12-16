package webhook

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
	"github.com/thaihoc1310/tenantry/operator/internal/subreconciler"
)

const (
	// defaultQuotaTTL is how long an admitted Pod/PVC reservation stays in the
	// in-flight table if no informer Add event confirms it earlier.
	defaultQuotaTTL = 2 * time.Second

	resRequestsCPU            = string(corev1.ResourceRequestsCPU)
	resRequestsMemory         = string(corev1.ResourceRequestsMemory)
	resLimitsCPU              = string(corev1.ResourceLimitsCPU)
	resLimitsMemory           = string(corev1.ResourceLimitsMemory)
	resPods                   = string(corev1.ResourcePods)
	resRequestsStorage        = string(corev1.ResourceRequestsStorage)
	resPersistentVolumeClaims = string(corev1.ResourcePersistentVolumeClaims)
)

type reservationKind uint8

const (
	kindPod reservationKind = iota + 1
	kindPodResize
	kindPVC
	kindPVCUpdate
)

type quotaReservation struct {
	id              string
	kind            reservationKind
	typedKey        string
	nsName          string
	uid             string
	resources       map[string]resource.Quantity
	targetStorage   resource.Quantity            // populated for kindPVCUpdate
	targetResources map[string]resource.Quantity // populated for kindPodResize
	expiresAt       time.Time
}

type workspaceQuotaState struct {
	mu       sync.Mutex
	inFlight map[string]*quotaReservation
}

// QuotaTracker tracks per-Workspace locks and short-TTL in-flight resource
// reservations so concurrent Pod/PVC admissions across Namespaces of the same
// Workspace are serialized without a global lock or etcd writes.
type QuotaTracker struct {
	ttl    time.Duration
	now    func() time.Time
	states sync.Map // map[string]*workspaceQuotaState
	seq    atomic.Uint64
}

// NewQuotaTracker creates a QuotaTracker with the given reservation TTL.
// A non-positive TTL defaults to 2 seconds.
func NewQuotaTracker(ttl time.Duration) *QuotaTracker {
	if ttl <= 0 {
		ttl = defaultQuotaTTL
	}
	return &QuotaTracker{
		ttl: ttl,
		now: time.Now,
	}
}

func (t *QuotaTracker) stateFor(wsName string) *workspaceQuotaState {
	if v, ok := t.states.Load(wsName); ok {
		return v.(*workspaceQuotaState)
	}
	st := &workspaceQuotaState{inFlight: make(map[string]*quotaReservation)}
	actual, _ := t.states.LoadOrStore(wsName, st)
	return actual.(*workspaceQuotaState)
}

func (t *QuotaTracker) nextID(prefix string) string {
	return fmt.Sprintf("%s#%d", prefix, t.seq.Add(1))
}

func podTypedKey(namespace, name string) string {
	return "pod/" + namespace + "/" + name
}

func podResizeTypedKey(namespace, name string) string {
	return "pod-resize/" + namespace + "/" + name
}

func pvcTypedKey(namespace, name string) string {
	return "pvc/" + namespace + "/" + name
}

func pvcUpdateTypedKey(namespace, name string) string {
	return "pvc-update/" + namespace + "/" + name
}

// Confirm evicts any in-flight reservation for wsName matching key (which may
// be "namespace/name", a typed key like "pod/ns/name" or "pvc/ns/name", a UID,
// or a reservation ID). Informer Add event handlers call this once an admitted
// Pod or PVC appears in the cache.
func (t *QuotaTracker) Confirm(wsName, key string) {
	if t == nil || wsName == "" || key == "" {
		return
	}
	v, ok := t.states.Load(wsName)
	if !ok {
		return
	}
	st := v.(*workspaceQuotaState)
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, r := range st.inFlight {
		if r.id == key || r.typedKey == key || (r.uid != "" && r.uid == key) {
			delete(st.inFlight, id)
			continue
		}
		if r.kind != kindPVCUpdate && r.kind != kindPodResize && r.nsName != "" && r.nsName == key {
			delete(st.inFlight, id)
		}
	}
}

// ConfirmPod immediately evicts an in-flight Pod reservation once the Pod is
// observed in the informer cache.
func (t *QuotaTracker) ConfirmPod(wsName, namespace, name string) {
	if namespace == "" || name == "" {
		return
	}
	t.Confirm(wsName, podTypedKey(namespace, name))
}

// ConfirmPVC immediately evicts an in-flight PVC create reservation once the
// PVC is observed in the informer cache.
func (t *QuotaTracker) ConfirmPVC(wsName, namespace, name string) {
	if namespace == "" || name == "" {
		return
	}
	t.Confirm(wsName, pvcTypedKey(namespace, name))
}

// QuotaValidator enforces shared Workspace resource quotas on Pod CREATE,
// Pod resize (pods/resize UPDATE), and PersistentVolumeClaim CREATE/UPDATE
// using cached reads on the hot path, with an optional apiReader fallback ONLY
// on cache misses (fail-closed if unresolved).
type QuotaValidator struct {
	reader    client.Reader
	apiReader client.Reader
	decoder   admission.Decoder
	tracker   *QuotaTracker
}

// NewQuotaValidator builds a cache-backed shared quota admission handler.
// apiReader is optional; when non-nil it is consulted ONLY when a Namespace or
// PlatformWorkspace Get returns NotFound in the informer cache.
func NewQuotaValidator(reader, apiReader client.Reader, scheme *runtime.Scheme, tracker *QuotaTracker) *QuotaValidator {
	if tracker == nil {
		tracker = NewQuotaTracker(defaultQuotaTTL)
	}
	if apiReader == nil {
		apiReader = reader
	}
	return &QuotaValidator{
		reader:    reader,
		apiReader: apiReader,
		decoder:   admission.NewDecoder(scheme),
		tracker:   tracker,
	}
}

// Handle enforces PlatformWorkspace.Spec.Resources across all Namespaces of a
// Workspace for Pod CREATE, pods/resize UPDATE, and PersistentVolumeClaim
// CREATE/UPDATE.
func (v *QuotaValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Kind.Group != "" {
		return admission.Allowed("")
	}

	switch req.Kind.Kind {
	case "Pod":
		if req.SubResource == "resize" && req.Operation == admissionv1.Update {
			return v.handlePodResize(ctx, req)
		}
		if req.SubResource != "" || req.Operation != admissionv1.Create {
			return admission.Allowed("")
		}
		return v.handlePodCreate(ctx, req)
	case "PersistentVolumeClaim":
		if req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
			return admission.Allowed("")
		}
		return v.handlePVC(ctx, req)
	default:
		return admission.Allowed("")
	}
}

func (v *QuotaValidator) handlePodCreate(ctx context.Context, req admission.Request) admission.Response {
	var pod corev1.Pod
	if err := v.decoder.Decode(req, &pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if isTerminalPod(&pod) {
		return admission.Allowed("")
	}

	nsName := req.Namespace
	if nsName == "" {
		nsName = pod.Namespace
	}
	if nsName == "" {
		return admission.Allowed("")
	}

	ws, resp, ok := v.lookupWorkspaceForNamespace(ctx, nsName)
	if !ok {
		return resp
	}

	requested := PodResources(&pod)
	if !hasConstrainedRequest(ws.Spec.Resources, requested) {
		return admission.Allowed("")
	}

	name := pod.Name
	if name == "" {
		name = req.Name
	}
	var objNSName, typedKey string
	if name != "" {
		objNSName = nsName + "/" + name
		typedKey = podTypedKey(nsName, name)
	}

	return v.admit(ctx, ws, nsName, admitInput{
		kind:      kindPod,
		typedKey:  typedKey,
		nsName:    objNSName,
		uid:       string(pod.UID),
		reqUID:    string(req.UID),
		requested: requested,
		dryRun:    isDryRun(req),
	})
}

func (v *QuotaValidator) handlePodResize(ctx context.Context, req admission.Request) admission.Response {
	var newPod, oldPod corev1.Pod
	if err := v.decoder.Decode(req, &newPod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if err := v.decoder.DecodeRaw(req.OldObject, &oldPod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if isTerminalPod(&newPod) {
		return admission.Allowed("")
	}

	nsName := req.Namespace
	if nsName == "" {
		nsName = newPod.Namespace
	}
	if nsName == "" {
		return admission.Allowed("")
	}

	newRes := PodResources(&newPod)
	oldRes := PodResources(&oldPod)
	delta := make(map[string]resource.Quantity)
	targetRes := make(map[string]resource.Quantity)
	for _, k := range []string{resRequestsCPU, resRequestsMemory, resLimitsCPU, resLimitsMemory} {
		nq := newRes[k]
		oq := oldRes[k]
		d := nq.DeepCopy()
		d.Sub(oq)
		if d.Sign() > 0 {
			delta[k] = d
			targetRes[k] = nq.DeepCopy()
		}
	}
	if len(delta) == 0 {
		// Shrinking or unchanged in-place resize never consumes additional quota.
		return admission.Allowed("")
	}

	ws, resp, ok := v.lookupWorkspaceForNamespace(ctx, nsName)
	if !ok {
		return resp
	}
	if !hasConstrainedRequest(ws.Spec.Resources, delta) {
		return admission.Allowed("")
	}

	name := newPod.Name
	if name == "" {
		name = req.Name
	}
	var objNSName, typedKey string
	if name != "" {
		objNSName = nsName + "/" + name
		typedKey = podResizeTypedKey(nsName, name)
	}

	return v.admit(ctx, ws, nsName, admitInput{
		kind:            kindPodResize,
		typedKey:        typedKey,
		nsName:          objNSName,
		uid:             string(newPod.UID),
		reqUID:          string(req.UID),
		requested:       delta,
		targetResources: targetRes,
		dryRun:          isDryRun(req),
	})
}

func (v *QuotaValidator) handlePVC(ctx context.Context, req admission.Request) admission.Response {
	var pvc corev1.PersistentVolumeClaim
	if err := v.decoder.Decode(req, &pvc); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	nsName := req.Namespace
	if nsName == "" {
		nsName = pvc.Namespace
	}
	if nsName == "" {
		return admission.Allowed("")
	}

	requested := make(map[string]resource.Quantity)
	var kind reservationKind
	var targetStorage resource.Quantity

	if req.Operation == admissionv1.Create {
		kind = kindPVC
		storage := pvcStorage(&pvc)
		if storage.Sign() > 0 {
			requested[resRequestsStorage] = storage
		}
		requested[resPersistentVolumeClaims] = *resource.NewQuantity(1, resource.DecimalSI)
	} else {
		kind = kindPVCUpdate
		var oldPVC corev1.PersistentVolumeClaim
		if err := v.decoder.DecodeRaw(req.OldObject, &oldPVC); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		newStorage := pvcStorage(&pvc)
		oldStorage := pvcStorage(&oldPVC)
		delta := newStorage.DeepCopy()
		delta.Sub(oldStorage)
		if delta.Sign() <= 0 {
			// Shrinking or unchanged storage never consumes additional quota.
			return admission.Allowed("")
		}
		requested[resRequestsStorage] = delta
		targetStorage = newStorage
	}

	ws, resp, ok := v.lookupWorkspaceForNamespace(ctx, nsName)
	if !ok {
		return resp
	}
	if !hasConstrainedRequest(ws.Spec.Resources, requested) {
		return admission.Allowed("")
	}

	name := pvc.Name
	if name == "" {
		name = req.Name
	}
	var objNSName, typedKey string
	if name != "" {
		objNSName = nsName + "/" + name
		if kind == kindPVC {
			typedKey = pvcTypedKey(nsName, name)
		} else {
			typedKey = pvcUpdateTypedKey(nsName, name)
		}
	}

	return v.admit(ctx, ws, nsName, admitInput{
		kind:          kind,
		typedKey:      typedKey,
		nsName:        objNSName,
		uid:           string(pvc.UID),
		reqUID:        string(req.UID),
		requested:     requested,
		targetStorage: targetStorage,
		dryRun:        isDryRun(req),
	})
}

func (v *QuotaValidator) lookupWorkspaceForNamespace(ctx context.Context, nsName string) (*v1.PlatformWorkspace, admission.Response, bool) {
	var ns corev1.Namespace
	err := v.reader.Get(ctx, client.ObjectKey{Name: nsName}, &ns)
	if apierrors.IsNotFound(err) && v.apiReader != nil && v.apiReader != v.reader {
		err = v.apiReader.Get(ctx, client.ObjectKey{Name: nsName}, &ns)
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, admission.Denied(fmt.Sprintf("namespace %q not found; cannot verify workspace quota", nsName)), false
		}
		return nil, admission.Denied(fmt.Sprintf("failed to resolve namespace %q for workspace quota check: %v", nsName, err)), false
	}

	wsName := ns.Labels[v1.LabelWorkspace]
	if wsName == "" {
		return nil, admission.Allowed(""), false
	}

	var ws v1.PlatformWorkspace
	err = v.reader.Get(ctx, client.ObjectKey{Name: wsName}, &ws)
	if apierrors.IsNotFound(err) && v.apiReader != nil && v.apiReader != v.reader {
		err = v.apiReader.Get(ctx, client.ObjectKey{Name: wsName}, &ws)
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, admission.Denied(fmt.Sprintf("workspace %q for namespace %q not found; cannot verify quota", wsName, nsName)), false
		}
		return nil, admission.Denied(fmt.Sprintf("failed to resolve workspace %q for namespace %q: %v", wsName, nsName, err)), false
	}
	if len(ws.Spec.Resources) == 0 {
		return nil, admission.Allowed(""), false
	}
	return &ws, admission.Response{}, true
}

type admitInput struct {
	kind            reservationKind
	typedKey        string
	nsName          string
	uid             string
	reqUID          string
	requested       map[string]resource.Quantity
	targetStorage   resource.Quantity
	targetResources map[string]resource.Quantity
	dryRun          bool
}

func (v *QuotaValidator) admit(ctx context.Context, ws *v1.PlatformWorkspace, targetNS string, in admitInput) admission.Response {
	st := v.tracker.stateFor(ws.Name)
	st.mu.Lock()
	defer st.mu.Unlock()

	var nsList corev1.NamespaceList
	if err := v.reader.List(ctx, &nsList, client.MatchingLabels{v1.LabelWorkspace: ws.Name}); err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	namespaces := make([]string, 0, len(nsList.Items)+1)
	seenNS := make(map[string]struct{}, len(nsList.Items)+1)
	for i := range nsList.Items {
		n := nsList.Items[i].Name
		seenNS[n] = struct{}{}
		namespaces = append(namespaces, n)
	}
	if _, ok := seenNS[targetNS]; !ok {
		namespaces = append(namespaces, targetNS)
	}

	used := make(map[string]resource.Quantity)
	var cachedPodNames, cachedPodUIDs map[string]struct{}
	var cachedPodResources map[string]map[string]resource.Quantity
	var cachedPVCStorage map[string]resource.Quantity
	var cachedPVCUIDs map[string]struct{}

	isPodOp := in.kind == kindPod || in.kind == kindPodResize
	if isPodOp {
		cachedPodNames = make(map[string]struct{})
		cachedPodUIDs = make(map[string]struct{})
		cachedPodResources = make(map[string]map[string]resource.Quantity)
		for _, n := range namespaces {
			var podList corev1.PodList
			if err := v.reader.List(ctx, &podList, client.InNamespace(n)); err != nil {
				return admission.Errored(http.StatusInternalServerError, err)
			}
			for i := range podList.Items {
				p := &podList.Items[i]
				if isTerminalPod(p) {
					continue
				}
				podRes := PodResources(p)
				key := p.Namespace + "/" + p.Name
				cachedPodNames[key] = struct{}{}
				cachedPodResources[key] = podRes
				if p.UID != "" {
					cachedPodUIDs[string(p.UID)] = struct{}{}
				}
				addQuantities(used, podRes)
			}
		}
	} else {
		cachedPVCStorage = make(map[string]resource.Quantity)
		cachedPVCUIDs = make(map[string]struct{})
		for _, n := range namespaces {
			var pvcList corev1.PersistentVolumeClaimList
			if err := v.reader.List(ctx, &pvcList, client.InNamespace(n)); err != nil {
				return admission.Errored(http.StatusInternalServerError, err)
			}
			for i := range pvcList.Items {
				p := &pvcList.Items[i]
				if p.Status.Phase == corev1.ClaimLost {
					continue
				}
				storage := pvcStorage(p)
				cachedPVCStorage[p.Namespace+"/"+p.Name] = storage
				if p.UID != "" {
					cachedPVCUIDs[string(p.UID)] = struct{}{}
				}
				if storage.Sign() > 0 {
					addQuantity(used, resRequestsStorage, storage)
				}
				addQuantity(used, resPersistentVolumeClaims, *resource.NewQuantity(1, resource.DecimalSI))
			}
		}
	}

	now := v.tracker.now()
	inFlightSum := make(map[string]resource.Quantity)
	for id, entry := range st.inFlight {
		if !entry.expiresAt.After(now) {
			delete(st.inFlight, id)
			continue
		}
		switch entry.kind {
		case kindPod:
			if !isPodOp {
				continue
			}
			if isPresent(entry.nsName, cachedPodNames) || isPresent(entry.uid, cachedPodUIDs) {
				delete(st.inFlight, id)
				continue
			}
			if in.kind == kindPod && in.typedKey != "" && entry.typedKey == in.typedKey {
				// Retry or duplicate CREATE for the same ns/name; only one
				// can exist in etcd, so do not double-count against itself.
				continue
			}
			addQuantities(inFlightSum, entry.resources)
		case kindPodResize:
			if !isPodOp {
				continue
			}
			if cachedRes, ok := cachedPodResources[entry.nsName]; ok {
				allCaughtUp := true
				for k, targetQty := range entry.targetResources {
					cachedQty := cachedRes[k]
					if cachedQty.Cmp(targetQty) < 0 {
						allCaughtUp = false
						unreflected := targetQty.DeepCopy()
						unreflected.Sub(cachedQty)
						addQuantity(inFlightSum, k, unreflected)
					}
				}
				if allCaughtUp {
					delete(st.inFlight, id)
				}
			} else {
				addQuantities(inFlightSum, entry.resources)
			}
		case kindPVC:
			if isPodOp {
				continue
			}
			if _, ok := cachedPVCStorage[entry.nsName]; (entry.nsName != "" && ok) || isPresent(entry.uid, cachedPVCUIDs) {
				delete(st.inFlight, id)
				continue
			}
			if in.kind == kindPVC && in.typedKey != "" && entry.typedKey == in.typedKey {
				continue
			}
			addQuantities(inFlightSum, entry.resources)
		case kindPVCUpdate:
			if isPodOp {
				continue
			}
			if cachedQty, ok := cachedPVCStorage[entry.nsName]; ok {
				if cachedQty.Cmp(entry.targetStorage) >= 0 {
					delete(st.inFlight, id)
					continue
				}
				unreflected := entry.targetStorage.DeepCopy()
				unreflected.Sub(cachedQty)
				addQuantity(inFlightSum, resRequestsStorage, unreflected)
			} else {
				addQuantities(inFlightSum, entry.resources)
			}
		}
	}

	// Check every constrained quota key in deterministic sorted order.
	keys := make([]string, 0, len(ws.Spec.Resources))
	for k := range ws.Spec.Resources {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, quotaKey := range keys {
		canonical := canonicalQuotaKey(quotaKey)
		reqQty, ok := in.requested[canonical]
		if !ok || reqQty.Sign() <= 0 {
			continue
		}
		hard := ws.Spec.Resources[quotaKey]

		current := used[canonical].DeepCopy()
		if inflightQty, hasInFlight := inFlightSum[canonical]; hasInFlight {
			addToQuantity(&current, inflightQty)
		}
		projected := current.DeepCopy()
		addToQuantity(&projected, reqQty)

		if projected.Cmp(hard) > 0 {
			return admission.Denied(fmt.Sprintf(
				"workspace %q quota exceeded for %s: used %s, requested %s, limit %s",
				ws.Name, quotaKey, current.String(), reqQty.String(), hard.String(),
			))
		}
	}

	if !in.dryRun {
		v.recordReservationLocked(st, in, now)
	}
	return admission.Allowed("")
}

func (v *QuotaValidator) recordReservationLocked(st *workspaceQuotaState, in admitInput, now time.Time) {
	expiresAt := now.Add(v.tracker.ttl)

	if in.kind == kindPodResize {
		id := in.typedKey
		if id == "" {
			id = v.reservationID("pod-resize", in.reqUID)
		}
		if existing, ok := st.inFlight[id]; ok && existing.expiresAt.After(now) {
			if existing.targetResources == nil {
				existing.targetResources = make(map[string]resource.Quantity, len(in.targetResources))
			}
			for k, q := range in.targetResources {
				if prev, exists := existing.targetResources[k]; !exists || q.Cmp(prev) > 0 {
					existing.targetResources[k] = q.DeepCopy()
				}
			}
			addQuantities(existing.resources, in.requested)
			existing.expiresAt = expiresAt
			return
		}
		st.inFlight[id] = &quotaReservation{
			id:              id,
			kind:            kindPodResize,
			typedKey:        in.typedKey,
			nsName:          in.nsName,
			uid:             in.uid,
			resources:       cloneQuantities(in.requested),
			targetResources: cloneQuantities(in.targetResources),
			expiresAt:       expiresAt,
		}
		return
	}

	if in.kind == kindPVCUpdate {
		id := in.typedKey
		if id == "" {
			id = v.reservationID("pvc-update", in.reqUID)
		}
		if existing, ok := st.inFlight[id]; ok && existing.expiresAt.After(now) {
			if in.targetStorage.Cmp(existing.targetStorage) > 0 {
				existing.targetStorage = in.targetStorage.DeepCopy()
			}
			addQuantities(existing.resources, in.requested)
			existing.expiresAt = expiresAt
			return
		}
		st.inFlight[id] = &quotaReservation{
			id:            id,
			kind:          kindPVCUpdate,
			typedKey:      in.typedKey,
			nsName:        in.nsName,
			uid:           in.uid,
			resources:     cloneQuantities(in.requested),
			targetStorage: in.targetStorage.DeepCopy(),
			expiresAt:     expiresAt,
		}
		return
	}

	id := in.typedKey
	if id == "" {
		prefix := "pod"
		if in.kind == kindPVC {
			prefix = "pvc"
		}
		id = v.reservationID(prefix, in.reqUID)
	}
	if existing, ok := st.inFlight[id]; ok && existing.expiresAt.After(now) {
		for k, q := range in.requested {
			if prev, exists := existing.resources[k]; !exists || q.Cmp(prev) > 0 {
				existing.resources[k] = q.DeepCopy()
			}
		}
		if in.uid != "" {
			existing.uid = in.uid
		}
		existing.expiresAt = expiresAt
		return
	}
	st.inFlight[id] = &quotaReservation{
		id:        id,
		kind:      in.kind,
		typedKey:  in.typedKey,
		nsName:    in.nsName,
		uid:       in.uid,
		resources: cloneQuantities(in.requested),
		expiresAt: expiresAt,
	}
}

func (v *QuotaValidator) reservationID(prefix, reqUID string) string {
	if reqUID != "" {
		return prefix + "/" + reqUID
	}
	return v.tracker.nextID(prefix)
}

// PodResources returns the same quota footprint used for Workspace usage.
func PodResources(pod *corev1.Pod) map[string]resource.Quantity {
	return subreconciler.PodResourceUsage(pod)
}

func pvcStorage(pvc *corev1.PersistentVolumeClaim) resource.Quantity {
	if pvc == nil || pvc.Spec.Resources.Requests == nil {
		return resource.Quantity{}
	}
	q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return resource.Quantity{}
	}
	return q.DeepCopy()
}

func isTerminalPod(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

func canonicalQuotaKey(k string) string {
	switch k {
	case string(corev1.ResourceCPU):
		return resRequestsCPU
	case string(corev1.ResourceMemory):
		return resRequestsMemory
	default:
		return k
	}
}

func hasConstrainedRequest(hard v1.ResourceList, requested map[string]resource.Quantity) bool {
	for k := range hard {
		if q, ok := requested[canonicalQuotaKey(k)]; ok && q.Sign() > 0 {
			return true
		}
	}
	return false
}

func isDryRun(req admission.Request) bool {
	return req.DryRun != nil && *req.DryRun
}

func isPresent(key string, set map[string]struct{}) bool {
	if key == "" {
		return false
	}
	_, ok := set[key]
	return ok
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

func addQuantity(dst map[string]resource.Quantity, key string, q resource.Quantity) {
	if q.IsZero() {
		return
	}
	cur := dst[key].DeepCopy()
	addToQuantity(&cur, q)
	dst[key] = cur
}

func addQuantities(dst, src map[string]resource.Quantity) {
	for k, q := range src {
		addQuantity(dst, k, q)
	}
}

func cloneQuantities(src map[string]resource.Quantity) map[string]resource.Quantity {
	out := make(map[string]resource.Quantity, len(src))
	for k, q := range src {
		out[k] = q.DeepCopy()
	}
	return out
}
