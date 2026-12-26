package controller

import (
	"context"
	"fmt"
	"sync"

	cfv1alpha1 "github.com/mccormickt/cloudflared-gateway/api/v1alpha1"
	"github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	apisxv1alpha1 "sigs.k8s.io/gateway-api/apisx/v1alpha1"
)

const (
	ControllerName               = "jan0ski.net/cloudflared-gateway"
	classGatewayIndex            = "classGatewayIndex"
	routeParentGatewayIndex      = "routeParentGatewayIndex"
	routeStatusParentIndex       = "routeStatusParentIndex"
	routeBackendServiceIndex     = "routeBackendServiceIndex"
	policyAncestorGatewayIndex   = "policyAncestorGatewayIndex"
	xBackendAncestorGatewayIndex = "xBackendAncestorGatewayIndex"
	finalizerName                = "cloudflared-gateway.jan0ski.net/cleanup"

	// ManagedByLabelKey and ManagedByLabelValue identify Secrets and Deployments
	// owned by this controller so the informer cache can scope watches to managed
	// objects instead of caching every Secret and Deployment in the cluster.
	ManagedByLabelKey   = "app.kubernetes.io/managed-by"
	ManagedByLabelValue = "cloudflared-gateway"
)

// ManagedBySelector returns the label selector matching objects managed by this controller.
func ManagedBySelector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{ManagedByLabelKey: ManagedByLabelValue})
}

// CacheOptions restricts Secret and Deployment informers to objects created by
// this controller, avoiding cluster-wide caching of unrelated Secrets and Deployments.
func CacheOptions() cache.Options {
	managed := ManagedBySelector()
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}:     {Label: managed},
			&appsv1.Deployment{}: {Label: managed},
		},
	}
}

// gatewayPushedState caches the last Cloudflare state pushed for a Gateway UID
// so no-op reconciles avoid redundant Cloudflare API requests.
type gatewayPushedState struct {
	tunnelID     string
	tunnelSecret []byte
	ingress      []cloudflare.IngressRule
	dnsEnabled   bool
	dnsHostnames []string
	dnsZones     map[string]bool
	dnsReady     bool
}

// GatewayReconciler reconciles Gateway resources to create and manage Cloudflare Tunnels.
type GatewayReconciler struct {
	Client           client.Client
	APIReader        client.Reader
	CloudflareClient cloudflare.APIClient
	ControllerName   gwapiv1.GatewayController

	// ExperimentalBackends enables support for the experimental Gateway API
	// XBackend resource (gateway.networking.x-k8s.io), letting routes target
	// external FQDN destinations. When false, routes referencing an XBackend
	// are rejected (ResolvedRefs=False, InvalidKind) and no XBackend watch or
	// API access occurs.
	ExperimentalBackends bool

	// ManageDNS enables creation of proxied CNAME records (hostname →
	// <tunnelID>.cfargotunnel.com) for every attached route hostname, so traffic
	// reaches the tunnel without a manual DNS step. When false, no Cloudflare DNS
	// API access occurs and users manage DNS themselves. Records are tagged with
	// an owner comment so only records this controller created are ever updated
	// or removed. Requires the API token to also carry Zone:Read + DNS:Edit.
	ManageDNS bool

	indexed bool
	stateMu sync.Mutex
	pushed  map[types.NamespacedName]*gatewayPushedState
}

var _ reconcile.Reconciler = &GatewayReconciler{}

// SetupWithManager registers the controller with the manager and configures watches.
// CloudflareClient and ControllerName must be set before calling this method.
func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.CloudflareClient == nil {
		return fmt.Errorf("CloudflareClient is required")
	}
	if r.ControllerName == "" {
		return fmt.Errorf("ControllerName is required")
	}
	r.Client = mgr.GetClient()
	r.APIReader = mgr.GetAPIReader()

	if err := setupFieldIndexers(context.Background(), mgr.GetFieldIndexer(), r.ExperimentalBackends); err != nil {
		return err
	}
	r.indexed = true

	// Build controller with watches
	c := builder.ControllerManagedBy(mgr).
		Named("gatewayapi").
		For(&gwapiv1.Gateway{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, dnsManagedAnnotationChangedPredicate()),
		)).
		Owns(&appsv1.Deployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Secret{}).
		Watches(&gwapiv1.GatewayClass{},
			handler.EnqueueRequestsFromMapFunc(r.gatewayClassToGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&gwapiv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.routeEventToGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&gwapiv1.TLSRoute{},
			handler.EnqueueRequestsFromMapFunc(r.routeEventToGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&gwapiv1.GRPCRoute{},
			handler.EnqueueRequestsFromMapFunc(r.routeEventToGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&gwapiv1.TCPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.routeEventToGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.namespaceToGateways),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		// ReferenceGrant has no status subresource; its spec is its entire meaning.
		Watches(&gwapiv1.ReferenceGrant{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests)).
		// Service existence and exposed ports determine whether backend references resolve.
		Watches(&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.serviceToGateways),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldSvc, ok1 := e.ObjectOld.(*corev1.Service)
					newSvc, ok2 := e.ObjectNew.(*corev1.Service)
					if !ok1 || !ok2 {
						return false
					}
					return !apiequality.Semantic.DeepEqual(oldSvc.Spec.Ports, newSvc.Spec.Ports)
				},
				GenericFunc: func(event.GenericEvent) bool { return false },
			})).
		// Policy and tunnel config watches are gated on generation so status writes
		// do not re-enqueue Gateways.
		Watches(&gwapiv1.BackendTLSPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&cfv1alpha1.CloudflareAccessPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&cfv1alpha1.CloudflareOriginPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&cfv1alpha1.CloudflareTunnelConfig{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}))

	if r.ExperimentalBackends {
		c = c.Watches(&apisxv1alpha1.XBackend{},
			handler.EnqueueRequestsFromMapFunc(r.managedGatewaysRequests),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	}

	if err := c.Complete(r); err != nil {
		return fmt.Errorf("building controller: %w", err)
	}
	return nil
}

// setupFieldIndexers registers cache field indexes for GatewayClass → Gateway,
// Route → parent Gateway, Route → backend Service, Policy → ancestor Gateway,
// and (when enabled) XBackend → ancestor Gateway lookups.
func setupFieldIndexers(ctx context.Context, indexer client.FieldIndexer, enableXBackend bool) error {
	if err := indexer.IndexField(ctx, &gwapiv1.Gateway{}, classGatewayIndex, func(rawObj client.Object) []string {
		gw := rawObj.(*gwapiv1.Gateway)
		return []string{string(gw.Spec.GatewayClassName)}
	}); err != nil {
		return fmt.Errorf("creating Gateway indexer: %w", err)
	}

	routeTypes := []client.Object{
		&gwapiv1.HTTPRoute{},
		&gwapiv1.GRPCRoute{},
		&gwapiv1.TLSRoute{},
		&gwapiv1.TCPRoute{},
	}
	for _, rt := range routeTypes {
		if err := indexer.IndexField(ctx, rt, routeParentGatewayIndex, indexRouteParentGateways); err != nil {
			return fmt.Errorf("creating %T parent Gateway indexer: %w", rt, err)
		}
		if err := indexer.IndexField(ctx, rt, routeStatusParentIndex, indexRouteStatusParents); err != nil {
			return fmt.Errorf("creating %T status parent indexer: %w", rt, err)
		}
		if err := indexer.IndexField(ctx, rt, routeBackendServiceIndex, indexRouteBackendServices); err != nil {
			return fmt.Errorf("creating %T backend Service indexer: %w", rt, err)
		}
	}

	policyTypes := []client.Object{
		&cfv1alpha1.CloudflareAccessPolicy{},
		&cfv1alpha1.CloudflareOriginPolicy{},
	}
	for _, pt := range policyTypes {
		if err := indexer.IndexField(ctx, pt, policyAncestorGatewayIndex, indexPolicyAncestorGateways); err != nil {
			return fmt.Errorf("creating %T ancestor Gateway indexer: %w", pt, err)
		}
	}
	if enableXBackend {
		if err := indexer.IndexField(ctx, &apisxv1alpha1.XBackend{}, xBackendAncestorGatewayIndex, indexXBackendAncestorGateways); err != nil {
			return fmt.Errorf("creating XBackend ancestor Gateway indexer: %w", err)
		}
	}
	return nil
}

func indexXBackendAncestorGateways(obj client.Object) []string {
	xb, ok := obj.(*apisxv1alpha1.XBackend)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range xb.Status.Ancestors {
		ns := derefNamespace(a.AncestorRef.Namespace)
		if ns == "" {
			ns = xb.Namespace
		}
		key := ns + "/" + string(a.AncestorRef.Name)
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

func indexPolicyAncestorGateways(obj client.Object) []string {
	var ancestors []gwapiv1.PolicyAncestorStatus
	switch p := obj.(type) {
	case *cfv1alpha1.CloudflareAccessPolicy:
		ancestors = p.Status.Ancestors
	case *cfv1alpha1.CloudflareOriginPolicy:
		ancestors = p.Status.Ancestors
	default:
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range ancestors {
		ns := derefNamespace(a.AncestorRef.Namespace)
		if ns == "" {
			ns = obj.GetNamespace()
		}
		key := ns + "/" + string(a.AncestorRef.Name)
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

func (r *GatewayReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func indexRouteParentGateways(obj client.Object) []string {
	reqs := routeToGateways(context.Background(), obj)
	if len(reqs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(reqs))
	out := make([]string, 0, len(reqs))
	for _, req := range reqs {
		key := req.Namespace + "/" + req.Name
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

func indexRouteStatusParents(obj client.Object) []string {
	var parents []gwapiv1.RouteParentStatus
	switch route := obj.(type) {
	case *gwapiv1.HTTPRoute:
		parents = route.Status.Parents
	case *gwapiv1.GRPCRoute:
		parents = route.Status.Parents
	case *gwapiv1.TLSRoute:
		parents = route.Status.Parents
	case *gwapiv1.TCPRoute:
		parents = route.Status.Parents
	default:
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range parents {
		ns := obj.GetNamespace()
		if p.ParentRef.Namespace != nil {
			ns = string(*p.ParentRef.Namespace)
		}
		key := ns + "/" + string(p.ParentRef.Name)
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

func indexRouteBackendServices(obj client.Object) []string {
	var kind string
	var refs []gwapiv1.BackendObjectReference
	switch route := obj.(type) {
	case *gwapiv1.HTTPRoute:
		kind, refs = "HTTPRoute", httpRouteObjRefs(route)
	case *gwapiv1.GRPCRoute:
		kind, refs = "GRPCRoute", grpcRouteObjRefs(route)
	case *gwapiv1.TLSRoute:
		kind, refs = "TLSRoute", tlsRouteObjRefs(route)
	case *gwapiv1.TCPRoute:
		kind, refs = "TCPRoute", tcpRouteObjRefs(route)
	default:
		return nil
	}

	seen := map[string]bool{}
	var out []string
	for _, t := range targetsFromObjRefs(obj.GetNamespace(), kind, refs) {
		if !t.isService() {
			continue
		}
		key := t.ns + "/" + t.name
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

// dnsManagedAnnotationChangedPredicate triggers reconciliation when the
// dns-managed opt-out annotation changes on a Gateway.
func dnsManagedAnnotationChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return e.ObjectOld.GetAnnotations()[annotationDNSManaged] != e.ObjectNew.GetAnnotations()[annotationDNSManaged]
		},
	}
}

// gatewayClassToGateways maps a GatewayClass change to all Gateways referencing it.
func (r *GatewayReconciler) gatewayClassToGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	gc, ok := obj.(*gwapiv1.GatewayClass)
	if ok && gc.Spec.ControllerName != r.ControllerName {
		return nil
	}
	var gateways gwapiv1.GatewayList
	if err := r.Client.List(ctx, &gateways, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(classGatewayIndex, obj.GetName()),
	}); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list Gateways for GatewayClass", "gatewayClass", obj.GetName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(gateways.Items))
	for _, gw := range gateways.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&gw),
		})
	}
	return requests
}

// routeEventToGateways maps a route watch event to every Gateway in its
// spec.parentRefs and its status.parents (for this controller), so removing a
// parentRef still enqueues the detached Gateway for rule removal and status pruning.
func (r *GatewayReconciler) routeEventToGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	seen := map[reconcile.Request]bool{}
	var requests []reconcile.Request
	add := func(req reconcile.Request) {
		if !seen[req] {
			seen[req] = true
			requests = append(requests, req)
		}
	}
	for _, req := range routeToGateways(ctx, obj) {
		add(req)
	}

	var parents []gwapiv1.RouteParentStatus
	switch route := obj.(type) {
	case *gwapiv1.HTTPRoute:
		parents = route.Status.Parents
	case *gwapiv1.GRPCRoute:
		parents = route.Status.Parents
	case *gwapiv1.TLSRoute:
		parents = route.Status.Parents
	case *gwapiv1.TCPRoute:
		parents = route.Status.Parents
	}
	for _, p := range parents {
		if p.ControllerName != r.ControllerName {
			continue
		}
		ns := obj.GetNamespace()
		if p.ParentRef.Namespace != nil {
			ns = string(*p.ParentRef.Namespace)
		}
		add(reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      string(p.ParentRef.Name),
				Namespace: ns,
			},
		})
	}
	return requests
}

// routeToGateways maps a route change to its parent Gateway(s).
func routeToGateways(_ context.Context, obj client.Object) []reconcile.Request {
	var parentRefs []gwapiv1.ParentReference

	switch route := obj.(type) {
	case *gwapiv1.HTTPRoute:
		parentRefs = route.Spec.ParentRefs
	case *gwapiv1.GRPCRoute:
		parentRefs = route.Spec.ParentRefs
	case *gwapiv1.TLSRoute:
		parentRefs = route.Spec.ParentRefs
	case *gwapiv1.TCPRoute:
		parentRefs = route.Spec.ParentRefs
	default:
		return nil
	}

	var requests []reconcile.Request
	for _, ref := range parentRefs {
		group := gwapiv1.GroupName
		if ref.Group != nil {
			group = string(*ref.Group)
		}
		kind := "Gateway"
		if ref.Kind != nil {
			kind = string(*ref.Kind)
		}

		if group != gwapiv1.GroupName || kind != "Gateway" {
			continue
		}

		ns := obj.GetNamespace()
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}

		requests = append(requests, reconcile.Request{
			Name:      string(ref.Name),
			Namespace: ns,
		})
	}
	return requests
}

// listManagedGateways returns all Gateways whose GatewayClass belongs to this controller.
func (r *GatewayReconciler) listManagedGateways(ctx context.Context) ([]gwapiv1.Gateway, error) {
	var classes gwapiv1.GatewayClassList
	if err := r.Client.List(ctx, &classes); err != nil {
		return nil, err
	}
	ownedClasses := map[string]bool{}
	for i := range classes.Items {
		if classes.Items[i].Spec.ControllerName == r.ControllerName {
			ownedClasses[classes.Items[i].Name] = true
		}
	}
	if len(ownedClasses) == 0 {
		return nil, nil
	}

	var out []gwapiv1.Gateway
	if r.indexed {
		for className := range ownedClasses {
			var gws gwapiv1.GatewayList
			if err := r.Client.List(ctx, &gws, &client.ListOptions{
				FieldSelector: fields.OneTermEqualSelector(classGatewayIndex, className),
			}); err != nil {
				return nil, err
			}
			out = append(out, gws.Items...)
		}
		return out, nil
	}

	var all gwapiv1.GatewayList
	if err := r.Client.List(ctx, &all); err != nil {
		return nil, err
	}
	for i := range all.Items {
		if ownedClasses[string(all.Items[i].Spec.GatewayClassName)] {
			out = append(out, all.Items[i])
		}
	}
	return out, nil
}

// managedGatewaysRequests re-enqueues every Gateway managed by this controller.
func (r *GatewayReconciler) managedGatewaysRequests(ctx context.Context, _ client.Object) []reconcile.Request {
	gateways, err := r.listManagedGateways(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to list managed Gateways for watch mapping")
		return nil
	}

	requests := make([]reconcile.Request, 0, len(gateways))
	for i := range gateways {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&gateways[i]),
		})
	}
	return requests
}

// namespaceToGateways re-enqueues managed Gateways that have at least one
// listener using NamespacesFromSelector.
func (r *GatewayReconciler) namespaceToGateways(ctx context.Context, _ client.Object) []reconcile.Request {
	gateways, err := r.listManagedGateways(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to list managed Gateways for Namespace watch mapping")
		return nil
	}

	var requests []reconcile.Request
	for i := range gateways {
		if gatewayUsesNamespaceSelector(&gateways[i]) {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&gateways[i]),
			})
		}
	}
	return requests
}

func gatewayUsesNamespaceSelector(gw *gwapiv1.Gateway) bool {
	for _, l := range gw.Spec.Listeners {
		if l.AllowedRoutes != nil &&
			l.AllowedRoutes.Namespaces != nil &&
			l.AllowedRoutes.Namespaces.From != nil &&
			*l.AllowedRoutes.Namespaces.From == gwapiv1.NamespacesFromSelector {
			return true
		}
	}
	return false
}
