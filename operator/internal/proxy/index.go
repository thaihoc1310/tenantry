// Package proxy implements tenantry-proxy, a minimal deny-by-default Kubernetes
// API reverse proxy for multi-tenant Workspace isolation.
package proxy

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

// Index maintains an in-memory, thread-safe mapping between OIDC groups,
// PlatformWorkspaces, and tenant Namespaces. It is populated by Kubernetes
// informers and queried on every proxied API request without touching etcd.
type Index struct {
	probeUser string

	mu                sync.RWMutex
	workspaces        map[string]map[string]struct{} // wsName -> set of groupSubjects
	groupToWorkspaces map[string]map[string]struct{} // groupSubject -> set of wsName
	nsToWorkspace     map[string]string              // nsName -> wsName
	workspaceToNS     map[string]map[string]struct{} // wsName -> set of nsName
	changed           chan struct{}                  // closed and replaced on workspace binding changes

	synced atomic.Bool
}

// NewIndex creates an empty Index. If probeUser is non-empty (e.g.
// "system:serviceaccount:tenantry-operator:tenantry-proxy-probe"), that exact
// user is granted read visibility to all indexed PlatformWorkspaces so the
// operator's synthetic proxy probe can verify filtering end-to-end.
func NewIndex(probeUser string) *Index {
	return &Index{
		probeUser:         probeUser,
		workspaces:        make(map[string]map[string]struct{}),
		groupToWorkspaces: make(map[string]map[string]struct{}),
		nsToWorkspace:     make(map[string]string),
		workspaceToNS:     make(map[string]map[string]struct{}),
		changed:           make(chan struct{}),
	}
}

// Subscribe returns a channel that is closed the next time PlatformWorkspace
// bindings change in the index. Callers should call Subscribe before checking
// index state to avoid missing concurrent updates.
func (idx *Index) Subscribe() <-chan struct{} {
	idx.mu.RLock()
	ch := idx.changed
	idx.mu.RUnlock()
	return ch
}

func (idx *Index) notifyChangedLocked() {
	close(idx.changed)
	idx.changed = make(chan struct{})
}

// SetSynced records whether the backing Kubernetes informers have completed
// their initial cache synchronization.
func (idx *Index) SetSynced(v bool) {
	idx.synced.Store(v)
}

// Synced reports whether the backing informers are synchronized.
func (idx *Index) Synced() bool {
	return idx.synced.Load()
}

// UpsertWorkspace records or replaces the group bindings of ws across all
// Workspace roles (TenantOwner, Developer, Viewer).
func (idx *Index) UpsertWorkspace(ws *v1.PlatformWorkspace) {
	if ws == nil || ws.Name == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()

	oldGroups, existed := idx.workspaces[ws.Name]
	newGroups := make(map[string]struct{}, len(ws.Spec.AccessBindings))
	for _, b := range ws.Spec.AccessBindings {
		if b.GroupSubject == "" {
			continue
		}
		newGroups[b.GroupSubject] = struct{}{}
	}
	if existed && stringSetsEqual(oldGroups, newGroups) {
		return
	}

	idx.deleteWorkspaceLocked(ws.Name)
	for g := range newGroups {
		wsSet, ok := idx.groupToWorkspaces[g]
		if !ok {
			wsSet = make(map[string]struct{})
			idx.groupToWorkspaces[g] = wsSet
		}
		wsSet[ws.Name] = struct{}{}
	}
	idx.workspaces[ws.Name] = newGroups
	idx.notifyChangedLocked()
}

// DeleteWorkspace removes a PlatformWorkspace and all of its group mappings.
func (idx *Index) DeleteWorkspace(name string) {
	if name == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.deleteWorkspaceLocked(name) {
		idx.notifyChangedLocked()
	}
}

func (idx *Index) deleteWorkspaceLocked(name string) bool {
	oldGroups, existed := idx.workspaces[name]
	if !existed {
		return false
	}
	for g := range oldGroups {
		if wsSet, ok := idx.groupToWorkspaces[g]; ok {
			delete(wsSet, name)
			if len(wsSet) == 0 {
				delete(idx.groupToWorkspaces, g)
			}
		}
	}
	delete(idx.workspaces, name)
	return true
}

func stringSetsEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// UpsertNamespace updates the Namespace-to-Workspace mapping from the
// tenantry.io/workspace label. Namespaces without that label are removed from
// the index if previously present.
func (idx *Index) UpsertNamespace(ns *corev1.Namespace) {
	if ns == nil || ns.Name == "" {
		return
	}
	wsName := ns.Labels[v1.LabelWorkspace]

	idx.mu.Lock()
	defer idx.mu.Unlock()

	if prev, ok := idx.nsToWorkspace[ns.Name]; ok {
		if prev == wsName && wsName != "" {
			return
		}
		idx.deleteNamespaceLocked(ns.Name)
	}
	if wsName == "" {
		return
	}
	idx.nsToWorkspace[ns.Name] = wsName
	nsSet, ok := idx.workspaceToNS[wsName]
	if !ok {
		nsSet = make(map[string]struct{})
		idx.workspaceToNS[wsName] = nsSet
	}
	nsSet[ns.Name] = struct{}{}
}

// DeleteNamespace removes a Namespace from the index.
func (idx *Index) DeleteNamespace(name string) {
	if name == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.deleteNamespaceLocked(name)
}

func (idx *Index) deleteNamespaceLocked(name string) {
	wsName, ok := idx.nsToWorkspace[name]
	if !ok {
		return
	}
	delete(idx.nsToWorkspace, name)
	if nsSet, ok := idx.workspaceToNS[wsName]; ok {
		delete(nsSet, name)
		if len(nsSet) == 0 {
			delete(idx.workspaceToNS, wsName)
		}
	}
}

// AllowedWorkspaces returns the sorted, deduplicated list of PlatformWorkspace
// names accessible to the caller.
func (idx *Index) AllowedWorkspaces(username string, groups []string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.allowedWorkspacesLocked(username, groups)
}

func (idx *Index) allowedWorkspacesLocked(username string, groups []string) []string {
	if idx.probeUser != "" && username == idx.probeUser {
		if len(idx.workspaces) == 0 {
			return nil
		}
		out := make([]string, 0, len(idx.workspaces))
		for ws := range idx.workspaces {
			out = append(out, ws)
		}
		slices.Sort(out)
		return out
	}

	var seen map[string]struct{}
	for _, g := range groups {
		wsSet := idx.groupToWorkspaces[g]
		if len(wsSet) == 0 {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(wsSet))
		}
		for ws := range wsSet {
			seen[ws] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for ws := range seen {
		out = append(out, ws)
	}
	slices.Sort(out)
	return out
}

// AllowedNamespaces returns the sorted, deduplicated list of Namespace names
// belonging to the caller's allowed PlatformWorkspaces.
func (idx *Index) AllowedNamespaces(username string, groups []string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	allowedWS := idx.allowedWorkspacesLocked(username, groups)
	if len(allowedWS) == 0 {
		return nil
	}
	var out []string
	for _, ws := range allowedWS {
		for ns := range idx.workspaceToNS[ws] {
			out = append(out, ns)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// NamespaceWorkspace returns the PlatformWorkspace name owning ns, if any.
func (idx *Index) NamespaceWorkspace(ns string) (string, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	ws, ok := idx.nsToWorkspace[ns]
	return ws, ok
}

// CanAccessNamespace reports whether the caller is authorized by Workspace
// membership to reach ns.
func (idx *Index) CanAccessNamespace(username string, groups []string, ns string) bool {
	if ns == "" {
		return false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	wsName, ok := idx.nsToWorkspace[ns]
	if !ok {
		return false
	}
	if idx.probeUser != "" && username == idx.probeUser {
		_, exists := idx.workspaces[wsName]
		return exists
	}
	for _, g := range groups {
		if _, allowed := idx.groupToWorkspaces[g][wsName]; allowed {
			return true
		}
	}
	return false
}

// WorkspaceEventHandler returns a client-go ResourceEventHandler that keeps the
// index synchronized with PlatformWorkspace informer events.
func (idx *Index) WorkspaceEventHandler() toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if ws, ok := extractObject[*v1.PlatformWorkspace](obj); ok {
				idx.UpsertWorkspace(ws)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if ws, ok := extractObject[*v1.PlatformWorkspace](newObj); ok {
				idx.UpsertWorkspace(ws)
			}
		},
		DeleteFunc: func(obj any) {
			if ws, ok := extractObject[*v1.PlatformWorkspace](obj); ok {
				idx.DeleteWorkspace(ws.Name)
			}
		},
	}
}

// NamespaceEventHandler returns a client-go ResourceEventHandler that keeps the
// index synchronized with Namespace informer events.
func (idx *Index) NamespaceEventHandler() toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if ns, ok := extractObject[*corev1.Namespace](obj); ok {
				idx.UpsertNamespace(ns)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if ns, ok := extractObject[*corev1.Namespace](newObj); ok {
				idx.UpsertNamespace(ns)
			}
		},
		DeleteFunc: func(obj any) {
			if ns, ok := extractObject[*corev1.Namespace](obj); ok {
				idx.DeleteNamespace(ns.Name)
			}
		},
	}
}

// AttachInformers registers PlatformWorkspace and Namespace event handlers on a
// controller-runtime Cache.
func (idx *Index) AttachInformers(ctx context.Context, c ctrlcache.Cache) error {
	wsInf, err := c.GetInformer(ctx, &v1.PlatformWorkspace{})
	if err != nil {
		return fmt.Errorf("getting PlatformWorkspace informer: %w", err)
	}
	if _, err := wsInf.AddEventHandler(idx.WorkspaceEventHandler()); err != nil {
		return fmt.Errorf("registering PlatformWorkspace event handler: %w", err)
	}
	nsInf, err := c.GetInformer(ctx, &corev1.Namespace{})
	if err != nil {
		return fmt.Errorf("getting Namespace informer: %w", err)
	}
	if _, err := nsInf.AddEventHandler(idx.NamespaceEventHandler()); err != nil {
		return fmt.Errorf("registering Namespace event handler: %w", err)
	}
	return nil
}

func extractObject[T any](obj any) (T, bool) {
	if typed, ok := obj.(T); ok {
		return typed, true
	}
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		if typed, ok := tombstone.Obj.(T); ok {
			return typed, true
		}
	}
	var zero T
	return zero, false
}
