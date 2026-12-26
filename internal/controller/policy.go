package controller

import (
	"fmt"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// validPolicyTargets returns the set of target keys (namespace/kind/name) an
// origin policy may validly attach to for this Gateway: the Gateway itself and
// every attached route.
func validPolicyTargets(gw *gwapiv1.Gateway, http []gwapiv1.HTTPRoute, grpc []gwapiv1.GRPCRoute, tls []gwapiv1.TLSRoute, tcp []gwapiv1.TCPRoute) map[string]bool {
	valid := map[string]bool{targetKey(gw.Namespace, "Gateway", gw.Name): true}
	for i := range http {
		valid[targetKey(http[i].Namespace, "HTTPRoute", http[i].Name)] = true
	}
	for i := range grpc {
		valid[targetKey(grpc[i].Namespace, "GRPCRoute", grpc[i].Name)] = true
	}
	for i := range tls {
		valid[targetKey(tls[i].Namespace, "TLSRoute", tls[i].Name)] = true
	}
	for i := range tcp {
		valid[targetKey(tcp[i].Namespace, "TCPRoute", tcp[i].Name)] = true
	}
	return valid
}

// validAccessPolicyTargets returns the set of target keys (namespace/kind/name)
// a CloudflareAccessPolicy may validly attach to: the Gateway and its HTTP/gRPC routes.
func validAccessPolicyTargets(gw *gwapiv1.Gateway, http []gwapiv1.HTTPRoute, grpc []gwapiv1.GRPCRoute) map[string]bool {
	valid := map[string]bool{targetKey(gw.Namespace, "Gateway", gw.Name): true}
	for i := range http {
		valid[targetKey(http[i].Namespace, "HTTPRoute", http[i].Name)] = true
	}
	for i := range grpc {
		valid[targetKey(grpc[i].Namespace, "GRPCRoute", grpc[i].Name)] = true
	}
	return valid
}

// policyNamespaces returns the deduplicated set of namespaces that can hold
// local policies targeting this Gateway or its attached routes.
func policyNamespaces(gw *gwapiv1.Gateway, http []gwapiv1.HTTPRoute, grpc []gwapiv1.GRPCRoute, tls []gwapiv1.TLSRoute, tcp []gwapiv1.TCPRoute) []string {
	seen := map[string]bool{gw.Namespace: true}
	out := []string{gw.Namespace}
	add := func(ns string) {
		if !seen[ns] {
			seen[ns] = true
			out = append(out, ns)
		}
	}
	for i := range http {
		add(http[i].Namespace)
	}
	for i := range grpc {
		add(grpc[i].Namespace)
	}
	for i := range tls {
		add(tls[i].Namespace)
	}
	for i := range tcp {
		add(tcp[i].Namespace)
	}
	return out
}

// maxPolicyAncestors caps the ancestors list per GEP-713.
const maxPolicyAncestors = 16

// PolicyAffected condition types set on objects (Gateways, routes) that a policy
// is acting on, for discoverability per GEP-713.
const (
	accessPolicyAffectedConditionType = "cloudflare.jan0ski.net/CloudflareAccessPolicyAffected"
	originPolicyAffectedConditionType = "cloudflare.jan0ski.net/CloudflareOriginPolicyAffected"
)

// setGatewayPolicyAffected sets the per-kind PolicyAffected conditions on a
// Gateway, reflecting whether an accepted policy of each kind currently targets it.
func setGatewayPolicyAffected(gw *gwapiv1.Gateway, accessAffected, originAffected bool) {
	setGatewayPolicyAffectedCondition(gw, accessPolicyAffectedConditionType, "CloudflareAccessPolicy", accessAffected)
	setGatewayPolicyAffectedCondition(gw, originPolicyAffectedConditionType, "CloudflareOriginPolicy", originAffected)
}

func setGatewayPolicyAffectedCondition(gw *gwapiv1.Gateway, condType, kind string, affected bool) {
	status := metav1.ConditionTrue
	reason := "PolicyAffected"
	message := fmt.Sprintf("Object is affected by a %s", kind)
	if !affected {
		status = metav1.ConditionFalse
		reason = "NoPolicyAttached"
		message = fmt.Sprintf("Object is not affected by any %s", kind)
	}
	apimeta.SetStatusCondition(&gw.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: gw.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// overriddenCondition builds the GEP-713 Overridden condition for an inherited
// policy whose defaults are superseded by a more-specific policy on some routes.
func overriddenCondition(generation int64, overridden bool) metav1.Condition {
	status := metav1.ConditionFalse
	reason := "Accepted"
	message := "Policy is not overridden"
	if overridden {
		status = metav1.ConditionTrue
		reason = "Overridden"
		message = "Gateway-level defaults are overridden by a route-level policy for some routes"
	}
	return metav1.Condition{
		Type:               "Overridden",
		Status:             status,
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	}
}

// gatewayAncestorRef builds the PolicyAncestorStatus ancestorRef for a Gateway.
func gatewayAncestorRef(gw *gwapiv1.Gateway) gwapiv1.ParentReference {
	return gwapiv1.ParentReference{
		Group:     new(gwapiv1.Group(gwapiv1.GroupName)),
		Kind:      new(gwapiv1.Kind("Gateway")),
		Namespace: new(gwapiv1.Namespace(gw.Namespace)),
		Name:      gwapiv1.ObjectName(gw.Name),
	}
}

func ancestorRefEqual(a, b gwapiv1.ParentReference) bool {
	return a.Name == b.Name &&
		derefNamespace(a.Namespace) == derefNamespace(b.Namespace)
}

func derefNamespace(ns *gwapiv1.Namespace) string {
	if ns == nil {
		return ""
	}
	return string(*ns)
}

// acceptedCondition builds the standard Accepted condition for a policy.
func acceptedCondition(generation int64, accepted bool, reason, message string) metav1.Condition {
	status := metav1.ConditionTrue
	if !accepted {
		status = metav1.ConditionFalse
	}
	return metav1.Condition{
		Type:               "Accepted",
		Status:             status,
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	}
}

// upsertAncestorCondition sets a condition on the PolicyAncestorStatus entry for
// the given ancestor/controller, creating the entry if needed.
func upsertAncestorCondition(status *gwapiv1.PolicyStatus, ancestor gwapiv1.ParentReference, controllerName gwapiv1.GatewayController, cond metav1.Condition) {
	for i := range status.Ancestors {
		a := &status.Ancestors[i]
		if ancestorRefEqual(a.AncestorRef, ancestor) && a.ControllerName == controllerName {
			apimeta.SetStatusCondition(&a.Conditions, cond)
			return
		}
	}
	if len(status.Ancestors) >= maxPolicyAncestors {
		return
	}
	var conds []metav1.Condition
	apimeta.SetStatusCondition(&conds, cond)
	status.Ancestors = append(status.Ancestors, gwapiv1.PolicyAncestorStatus{
		AncestorRef:    ancestor,
		ControllerName: controllerName,
		Conditions:     conds,
	})
}

// removeAncestor deletes the PolicyAncestorStatus entry for the given ancestor
// and controller, returning true if an entry was removed.
func removeAncestor(status *gwapiv1.PolicyStatus, ancestor gwapiv1.ParentReference, controllerName gwapiv1.GatewayController) bool {
	for i := range status.Ancestors {
		a := &status.Ancestors[i]
		if ancestorRefEqual(a.AncestorRef, ancestor) && a.ControllerName == controllerName {
			status.Ancestors = append(status.Ancestors[:i], status.Ancestors[i+1:]...)
			return true
		}
	}
	return false
}

// targetKey is the dedup key for a policy targetRef (namespace/kind/name within the group).
func targetKey(namespace, kind, name string) string {
	if namespace == "" {
		namespace = "default"
	}
	return namespace + "/" + kind + "/" + name
}

// addAffectedTargets records the valid targetRefs of an accepted policy.
func addAffectedTargets(affected map[string]bool, policyNS string, refs []gwapiv1.LocalPolicyTargetReference, valid map[string]bool) {
	for _, ref := range refs {
		key := targetKey(policyNS, string(ref.Kind), string(ref.Name))
		if valid[key] {
			affected[key] = true
		}
	}
}

// routeKinds are the route target kinds an inherited policy can be overridden at.
var routeKinds = []string{"HTTPRoute", "GRPCRoute", "TLSRoute", "TCPRoute"}

// targetsAnyAttachedRoute reports whether any targetRef points at a route kind
// that is currently attached to this Gateway (present in valid).
func targetsAnyAttachedRoute(policyNS string, refs []gwapiv1.LocalPolicyTargetReference, valid map[string]bool) bool {
	for _, ref := range refs {
		if string(ref.Group) != gwapiv1.GroupName {
			continue
		}
		if slices.Contains(routeKinds, string(ref.Kind)) && valid[targetKey(policyNS, string(ref.Kind), string(ref.Name))] {
			return true
		}
	}
	return false
}

// policyTarget pairs a policy's identity with its targetRefs for acceptance evaluation.
type policyTarget struct {
	obj  metav1.Object
	refs []gwapiv1.LocalPolicyTargetReference
}

// buildPolicyWinners computes the oldest winning policy per valid target key
// (namespace/kind/name) in O(P) time.
func buildPolicyWinners(all []policyTarget, valid map[string]bool) map[string]metav1.Object {
	winners := make(map[string]metav1.Object)
	for _, pt := range all {
		ns := pt.obj.GetNamespace()
		for _, ref := range pt.refs {
			if string(ref.Group) != gwapiv1.GroupName {
				continue
			}
			key := targetKey(ns, string(ref.Kind), string(ref.Name))
			if !valid[key] {
				continue
			}
			if cur, exists := winners[key]; !exists || policyOlderThan(pt.obj, cur) {
				winners[key] = pt.obj
			}
		}
	}
	return winners
}

// evaluatePolicyAcceptanceWithWinners evaluates one policy against precomputed
// per-target winners in O(len(self.refs)) time.
func evaluatePolicyAcceptanceWithWinners(self policyTarget, winners map[string]metav1.Object, valid map[string]bool) (bool, string, string) {
	selfNS := self.obj.GetNamespace()
	matchedValid := false
	for _, ref := range self.refs {
		if string(ref.Group) != gwapiv1.GroupName {
			continue
		}
		key := targetKey(selfNS, string(ref.Kind), string(ref.Name))
		if !valid[key] {
			continue
		}
		matchedValid = true
		if winner := winners[key]; winner != nil && (winner.GetName() != self.obj.GetName() || winner.GetNamespace() != selfNS) {
			return false, "Conflicted", "conflicted by an older policy targeting " + key
		}
	}
	if !matchedValid {
		return false, "TargetNotFound", "no targetRef matches the Gateway or an attached route"
	}
	return true, "Accepted", "Policy is accepted"
}

// evaluatePolicyAcceptance applies the GEP-713 acceptance/conflict rule for one
// policy against its peers in the same namespace, restricted to the targets
// valid for the current Gateway.
func evaluatePolicyAcceptance(self policyTarget, all []policyTarget, valid map[string]bool) (bool, string, string) {
	return evaluatePolicyAcceptanceWithWinners(self, buildPolicyWinners(all, valid), valid)
}

// policyOlderThan reports whether policy a should win over b under the GEP-713
// conflict rule: the oldest creationTimestamp wins, ties broken by namespaced
// name (namespace, then name).
func policyOlderThan(a, b metav1.Object) bool {
	at := a.GetCreationTimestamp()
	bt := b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	if a.GetNamespace() != b.GetNamespace() {
		return a.GetNamespace() < b.GetNamespace()
	}
	return a.GetName() < b.GetName()
}
