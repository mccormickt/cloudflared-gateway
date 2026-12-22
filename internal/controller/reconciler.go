package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/finalizers,verbs=update
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=grpcroutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=grpcroutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tlsroutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tlsroutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tcproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tcproutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=referencegrants,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.x-k8s.io,resources=xbackends,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.x-k8s.io,resources=xbackends/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare.jan0ski.net,resources=cloudflareaccesspolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=cloudflare.jan0ski.net,resources=cloudflareaccesspolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare.jan0ski.net,resources=cloudflareoriginpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=cloudflare.jan0ski.net,resources=cloudflareoriginpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare.jan0ski.net,resources=cloudflaretunnelconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// TunnelName returns the account-scoped Cloudflare tunnel name for a Gateway.
// Including the namespace prevents Gateways with the same name in different
// namespaces from colliding on the same Cloudflare tunnel.
func TunnelName(gw *gwapiv1.Gateway) string {
	ns := gw.Namespace
	if ns == "" {
		ns = "default"
	}
	return fmt.Sprintf("%s-%s", ns, gw.Name)
}

// tunnelIDFromStatus extracts a previously provisioned tunnel ID from
// gw.Status.Addresses ("<tunnelID>.cfargotunnel.com"), or "" if absent.
func tunnelIDFromStatus(gw *gwapiv1.Gateway) string {
	for _, addr := range gw.Status.Addresses {
		if id, ok := strings.CutSuffix(addr.Value, cfargotunnelSuffix); ok && id != "" {
			return id
		}
	}
	return ""
}

// findTunnel looks up the Cloudflare tunnel by its namespaced name, falling
// back to gw.Name when gw.Status.Addresses already references that legacy tunnel.
func (r *GatewayReconciler) findTunnel(ctx context.Context, gw *gwapiv1.Gateway) (cfclient.Tunnel, error) {
	tunnelName := TunnelName(gw)
	tunnel, err := r.CloudflareClient.GetTunnelByName(ctx, tunnelName)
	if err == nil || !errors.Is(err, cfclient.ErrTunnelNotFound) {
		return tunnel, err
	}
	if statusID := tunnelIDFromStatus(gw); statusID != "" && gw.Name != tunnelName {
		legacy, legacyErr := r.CloudflareClient.GetTunnelByName(ctx, gw.Name)
		if legacyErr == nil && legacy.ID == statusID {
			return legacy, nil
		}
		if legacyErr != nil && !errors.Is(legacyErr, cfclient.ErrTunnelNotFound) {
			return cfclient.Tunnel{}, legacyErr
		}
	}
	return cfclient.Tunnel{}, cfclient.ErrTunnelNotFound
}

func (r *GatewayReconciler) getPushedState(uid types.UID) *gatewayPushedState {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.pushed == nil {
		return nil
	}
	s := r.pushed[uid]
	if s == nil {
		return nil
	}
	cp := *s
	cp.tunnelSecret = bytes.Clone(s.tunnelSecret)
	cp.dnsHostnames = slices.Clone(s.dnsHostnames)
	if s.dnsZones != nil {
		cp.dnsZones = maps.Clone(s.dnsZones)
	}
	return &cp
}

func (r *GatewayReconciler) setPushedState(uid types.UID, s *gatewayPushedState) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.pushed == nil {
		r.pushed = map[types.UID]*gatewayPushedState{}
	}
	r.pushed[uid] = s
}

func (r *GatewayReconciler) clearPushedState(uid types.UID) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	delete(r.pushed, uid)
}

// Reconcile brings the Cloudflare tunnel, cloudflared Deployment, DNS records,
// and Gateway API statuses in line with the Gateway spec.
func (r *GatewayReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("gateway", req.NamespacedName)
	ctx = log.IntoContext(ctx, logger)
	logger.Info("Reconciling Gateway")

	// 1. Fetch Gateway
	var gw gwapiv1.Gateway
	if err := r.Client.Get(ctx, req.NamespacedName, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	// 2. Validate GatewayClass before adding a finalizer so other controllers' Gateways are untouched.
	var gc gwapiv1.GatewayClass
	if err := r.Client.Get(ctx, types.NamespacedName{Name: string(gw.Spec.GatewayClassName)}, &gc); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	if gc.Spec.ControllerName != r.ControllerName {
		return reconcile.Result{}, nil
	}

	// 3. Finalizer handling
	if !gw.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&gw, finalizerName) {
			if err := r.cleanup(ctx, &gw); err != nil {
				logger.Error(err, "Cleanup failed, will retry")
				return reconcile.Result{}, err
			}
			orig := gw.DeepCopy()
			controllerutil.RemoveFinalizer(&gw, finalizerName)
			if err := r.Client.Patch(ctx, &gw, client.MergeFrom(orig)); err != nil {
				return reconcile.Result{}, fmt.Errorf("removing finalizer: %w", err)
			}
		}
		return reconcile.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&gw, finalizerName) {
		orig := gw.DeepCopy()
		controllerutil.AddFinalizer(&gw, finalizerName)
		if err := r.Client.Patch(ctx, &gw, client.MergeFrom(orig)); err != nil {
			return reconcile.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
	}

	// 4. Apply
	if err := r.apply(ctx, &gw, &gc); err != nil {
		return reconcile.Result{}, err
	}

	return reconcile.Result{}, nil
}

func (r *GatewayReconciler) apply(ctx context.Context, gw *gwapiv1.Gateway, gc *gwapiv1.GatewayClass) error {
	logger := log.FromContext(ctx)

	if gw.UID == "" {
		return reconcile.TerminalError(errors.New("Gateway has no UID"))
	}

	// Resolve any CloudflareTunnelConfig referenced from the GatewayClass or Gateway infrastructure.
	tunnelConfig, classParamsOK, classParamsMsg := r.resolveTunnelConfig(ctx, gw, gc)
	gcReason, gcMessage := string(gwapiv1.GatewayClassReasonAccepted), "GatewayClass is accepted"
	if !classParamsOK {
		gcReason, gcMessage = "InvalidParameters", classParamsMsg
	}
	if err := PatchGatewayClassStatus(ctx, r.Client, gc, classParamsOK, gcReason, gcMessage); err != nil {
		logger.Error(err, "Failed to update GatewayClass status")
		return err
	}

	// Ensure tunnel secret
	secret, regenerated, err := EnsureTunnelSecret(ctx, r.Client, r.apiReader(), gw)
	if err != nil {
		return err
	}

	prevState := r.getPushedState(gw.UID)
	tunnelName := TunnelName(gw)
	var tunnel cfclient.Tunnel

	if prevState != nil && prevState.tunnelID != "" && !regenerated && bytes.Equal(prevState.tunnelSecret, secret) {
		tunnel = cfclient.Tunnel{ID: prevState.tunnelID, Name: tunnelName}
	} else {
		var tunnelFound bool
		tunnel, err = r.findTunnel(ctx, gw)
		if err != nil && !errors.Is(err, cfclient.ErrTunnelNotFound) {
			return err
		}
		tunnelFound = err == nil

		if tunnelFound && regenerated {
			logger.Info("Secret regenerated, recreating tunnel", "tunnel_id", tunnel.ID)
			if err := r.CloudflareClient.DeleteTunnel(ctx, tunnel.ID); err != nil {
				return err
			}
			tunnelFound = false
		}

		if !tunnelFound {
			created, err := r.CloudflareClient.CreateTunnel(ctx, tunnelName, secret)
			if err != nil {
				return err
			}
			tunnel = created
			logger.Info("Created tunnel", "tunnel_id", tunnel.ID)
		}
	}

	// Build and store tunnel token (no-op when unchanged)
	token := cfclient.BuildTunnelToken(r.CloudflareClient.AccountID(), tunnel.ID, secret)
	secretName := TunnelSecretName(gw.Name)
	if err := StoreTunnelToken(ctx, r.Client, gw.Namespace, secretName, token); err != nil {
		return err
	}

	// Apply cloudflared deployment (no-op when owned fields are unchanged)
	deployment := BuildCloudflaredDeployment(gw, secretName, tunnelConfig)
	setDeploymentTokenHash(deployment, token)
	if err := r.applyDeployment(ctx, gw, deployment); err != nil {
		return err
	}

	// Collect attached, rejected, and detached routes and accurate per-listener counts.
	listenerCountsMap := make(map[gwapiv1.SectionName]int32, len(gw.Spec.Listeners))

	httpCol, err := r.collectHTTPRoutes(ctx, gw, listenerCountsMap)
	if err != nil {
		return err
	}
	grpcCol, err := r.collectGRPCRoutes(ctx, gw, listenerCountsMap)
	if err != nil {
		return err
	}
	tlsCol, err := r.collectTLSRoutes(ctx, gw, listenerCountsMap)
	if err != nil {
		return err
	}
	tcpCol, err := r.collectTCPRoutes(ctx, gw, listenerCountsMap)
	if err != nil {
		return err
	}

	httpRoutes := httpCol.routes
	grpcRoutes := grpcCol.routes
	tlsRoutes := tlsCol.routes
	tcpRoutes := tcpCol.routes

	// List policies across gw.Namespace, attached route namespaces, and any
	// namespaces holding stale ancestor entries for this Gateway.
	namespaces := policyNamespaces(gw, httpRoutes, grpcRoutes, tlsRoutes, tcpRoutes)
	accessPolicies, err := r.listAccessPolicies(ctx, gw, namespaces)
	if err != nil {
		return err
	}
	originPolicies, err := r.listOriginPolicies(ctx, gw, namespaces)
	if err != nil {
		return err
	}

	backendTargets := collectBackendTargets(httpRoutes, grpcRoutes, tlsRoutes, tcpRoutes)

	svcCol, err := r.collectServiceBackends(ctx, backendTargets)
	if err != nil {
		return err
	}

	var xbCol *xbBackends
	if r.ExperimentalBackends {
		xbCol, err = r.collectReferencedXBackends(ctx, backendTargets)
		if err != nil {
			return err
		}
	}
	resolve := r.backendResolver(xbCol, svcCol)

	// Build ingress rules using shallow route copies with intersected hostnames
	// so the original route Specs are never mutated in memory.
	l7 := cfclient.BuildIngressRules(httpCol.withEffectiveHostnames(), resolve)
	l7 = append(l7, cfclient.BuildGRPCIngressRules(grpcCol.withEffectiveHostnames(), resolve)...)
	l7 = applyAccessPolicies(accessPolicies, l7, gw)
	applyOriginPolicies(originPolicies, gw.Namespace, gw.Name, l7)
	cfclient.SortByPrecedence(l7)

	tlsRules := cfclient.BuildTLSIngressRules(tlsCol.withEffectiveHostnames(), resolve)
	tlsRules, err = r.applyBackendTLSPolicies(ctx, tlsRules, tlsRoutes)
	if err != nil {
		return err
	}
	applyOriginPolicies(originPolicies, gw.Namespace, gw.Name, tlsRules)

	tcpRules := cfclient.BuildTCPIngressRules(tcpRoutes, resolve)
	applyOriginPolicies(originPolicies, gw.Namespace, gw.Name, tcpRules)

	ingress := make([]cfclient.IngressRule, 0, len(l7)+len(tlsRules)+len(tcpRules)+1)
	ingress = append(ingress, cfclient.ToIngressRules(l7)...)
	ingress = append(ingress, cfclient.ToIngressRules(tlsRules)...)
	ingress = append(ingress, cfclient.ToIngressRules(tcpRules)...)
	ingress = append(ingress, cfclient.IngressRule{Service: "http_status:404"})

	unsupportedRoutes := collectUnsupportedMatchRoutes(l7)

	// Push tunnel config only when tunnel ID or ingress rules changed.
	if prevState == nil || prevState.tunnelID != tunnel.ID || !reflect.DeepEqual(prevState.ingress, ingress) {
		if err := r.CloudflareClient.UpdateTunnelConfiguration(ctx, tunnel.ID, ingress); err != nil {
			r.clearPushedState(gw.UID)
			return err
		}
		logger.Info("Pushed tunnel config", "rules", len(ingress))
	}

	// Reconcile DNS only when enabled state, tunnel ID, or desired hostnames changed (or prior DNS failed).
	dnsEnabled := r.ManageDNS && gatewayDNSEnabled(gw)
	hostnames := collectRouteHostnames(httpCol.withEffectiveHostnames(), grpcCol.withEffectiveHostnames(), tlsCol.withEffectiveHostnames())
	var knownZones map[string]bool
	if prevState != nil {
		knownZones = prevState.dnsZones
	}
	var dnsErr error
	activeZones := knownZones
	needDNS := dnsEnabled && (prevState == nil || !prevState.dnsReady || prevState.tunnelID != tunnel.ID || !prevState.dnsEnabled || !slices.Equal(prevState.dnsHostnames, hostnames))
	if needDNS {
		activeZones, dnsErr = r.reconcileDNS(ctx, gw, tunnel.ID, hostnames, knownZones)
		if dnsErr != nil {
			logger.Error(dnsErr, "Failed to reconcile DNS records")
		}
	}

	r.setPushedState(gw.UID, &gatewayPushedState{
		tunnelID:     tunnel.ID,
		tunnelSecret: bytes.Clone(secret),
		ingress:      ingress,
		dnsEnabled:   dnsEnabled,
		dnsHostnames: hostnames,
		dnsZones:     activeZones,
		dnsReady:     dnsErr == nil,
	})

	// Patch policy ancestor status first so we know which targets are affected.
	var statusErr error
	validAccessTargets := validAccessPolicyTargets(gw, httpRoutes, grpcRoutes)
	validOriginTargets := validPolicyTargets(gw, httpRoutes, grpcRoutes, tlsRoutes, tcpRoutes)
	accessAffected, err := r.patchAccessPolicyStatuses(ctx, accessPolicies, gw, validAccessTargets)
	if err != nil {
		statusErr = err
	}
	originAffected, err := r.patchOriginPolicyStatuses(ctx, originPolicies, gw, validOriginTargets)
	if err != nil && statusErr == nil {
		statusErr = err
	}

	// Update status on attached, rejected, and detached routes.
	recordStatusErr := func(err error, msg, routeName string) {
		if err != nil {
			logger.Error(err, msg, "route", routeName)
			if statusErr == nil {
				statusErr = err
			}
		}
	}

	for i := range httpRoutes {
		key := targetKey(httpRoutes[i].Namespace, "HTTPRoute", httpRoutes[i].Name)
		resolved := r.routeResolvedRefs(httpRoutes[i].Namespace, "HTTPRoute", httpRouteObjRefs(&httpRoutes[i]), xbCol, svcCol)
		err := patchRouteStatus(ctx, r.Client, &httpRoutes[i], &httpRoutes[i].Status.Parents, routeStatusParams{
			controllerName:   r.ControllerName,
			gwName:           gw.Name,
			gwNS:             gw.Namespace,
			accessAffected:   accessAffected[key],
			originAffected:   originAffected[key],
			partiallyInvalid: unsupportedRoutes[key],
			resolvedRefs:     resolved,
		})
		recordStatusErr(err, "Failed to update HTTPRoute status", httpRoutes[i].Name)
	}
	for i := range httpCol.rejected {
		rej := &httpCol.rejected[i]
		err := patchRouteStatus(ctx, r.Client, &rej.route, &rej.route.Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			rejectReason:   rej.reason,
			resolvedRefs:   resolvedRefsResultFor(reasonResolvedOK),
		})
		recordStatusErr(err, "Failed to update rejected HTTPRoute status", rej.route.Name)
	}
	for i := range httpCol.detached {
		err := pruneRouteParentStatus(ctx, r.Client, &httpCol.detached[i], &httpCol.detached[i].Status.Parents, gw.Name, gw.Namespace, r.ControllerName)
		recordStatusErr(err, "Failed to prune detached HTTPRoute status", httpCol.detached[i].Name)
	}

	for i := range grpcRoutes {
		key := targetKey(grpcRoutes[i].Namespace, "GRPCRoute", grpcRoutes[i].Name)
		resolved := r.routeResolvedRefs(grpcRoutes[i].Namespace, "GRPCRoute", grpcRouteObjRefs(&grpcRoutes[i]), xbCol, svcCol)
		err := patchRouteStatus(ctx, r.Client, &grpcRoutes[i], &grpcRoutes[i].Status.Parents, routeStatusParams{
			controllerName:   r.ControllerName,
			gwName:           gw.Name,
			gwNS:             gw.Namespace,
			accessAffected:   accessAffected[key],
			originAffected:   originAffected[key],
			partiallyInvalid: unsupportedRoutes[key],
			resolvedRefs:     resolved,
		})
		recordStatusErr(err, "Failed to update GRPCRoute status", grpcRoutes[i].Name)
	}
	for i := range grpcCol.rejected {
		rej := &grpcCol.rejected[i]
		err := patchRouteStatus(ctx, r.Client, &rej.route, &rej.route.Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			rejectReason:   rej.reason,
			resolvedRefs:   resolvedRefsResultFor(reasonResolvedOK),
		})
		recordStatusErr(err, "Failed to update rejected GRPCRoute status", rej.route.Name)
	}
	for i := range grpcCol.detached {
		err := pruneRouteParentStatus(ctx, r.Client, &grpcCol.detached[i], &grpcCol.detached[i].Status.Parents, gw.Name, gw.Namespace, r.ControllerName)
		recordStatusErr(err, "Failed to prune detached GRPCRoute status", grpcCol.detached[i].Name)
	}

	for i := range tlsRoutes {
		key := targetKey(tlsRoutes[i].Namespace, "TLSRoute", tlsRoutes[i].Name)
		resolved := r.routeResolvedRefs(tlsRoutes[i].Namespace, "TLSRoute", tlsRouteObjRefs(&tlsRoutes[i]), xbCol, svcCol)
		err := patchRouteStatus(ctx, r.Client, &tlsRoutes[i], &tlsRoutes[i].Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			accessAffected: accessAffected[key],
			originAffected: originAffected[key],
			resolvedRefs:   resolved,
		})
		recordStatusErr(err, "Failed to update TLSRoute status", tlsRoutes[i].Name)
	}
	for i := range tlsCol.rejected {
		rej := &tlsCol.rejected[i]
		err := patchRouteStatus(ctx, r.Client, &rej.route, &rej.route.Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			rejectReason:   rej.reason,
			resolvedRefs:   resolvedRefsResultFor(reasonResolvedOK),
		})
		recordStatusErr(err, "Failed to update rejected TLSRoute status", rej.route.Name)
	}
	for i := range tlsCol.detached {
		err := pruneRouteParentStatus(ctx, r.Client, &tlsCol.detached[i], &tlsCol.detached[i].Status.Parents, gw.Name, gw.Namespace, r.ControllerName)
		recordStatusErr(err, "Failed to prune detached TLSRoute status", tlsCol.detached[i].Name)
	}

	for i := range tcpRoutes {
		key := targetKey(tcpRoutes[i].Namespace, "TCPRoute", tcpRoutes[i].Name)
		resolved := r.routeResolvedRefs(tcpRoutes[i].Namespace, "TCPRoute", tcpRouteObjRefs(&tcpRoutes[i]), xbCol, svcCol)
		err := patchRouteStatus(ctx, r.Client, &tcpRoutes[i], &tcpRoutes[i].Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			accessAffected: accessAffected[key],
			originAffected: originAffected[key],
			resolvedRefs:   resolved,
		})
		recordStatusErr(err, "Failed to update TCPRoute status", tcpRoutes[i].Name)
	}
	for i := range tcpCol.rejected {
		rej := &tcpCol.rejected[i]
		err := patchRouteStatus(ctx, r.Client, &rej.route, &rej.route.Status.Parents, routeStatusParams{
			controllerName: r.ControllerName,
			gwName:         gw.Name,
			gwNS:           gw.Namespace,
			rejectReason:   rej.reason,
			resolvedRefs:   resolvedRefsResultFor(reasonResolvedOK),
		})
		recordStatusErr(err, "Failed to update rejected TCPRoute status", rej.route.Name)
	}
	for i := range tcpCol.detached {
		err := pruneRouteParentStatus(ctx, r.Client, &tcpCol.detached[i], &tcpCol.detached[i].Status.Parents, gw.Name, gw.Namespace, r.ControllerName)
		recordStatusErr(err, "Failed to prune detached TCPRoute status", tcpCol.detached[i].Name)
	}

	// Patch XBackend ancestor status.
	if err := r.patchXBackendStatuses(ctx, gw, xbCol); err != nil {
		logger.Error(err, "Failed to update XBackend statuses")
		if statusErr == nil {
			statusErr = err
		}
	}

	gwKey := targetKey(gw.Namespace, "Gateway", gw.Name)
	listenerCounts := make([]ListenerRouteCount, 0, len(gw.Spec.Listeners))
	for _, listener := range gw.Spec.Listeners {
		listenerCounts = append(listenerCounts, ListenerRouteCount{
			Name:     listener.Name,
			Protocol: listener.Protocol,
			Count:    listenerCountsMap[listener.Name],
		})
	}
	if err := PatchGatewayStatus(ctx, r.Client, gw, tunnel.ID, listenerCounts, accessAffected[gwKey], originAffected[gwKey], dnsErr); err != nil {
		logger.Error(err, "Failed to update Gateway status")
		if statusErr == nil {
			statusErr = err
		}
	}

	if statusErr != nil {
		return statusErr
	}
	if dnsErr != nil {
		return dnsErr
	}

	return nil
}

// cleanup tears down the cloudflared Deployment and Secret first so active
// tunnel connections close before deleting the Cloudflare tunnel, then removes
// owned DNS records and prunes ancestor statuses.
func (r *GatewayReconciler) cleanup(ctx context.Context, gw *gwapiv1.Gateway) error {
	logger := log.FromContext(ctx)
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	deployName := DeploymentName(gw.Name)
	deployKey := types.NamespacedName{Name: deployName, Namespace: gw.Namespace}
	var deploy appsv1.Deployment
	err := r.Client.Get(ctx, deployKey, &deploy)
	if apierrors.IsNotFound(err) && r.APIReader != nil {
		err = r.APIReader.Get(ctx, deployKey, &deploy)
	}
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "Cleanup: failed to get deployment")
			recordErr(err)
		}
	} else {
		if err := r.Client.Delete(ctx, &deploy); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "Cleanup: failed to delete deployment")
			recordErr(err)
		} else {
			logger.Info("Cleanup: deleted deployment", "name", deployName)
		}
	}

	secretName := TunnelSecretName(gw.Name)
	secretKey := types.NamespacedName{Name: secretName, Namespace: gw.Namespace}
	var secret v1.Secret
	err = r.Client.Get(ctx, secretKey, &secret)
	if apierrors.IsNotFound(err) && r.APIReader != nil {
		err = r.APIReader.Get(ctx, secretKey, &secret)
	}
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "Cleanup: failed to get secret")
			recordErr(err)
		}
	} else {
		if err := r.Client.Delete(ctx, &secret); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "Cleanup: failed to delete secret")
			recordErr(err)
		} else {
			logger.Info("Cleanup: deleted secret", "name", secretName)
		}
	}

	tunnel, err := r.findTunnel(ctx, gw)
	if err != nil && !errors.Is(err, cfclient.ErrTunnelNotFound) {
		logger.Error(err, "Cleanup: failed to get tunnel")
		recordErr(err)
	} else if err == nil {
		if err := r.CloudflareClient.DeleteTunnel(ctx, tunnel.ID); err != nil {
			logger.Error(err, "Cleanup: failed to delete tunnel")
			recordErr(err)
		} else {
			logger.Info("Cleanup: deleted tunnel", "tunnel_id", tunnel.ID)
		}
	}

	if err := r.teardownDNS(ctx, gw); err != nil {
		logger.Error(err, "Cleanup: failed to delete DNS records")
		recordErr(err)
	}

	r.prunePolicyAncestorStatus(ctx, gw)
	if err := r.pruneXBackendAncestorStatus(ctx, gw); err != nil {
		logger.Error(err, "Cleanup: failed to prune XBackend ancestor status")
	}

	r.clearPushedState(gw.UID)
	return firstErr
}

// applyDeployment creates the cloudflared Deployment or updates only owned
// fields when they differ from the existing Deployment, preserving server
// defaults and annotations.
func (r *GatewayReconciler) applyDeployment(ctx context.Context, gw *gwapiv1.Gateway, desired *appsv1.Deployment) error {
	if err := controllerutil.SetControllerReference(gw, desired, r.Client.Scheme()); err != nil {
		return fmt.Errorf("setting controller reference on deployment: %w", err)
	}

	nn := types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}
	var existing appsv1.Deployment
	err := r.Client.Get(ctx, nn, &existing)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		if err := r.Client.Create(ctx, desired); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			// Deployment exists without the managed-by cache label; adopt it via APIReader.
			if err := r.apiReader().Get(ctx, nn, &existing); err != nil {
				return err
			}
		} else {
			return nil
		}
	}

	if deploymentMatchesDesired(&existing, desired) {
		return nil
	}

	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	maps.Copy(existing.Labels, desired.Labels)

	if len(desired.Annotations) > 0 {
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		maps.Copy(existing.Annotations, desired.Annotations)
	}

	existing.Spec.Replicas = desired.Spec.Replicas
	existing.Spec.Strategy = desired.Spec.Strategy
	existing.Spec.Template.Labels = desired.Spec.Template.Labels
	if len(desired.Spec.Template.Annotations) > 0 {
		if existing.Spec.Template.Annotations == nil {
			existing.Spec.Template.Annotations = map[string]string{}
		}
		maps.Copy(existing.Spec.Template.Annotations, desired.Spec.Template.Annotations)
	}
	existing.Spec.Template.Spec.NodeSelector = desired.Spec.Template.Spec.NodeSelector
	existing.Spec.Template.Spec.Tolerations = desired.Spec.Template.Spec.Tolerations
	existing.Spec.Template.Spec.Affinity = desired.Spec.Template.Spec.Affinity

	if len(existing.Spec.Template.Spec.Containers) == 1 && existing.Spec.Template.Spec.Containers[0].Name == desired.Spec.Template.Spec.Containers[0].Name {
		ec := &existing.Spec.Template.Spec.Containers[0]
		dc := &desired.Spec.Template.Spec.Containers[0]
		ec.Image = dc.Image
		ec.Args = dc.Args
		ec.SecurityContext = dc.SecurityContext
		ec.Env = dc.Env
		ec.Ports = dc.Ports
		ec.Resources = dc.Resources
	} else {
		existing.Spec.Template.Spec.Containers = desired.Spec.Template.Spec.Containers
	}

	return r.Client.Update(ctx, &existing)
}

func deploymentMatchesDesired(existing, desired *appsv1.Deployment) bool {
	if !mapContainsAll(existing.Labels, desired.Labels) {
		return false
	}
	if !mapContainsAll(existing.Annotations, desired.Annotations) {
		return false
	}
	if !apiequality.Semantic.DeepEqual(existing.Spec.Replicas, desired.Spec.Replicas) {
		return false
	}
	if !apiequality.Semantic.DeepEqual(existing.Spec.Strategy, desired.Spec.Strategy) {
		return false
	}
	et := &existing.Spec.Template
	dt := &desired.Spec.Template
	if !apiequality.Semantic.DeepEqual(et.Labels, dt.Labels) ||
		!mapContainsAll(et.Annotations, dt.Annotations) ||
		!apiequality.Semantic.DeepEqual(et.Spec.NodeSelector, dt.Spec.NodeSelector) ||
		!apiequality.Semantic.DeepEqual(et.Spec.Tolerations, dt.Spec.Tolerations) ||
		!apiequality.Semantic.DeepEqual(et.Spec.Affinity, dt.Spec.Affinity) {
		return false
	}
	if len(et.Spec.Containers) != len(dt.Spec.Containers) || len(et.Spec.Containers) == 0 {
		return false
	}
	ec := &et.Spec.Containers[0]
	dc := &dt.Spec.Containers[0]
	return ec.Name == dc.Name &&
		ec.Image == dc.Image &&
		apiequality.Semantic.DeepEqual(ec.Args, dc.Args) &&
		apiequality.Semantic.DeepEqual(ec.SecurityContext, dc.SecurityContext) &&
		apiequality.Semantic.DeepEqual(ec.Env, dc.Env) &&
		apiequality.Semantic.DeepEqual(ec.Ports, dc.Ports) &&
		apiequality.Semantic.DeepEqual(ec.Resources, dc.Resources)
}

func mapContainsAll(haystack, needle map[string]string) bool {
	for k, v := range needle {
		if haystack[k] != v {
			return false
		}
	}
	return true
}

type rejectedRoute[T any] struct {
	route  T
	reason gwapiv1.RouteConditionReason
}

type collectedRoutes[T any] struct {
	routes             []T
	effectiveHostnames [][]gwapiv1.Hostname
	rejected           []rejectedRoute[T]
	detached           []T
}

type collectedHTTPRoutes collectedRoutes[gwapiv1.HTTPRoute]

func (c collectedHTTPRoutes) withEffectiveHostnames() []gwapiv1.HTTPRoute {
	out := make([]gwapiv1.HTTPRoute, len(c.routes))
	for i := range c.routes {
		out[i] = c.routes[i]
		out[i].Spec.Hostnames = c.effectiveHostnames[i]
	}
	return out
}

type collectedGRPCRoutes collectedRoutes[gwapiv1.GRPCRoute]

func (c collectedGRPCRoutes) withEffectiveHostnames() []gwapiv1.GRPCRoute {
	out := make([]gwapiv1.GRPCRoute, len(c.routes))
	for i := range c.routes {
		out[i] = c.routes[i]
		out[i].Spec.Hostnames = c.effectiveHostnames[i]
	}
	return out
}

type collectedTLSRoutes collectedRoutes[gwapiv1.TLSRoute]

func (c collectedTLSRoutes) withEffectiveHostnames() []gwapiv1.TLSRoute {
	out := make([]gwapiv1.TLSRoute, len(c.routes))
	for i := range c.routes {
		out[i] = c.routes[i]
		out[i].Spec.Hostnames = c.effectiveHostnames[i]
	}
	return out
}

func (r *GatewayReconciler) listCandidateRoutes(ctx context.Context, gw *gwapiv1.Gateway, list client.ObjectList, statusList client.ObjectList) error {
	if !r.indexed {
		if err := r.Client.List(ctx, list); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				return nil
			}
			return err
		}
		return nil
	}
	gwKey := gw.Namespace + "/" + gw.Name
	if err := r.Client.List(ctx, list, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(routeParentGatewayIndex, gwKey),
	}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if err := r.Client.List(ctx, statusList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(routeStatusParentIndex, gwKey),
	}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	return nil
}

func (r *GatewayReconciler) collectHTTPRoutes(ctx context.Context, gw *gwapiv1.Gateway, listenerCounts map[gwapiv1.SectionName]int32) (collectedHTTPRoutes, error) {
	var routeList, statusList gwapiv1.HTTPRouteList
	if err := r.listCandidateRoutes(ctx, gw, &routeList, &statusList); err != nil {
		return collectedHTTPRoutes{}, err
	}

	seen := map[types.NamespacedName]bool{}
	var col collectedHTTPRoutes
	process := func(route gwapiv1.HTTPRoute) error {
		key := client.ObjectKeyFromObject(&route)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if !routeReferencesGateway(route.Spec.ParentRefs, gw, route.Namespace) {
			if findParentStatusIndex(route.Status.Parents, gw.Name, gw.Namespace, r.ControllerName) >= 0 {
				col.detached = append(col.detached, route)
			}
			return nil
		}
		hostnames, listeners, rejectReason, err := routeAttachmentHostnames(
			ctx, r.Client, gw, route.Spec.ParentRefs, route.Namespace, "HTTPRoute", route.Spec.Hostnames,
		)
		if err != nil {
			return err
		}
		if rejectReason != "" {
			col.rejected = append(col.rejected, rejectedRoute[gwapiv1.HTTPRoute]{route: route, reason: rejectReason})
			return nil
		}
		for _, ln := range listeners {
			listenerCounts[ln]++
		}
		col.routes = append(col.routes, route)
		col.effectiveHostnames = append(col.effectiveHostnames, hostnames)
		return nil
	}
	for _, route := range routeList.Items {
		if err := process(route); err != nil {
			return collectedHTTPRoutes{}, err
		}
	}
	for _, route := range statusList.Items {
		if err := process(route); err != nil {
			return collectedHTTPRoutes{}, err
		}
	}
	return col, nil
}

func (r *GatewayReconciler) collectGRPCRoutes(ctx context.Context, gw *gwapiv1.Gateway, listenerCounts map[gwapiv1.SectionName]int32) (collectedGRPCRoutes, error) {
	var routeList, statusList gwapiv1.GRPCRouteList
	if err := r.listCandidateRoutes(ctx, gw, &routeList, &statusList); err != nil {
		return collectedGRPCRoutes{}, err
	}

	seen := map[types.NamespacedName]bool{}
	var col collectedGRPCRoutes
	process := func(route gwapiv1.GRPCRoute) error {
		key := client.ObjectKeyFromObject(&route)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if !routeReferencesGateway(route.Spec.ParentRefs, gw, route.Namespace) {
			if findParentStatusIndex(route.Status.Parents, gw.Name, gw.Namespace, r.ControllerName) >= 0 {
				col.detached = append(col.detached, route)
			}
			return nil
		}
		hostnames, listeners, rejectReason, err := routeAttachmentHostnames(
			ctx, r.Client, gw, route.Spec.ParentRefs, route.Namespace, "GRPCRoute", route.Spec.Hostnames,
		)
		if err != nil {
			return err
		}
		if rejectReason != "" {
			col.rejected = append(col.rejected, rejectedRoute[gwapiv1.GRPCRoute]{route: route, reason: rejectReason})
			return nil
		}
		for _, ln := range listeners {
			listenerCounts[ln]++
		}
		col.routes = append(col.routes, route)
		col.effectiveHostnames = append(col.effectiveHostnames, hostnames)
		return nil
	}
	for _, route := range routeList.Items {
		if err := process(route); err != nil {
			return collectedGRPCRoutes{}, err
		}
	}
	for _, route := range statusList.Items {
		if err := process(route); err != nil {
			return collectedGRPCRoutes{}, err
		}
	}
	return col, nil
}

func (r *GatewayReconciler) collectTLSRoutes(ctx context.Context, gw *gwapiv1.Gateway, listenerCounts map[gwapiv1.SectionName]int32) (collectedTLSRoutes, error) {
	var routeList, statusList gwapiv1.TLSRouteList
	if err := r.listCandidateRoutes(ctx, gw, &routeList, &statusList); err != nil {
		return collectedTLSRoutes{}, err
	}

	seen := map[types.NamespacedName]bool{}
	var col collectedTLSRoutes
	process := func(route gwapiv1.TLSRoute) error {
		key := client.ObjectKeyFromObject(&route)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if !routeReferencesGateway(route.Spec.ParentRefs, gw, route.Namespace) {
			if findParentStatusIndex(route.Status.Parents, gw.Name, gw.Namespace, r.ControllerName) >= 0 {
				col.detached = append(col.detached, route)
			}
			return nil
		}
		hostnames, listeners, rejectReason, err := routeAttachmentHostnames(
			ctx, r.Client, gw, route.Spec.ParentRefs, route.Namespace, "TLSRoute", route.Spec.Hostnames,
		)
		if err != nil {
			return err
		}
		if rejectReason != "" {
			col.rejected = append(col.rejected, rejectedRoute[gwapiv1.TLSRoute]{route: route, reason: rejectReason})
			return nil
		}
		for _, ln := range listeners {
			listenerCounts[ln]++
		}
		col.routes = append(col.routes, route)
		col.effectiveHostnames = append(col.effectiveHostnames, hostnames)
		return nil
	}
	for _, route := range routeList.Items {
		if err := process(route); err != nil {
			return collectedTLSRoutes{}, err
		}
	}
	for _, route := range statusList.Items {
		if err := process(route); err != nil {
			return collectedTLSRoutes{}, err
		}
	}
	return col, nil
}

func (r *GatewayReconciler) collectTCPRoutes(ctx context.Context, gw *gwapiv1.Gateway, listenerCounts map[gwapiv1.SectionName]int32) (collectedRoutes[gwapiv1.TCPRoute], error) {
	var routeList, statusList gwapiv1.TCPRouteList
	if err := r.listCandidateRoutes(ctx, gw, &routeList, &statusList); err != nil {
		return collectedRoutes[gwapiv1.TCPRoute]{}, err
	}

	seen := map[types.NamespacedName]bool{}
	var col collectedRoutes[gwapiv1.TCPRoute]
	process := func(route gwapiv1.TCPRoute) error {
		key := client.ObjectKeyFromObject(&route)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if !routeReferencesGateway(route.Spec.ParentRefs, gw, route.Namespace) {
			if findParentStatusIndex(route.Status.Parents, gw.Name, gw.Namespace, r.ControllerName) >= 0 {
				col.detached = append(col.detached, route)
			}
			return nil
		}
		_, listeners, rejectReason, err := routeAttachmentHostnames(
			ctx, r.Client, gw, route.Spec.ParentRefs, route.Namespace, "TCPRoute", nil,
		)
		if err != nil {
			return err
		}
		if rejectReason != "" {
			col.rejected = append(col.rejected, rejectedRoute[gwapiv1.TCPRoute]{route: route, reason: rejectReason})
			return nil
		}
		for _, ln := range listeners {
			listenerCounts[ln]++
		}
		col.routes = append(col.routes, route)
		return nil
	}
	for _, route := range routeList.Items {
		if err := process(route); err != nil {
			return collectedRoutes[gwapiv1.TCPRoute]{}, err
		}
	}
	for _, route := range statusList.Items {
		if err := process(route); err != nil {
			return collectedRoutes[gwapiv1.TCPRoute]{}, err
		}
	}
	return col, nil
}

// collectUnsupportedMatchRoutes returns the set of route identity keys
// (namespace/kind/name) that produced at least one ingress rule whose source
// match used a dimension Cloudflare cannot enforce.
func collectUnsupportedMatchRoutes(rules []cfclient.BuiltRule) map[string]bool {
	out := map[string]bool{}
	for i := range rules {
		if rules[i].UnsupportedMatch {
			out[targetKey(rules[i].RouteNamespace, rules[i].RouteKind, rules[i].RouteName)] = true
		}
	}
	return out
}
