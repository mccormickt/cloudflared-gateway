package controller

import (
	"context"
	"fmt"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// PatchGatewayClassStatus sets the Accepted condition on a GatewayClass and
// skips the API write when the status is unchanged.
func PatchGatewayClassStatus(ctx context.Context, c client.Client, gc *gwapiv1.GatewayClass, accepted bool, reason, message string) error {
	orig := gc.DeepCopy()

	status := metav1.ConditionTrue
	if !accepted {
		status = metav1.ConditionFalse
	}
	apimeta.SetStatusCondition(&gc.Status.Conditions, metav1.Condition{
		Type:               string(gwapiv1.GatewayClassConditionStatusAccepted),
		Status:             status,
		ObservedGeneration: gc.Generation,
		Reason:             reason,
		Message:            message,
	})

	if apiequality.Semantic.DeepEqual(&orig.Status, &gc.Status) {
		return nil
	}
	return c.Status().Patch(ctx, gc, client.MergeFrom(orig))
}

// ListenerRouteCount tracks the number of attached routes per listener.
type ListenerRouteCount struct {
	Name     gwapiv1.SectionName
	Protocol gwapiv1.ProtocolType
	Count    int32
}

// PatchGatewayStatus sets Accepted+Programmed conditions, policy-affected
// conditions, and listener statuses on gw, skipping the API write when the
// status is unchanged.
func PatchGatewayStatus(ctx context.Context, c client.Client, gw *gwapiv1.Gateway, tunnelID string, listenerCounts []ListenerRouteCount, accessAffected, originAffected bool, dnsErr error) error {
	orig := gw.DeepCopy()

	setGatewayPolicyAffected(gw, accessAffected, originAffected)

	apimeta.SetStatusCondition(&gw.Status.Conditions, metav1.Condition{
		Type:               string(gwapiv1.GatewayConditionAccepted),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: gw.Generation,
		Reason:             string(gwapiv1.GatewayReasonAccepted),
		Message:            "Gateway is accepted",
	})

	programmedStatus := metav1.ConditionTrue
	programmedReason := string(gwapiv1.GatewayReasonProgrammed)
	programmedMsg := "Tunnel is configured"
	if dnsErr != nil {
		programmedStatus = metav1.ConditionFalse
		programmedReason = "DNSNotReady"
		programmedMsg = fmt.Sprintf("Tunnel is configured but DNS records are not ready: %v", dnsErr)
	}
	apimeta.SetStatusCondition(&gw.Status.Conditions, metav1.Condition{
		Type:               string(gwapiv1.GatewayConditionProgrammed),
		Status:             programmedStatus,
		ObservedGeneration: gw.Generation,
		Reason:             programmedReason,
		Message:            programmedMsg,
	})

	if tunnelID != "" {
		gw.Status.Addresses = []gwapiv1.GatewayStatusAddress{{
			Type:  new(gwapiv1.HostnameAddressType),
			Value: fmt.Sprintf("%s.cfargotunnel.com", tunnelID),
		}}
	}

	prevByName := make(map[gwapiv1.SectionName][]metav1.Condition, len(gw.Status.Listeners))
	for _, l := range gw.Status.Listeners {
		prevByName[l.Name] = append([]metav1.Condition(nil), l.Conditions...)
	}

	gw.Status.Listeners = make([]gwapiv1.ListenerStatus, 0, len(listenerCounts))
	for _, lc := range listenerCounts {
		supportedKinds := supportedKindsForProtocol(lc.Protocol)

		acceptedStatus := metav1.ConditionTrue
		acceptedReason, acceptedMsg := string(gwapiv1.ListenerReasonAccepted), "Listener is accepted"
		programmedStatus := metav1.ConditionTrue
		programmedReason, programmedMsg := string(gwapiv1.ListenerReasonProgrammed), "Listener is programmed"
		resolvedStatus := metav1.ConditionTrue
		resolvedReason, resolvedMsg := string(gwapiv1.ListenerReasonResolvedRefs), "All references resolved"

		if len(supportedKinds) == 0 {
			acceptedStatus = metav1.ConditionFalse
			acceptedReason, acceptedMsg = string(gwapiv1.ListenerReasonUnsupportedProtocol), fmt.Sprintf("Protocol %q is not supported", lc.Protocol)
			programmedStatus = metav1.ConditionFalse
			programmedReason, programmedMsg = string(gwapiv1.ListenerReasonInvalid), "Listener is not programmed: unsupported protocol"
			resolvedStatus = metav1.ConditionFalse
			resolvedReason, resolvedMsg = string(gwapiv1.ListenerReasonInvalidRouteKinds), "No supported route kinds for protocol"
		}

		conds := prevByName[lc.Name]
		apimeta.SetStatusCondition(&conds, metav1.Condition{
			Type:               string(gwapiv1.ListenerConditionAccepted),
			Status:             acceptedStatus,
			ObservedGeneration: gw.Generation,
			Reason:             acceptedReason,
			Message:            acceptedMsg,
		})
		apimeta.SetStatusCondition(&conds, metav1.Condition{
			Type:               string(gwapiv1.ListenerConditionProgrammed),
			Status:             programmedStatus,
			ObservedGeneration: gw.Generation,
			Reason:             programmedReason,
			Message:            programmedMsg,
		})
		apimeta.SetStatusCondition(&conds, metav1.Condition{
			Type:               string(gwapiv1.ListenerConditionResolvedRefs),
			Status:             resolvedStatus,
			ObservedGeneration: gw.Generation,
			Reason:             resolvedReason,
			Message:            resolvedMsg,
		})

		gw.Status.Listeners = append(gw.Status.Listeners, gwapiv1.ListenerStatus{
			Name:           lc.Name,
			AttachedRoutes: lc.Count,
			SupportedKinds: supportedKinds,
			Conditions:     conds,
		})
	}

	if apiequality.Semantic.DeepEqual(&orig.Status, &gw.Status) {
		return nil
	}
	return c.Status().Patch(ctx, gw, client.MergeFrom(orig))
}

// ResolvedRefsResult is a route's computed ResolvedRefs outcome.
type ResolvedRefsResult struct {
	OK      bool
	Reason  string
	Message string
}

// resolvedRefsResultFor maps an internal backend resolution reason to a route ResolvedRefs result.
func resolvedRefsResultFor(reason string) ResolvedRefsResult {
	switch reason {
	case reasonResolvedOK:
		return ResolvedRefsResult{OK: true, Reason: string(gwapiv1.RouteReasonResolvedRefs), Message: "All references resolved"}
	case reasonXBackendDisabled:
		return ResolvedRefsResult{Reason: string(gwapiv1.RouteReasonInvalidKind), Message: "XBackend support is disabled; install its experimental CRD and set experimental.backends.enabled=true or --enable-experimental-backends"}
	case reasonUnsupportedKind:
		return ResolvedRefsResult{Reason: string(gwapiv1.RouteReasonInvalidKind), Message: "Backend refers to a kind this controller cannot route to; use a Service or an XBackend"}
	case reasonBackendNotFound:
		return ResolvedRefsResult{Reason: string(gwapiv1.RouteReasonBackendNotFound), Message: "Referenced backend does not exist or Service does not expose the referenced TCP port"}
	case reasonRefNotPermitted:
		return ResolvedRefsResult{Reason: string(gwapiv1.RouteReasonRefNotPermitted), Message: "Cross-namespace backend reference is not permitted by any ReferenceGrant"}
	case reasonIncompatibleRouteKind:
		return ResolvedRefsResult{Reason: "IncompatibleRouteKind", Message: "Referenced XBackend's protocol and TLS mode do not match the transport this route kind carries"}
	case reasonInvalidBackendPort:
		return ResolvedRefsResult{Reason: reasonInvalidBackendPort, Message: "Set XBackend.spec.port.number to a value from 1 through 65535 and omit backendRef.port on routes; migrate spec.port.port to spec.port.number when upgrading from v1.6"}
	case reasonUnsupportedProtocol:
		return ResolvedRefsResult{Reason: "UnsupportedProtocol", Message: "Referenced XBackend uses a protocol or TLS mode Cloudflare tunnels cannot serve"}
	case reasonUnsupportedCACerts:
		return ResolvedRefsResult{Reason: "UnsupportedCACerts", Message: "Referenced XBackend pins custom caCertificateRefs, which are not supported; use wellKnownCACertificates: System"}
	case reasonUnsupportedTLSValidation:
		return ResolvedRefsResult{Reason: "UnsupportedTLSValidation", Message: "Referenced XBackend requires unsupported subjectAltNames or CA trust; use hostname validation with system CAs"}
	default:
		return ResolvedRefsResult{Reason: "InvalidBackend", Message: "Referenced backend could not be resolved"}
	}
}

// routeStatusParams describes the per-Gateway parent status to write on a route.
type routeStatusParams struct {
	controllerName   gwapiv1.GatewayController
	gwName           string
	gwNS             string
	rejectReason     gwapiv1.RouteConditionReason // empty when Accepted=True
	accessAffected   bool
	originAffected   bool
	partiallyInvalid bool
	resolvedRefs     ResolvedRefsResult
}

// patchRouteStatus updates the RouteParentStatus entry for a Gateway on any
// route object using Status().Patch and skips the API write when unchanged.
func patchRouteStatus(ctx context.Context, c client.Client, route client.Object, parents *[]gwapiv1.RouteParentStatus, p routeStatusParams) error {
	orig := route.DeepCopyObject().(client.Object)
	prev := make([]gwapiv1.RouteParentStatus, len(*parents))
	for i := range *parents {
		prev[i] = *(*parents)[i].DeepCopy()
	}

	existingIdx := findParentStatusIndex(*parents, route.GetNamespace(), p.gwName, p.gwNS, p.controllerName)
	var existingConds []metav1.Condition
	if existingIdx >= 0 {
		existingConds = (*parents)[existingIdx].Conditions
	}

	gen := route.GetGeneration()
	acceptedStatus := metav1.ConditionTrue
	acceptedReason := string(gwapiv1.RouteReasonAccepted)
	acceptedMsg := "Route is accepted"
	if p.rejectReason != "" {
		acceptedStatus = metav1.ConditionFalse
		acceptedReason = string(p.rejectReason)
		switch p.rejectReason {
		case gwapiv1.RouteReasonNoMatchingParent:
			acceptedMsg = "No listener matched the parentRef sectionName or port"
		case gwapiv1.RouteReasonNoMatchingListenerHostname:
			acceptedMsg = "Route hostnames do not intersect with any matching listener hostname"
		default:
			acceptedMsg = "Route is not allowed by listeners"
		}
	}

	var conds []metav1.Condition
	setRouteCond := func(cond metav1.Condition) {
		// Seed from prior condition with the same type so LastTransitionTime is preserved.
		if old := apimeta.FindStatusCondition(existingConds, cond.Type); old != nil {
			conds = append(conds, *old)
		}
		apimeta.SetStatusCondition(&conds, cond)
	}

	setRouteCond(metav1.Condition{
		Type:               string(gwapiv1.RouteConditionAccepted),
		Status:             acceptedStatus,
		ObservedGeneration: gen,
		Reason:             acceptedReason,
		Message:            acceptedMsg,
	})
	if p.accessAffected {
		setRouteCond(metav1.Condition{
			Type:               accessPolicyAffectedConditionType,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			Reason:             "PolicyAffected",
			Message:            "Object is affected by a CloudflareAccessPolicy",
		})
	}
	if p.originAffected {
		setRouteCond(metav1.Condition{
			Type:               originPolicyAffectedConditionType,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			Reason:             "PolicyAffected",
			Message:            "Object is affected by a CloudflareOriginPolicy",
		})
	}
	if p.partiallyInvalid {
		setRouteCond(metav1.Condition{
			Type:               string(gwapiv1.RouteConditionPartiallyInvalid),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gen,
			Reason:             string(gwapiv1.RouteReasonUnsupportedValue),
			Message:            "Some matches use method, header, or query-param dimensions Cloudflare tunnels cannot enforce; routing falls back to hostname and path",
		})
	}

	resolvedStatus := metav1.ConditionTrue
	if !p.resolvedRefs.OK {
		resolvedStatus = metav1.ConditionFalse
	}
	setRouteCond(metav1.Condition{
		Type:               string(gwapiv1.RouteConditionResolvedRefs),
		Status:             resolvedStatus,
		ObservedGeneration: gen,
		Reason:             p.resolvedRefs.Reason,
		Message:            p.resolvedRefs.Message,
	})

	parentStatus := gwapiv1.RouteParentStatus{
		ParentRef: gwapiv1.ParentReference{
			Group:     new(gwapiv1.Group(gwapiv1.GroupName)),
			Kind:      new(gwapiv1.Kind("Gateway")),
			Namespace: new(gwapiv1.Namespace(p.gwNS)),
			Name:      gwapiv1.ObjectName(p.gwName),
		},
		ControllerName: p.controllerName,
		Conditions:     conds,
	}

	if existingIdx >= 0 {
		(*parents)[existingIdx] = parentStatus
	} else {
		*parents = append(*parents, parentStatus)
	}

	if apiequality.Semantic.DeepEqual(prev, *parents) {
		return nil
	}
	return c.Status().Patch(ctx, route, client.MergeFrom(orig))
}

// pruneRouteParentStatus removes this Gateway's RouteParentStatus entry from a
// route that no longer references the Gateway.
func pruneRouteParentStatus(ctx context.Context, c client.Client, route client.Object, parents *[]gwapiv1.RouteParentStatus, gwName, gwNS string, controllerName gwapiv1.GatewayController) error {
	idx := findParentStatusIndex(*parents, route.GetNamespace(), gwName, gwNS, controllerName)
	if idx < 0 {
		return nil
	}
	orig := route.DeepCopyObject().(client.Object)
	*parents = append((*parents)[:idx], (*parents)[idx+1:]...)
	return c.Status().Patch(ctx, route, client.MergeFrom(orig))
}

func findParentStatusIndex(statuses []gwapiv1.RouteParentStatus, routeNS, gwName, gwNS string, controllerName gwapiv1.GatewayController) int {
	for i, s := range statuses {
		ns := routeNS
		if s.ParentRef.Namespace != nil {
			ns = string(*s.ParentRef.Namespace)
		}
		if string(s.ParentRef.Name) == gwName && ns == gwNS && s.ControllerName == controllerName {
			return i
		}
	}
	return -1
}

// supportedKindsForProtocol returns the route kinds supported by a listener protocol.
func supportedKindsForProtocol(protocol gwapiv1.ProtocolType) []gwapiv1.RouteGroupKind {
	group := new(gwapiv1.Group(gwapiv1.GroupName))
	switch protocol {
	case gwapiv1.HTTPProtocolType, gwapiv1.HTTPSProtocolType:
		return []gwapiv1.RouteGroupKind{
			{Group: group, Kind: "HTTPRoute"},
			{Group: group, Kind: "GRPCRoute"},
		}
	case gwapiv1.TLSProtocolType:
		return []gwapiv1.RouteGroupKind{{Group: group, Kind: "TLSRoute"}}
	case gwapiv1.TCPProtocolType:
		return []gwapiv1.RouteGroupKind{{Group: group, Kind: "TCPRoute"}}
	default:
		return nil
	}
}
