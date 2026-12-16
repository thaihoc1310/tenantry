// Package controller holds the reconcilers of the four tenantry.io CRDs.
package controller

// Every right the operator has, in one place (architecture/06 §7). The
// chart's ClusterRole is generated from these markers (make operator-generate).
// No certificates, no secrets, no wildcards.

// Own CRDs: read, finalizers, status. patch on the main resource adds and
// removes finalizers; the inventory only gets its status written.
// +kubebuilder:rbac:groups=tenantry.io,resources=platformworkspaces;platformnodegrants;platformsharedpools,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=tenantry.io,resources=platformnodeinventories,verbs=get;list;watch
// +kubebuilder:rbac:groups=tenantry.io,resources=platformworkspaces/finalizers;platformnodegrants/finalizers;platformsharedpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=tenantry.io,resources=platformworkspaces/status;platformnodegrants/status;platformsharedpools/status;platformnodeinventories/status,verbs=get;patch;update

// Calico: IPPools through the Calico API server, so deleting one releases
// its block affinities (IMPLEMENTATION-PLAN §4.3 step 5).
// +kubebuilder:rbac:groups=projectcalico.org,resources=ippools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=crd.projectcalico.org,resources=ipamblocks,verbs=get;list;watch

// Native tenancy: Namespaces, LimitRanges, NetworkPolicies, RoleBindings, Ingresses.
// +kubebuilder:rbac:groups="",resources=namespaces;limitranges,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses;networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames=admin;"tenantry:tenant-developer";"tenantry:tenant-viewer",verbs=bind

// PVCs: usage accounting and stripping custom finalizers during Workspace deletion.
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;patch;update
// Services: is a Route's target there, with its port.
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// Pods: usage accounting, scheduling status, and node cleanliness checks.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// Nodes: labels and taints with keys tenantry.io/* and workspaces.tenantry.io/*
// only, held by a ValidatingAdmissionPolicy (architecture/06 §7).
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="";events.k8s.io,resources=events,verbs=create;patch
// The metrics endpoint checks a scraper's token and right.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
