package controller

import (
	"context"
	"fmt"

	cfv1alpha1 "github.com/mccormickt/cloudflared-gateway/api/v1alpha1"
	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// listOriginPolicies returns all CloudflareOriginPolicy resources across the
// given namespaces plus any policies carrying an ancestor entry for gw.
func (r *GatewayReconciler) listOriginPolicies(ctx context.Context, gw *gwapiv1.Gateway, namespaces []string) ([]cfv1alpha1.CloudflareOriginPolicy, error) {
	seen := map[types.NamespacedName]bool{}
	var out []cfv1alpha1.CloudflareOriginPolicy
	appendUnique := func(items []cfv1alpha1.CloudflareOriginPolicy) {
		for i := range items {
			key := client.ObjectKeyFromObject(&items[i])
			if !seen[key] {
				seen[key] = true
				out = append(out, items[i])
			}
		}
	}

	if !r.indexed {
		var list cfv1alpha1.CloudflareOriginPolicyList
		if err := r.Client.List(ctx, &list); err != nil {
			return nil, fmt.Errorf("listing CloudflareOriginPolicy resources: %w", err)
		}
		appendUnique(list.Items)
		return out, nil
	}

	for _, ns := range namespaces {
		var list cfv1alpha1.CloudflareOriginPolicyList
		if err := r.Client.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return nil, fmt.Errorf("listing CloudflareOriginPolicy resources in %s: %w", ns, err)
		}
		appendUnique(list.Items)
	}
	if gw != nil {
		var staleList cfv1alpha1.CloudflareOriginPolicyList
		if err := r.Client.List(ctx, &staleList, &client.ListOptions{
			FieldSelector: fields.OneTermEqualSelector(policyAncestorGatewayIndex, gw.Namespace+"/"+gw.Name),
		}); err != nil {
			return nil, fmt.Errorf("listing CloudflareOriginPolicy ancestors for %s/%s: %w", gw.Namespace, gw.Name, err)
		}
		appendUnique(staleList.Items)
	}
	return out, nil
}

// originRequestFromPolicy translates a CloudflareOriginPolicy spec into the
// controller's SDK-agnostic domain OriginRequest.
func originRequestFromPolicy(p *cfv1alpha1.CloudflareOriginPolicy) *cfclient.OriginRequest {
	s := &p.Spec
	o := &cfclient.OriginRequest{
		ProxyType:              s.ProxyType,
		DisableChunkedEncoding: s.DisableChunkedEncoding,
		NoHappyEyeballs:        s.NoHappyEyeballs,
		HTTP2Origin:            s.HTTP2Origin,
		MatchSNIToHost:         s.MatchSNIToHost,
	}
	if s.KeepAliveConnections != nil {
		o.KeepAliveConnections = new(int(*s.KeepAliveConnections))
	}
	if s.KeepAliveTimeout != nil {
		o.KeepAliveTimeout = &s.KeepAliveTimeout.Duration
	}
	if s.TLSTimeout != nil {
		o.TLSTimeout = &s.TLSTimeout.Duration
	}
	if s.TCPKeepAlive != nil {
		o.TCPKeepAlive = &s.TCPKeepAlive.Duration
	}
	return o
}

// originPolicyForTarget returns the winning CloudflareOriginPolicy in targetNS
// targeting the given kind/name, or nil (oldest wins per GEP-713).
func originPolicyForTarget(policies []cfv1alpha1.CloudflareOriginPolicy, targetNS, kind, name string) *cfv1alpha1.CloudflareOriginPolicy {
	if targetNS == "" {
		targetNS = "default"
	}
	var winner *cfv1alpha1.CloudflareOriginPolicy
	for i := range policies {
		pNS := policies[i].Namespace
		if pNS == "" {
			pNS = "default"
		}
		if pNS != targetNS || !targetsResource(policies[i].Spec.TargetRefs, gwapiv1.GroupName, kind, name) {
			continue
		}
		if winner == nil || policyOlderThan(&policies[i], winner) {
			winner = &policies[i]
		}
	}
	return winner
}

// effectiveOriginRequest resolves the inherited origin config for a route:
// a Gateway-level policy provides defaults, a route-level policy overrides them.
func effectiveOriginRequest(policies []cfv1alpha1.CloudflareOriginPolicy, gwNS, gwName, routeNS, routeKind, routeName string) *cfclient.OriginRequest {
	var gwCfg, routeCfg *cfclient.OriginRequest
	if p := originPolicyForTarget(policies, gwNS, "Gateway", gwName); p != nil {
		gwCfg = originRequestFromPolicy(p)
	}
	if p := originPolicyForTarget(policies, routeNS, routeKind, routeName); p != nil {
		routeCfg = originRequestFromPolicy(p)
	}
	return cfclient.MergeOriginRequest(routeCfg, gwCfg)
}

// patchOriginPolicyStatuses sets GEP-713 ancestor status on CloudflareOriginPolicy
// resources that target this Gateway or one of its attached routes, skipping
// no-op status writes. Returns the set of target keys (namespace/kind/name)
// affected by an accepted policy.
func (r *GatewayReconciler) patchOriginPolicyStatuses(ctx context.Context, policies []cfv1alpha1.CloudflareOriginPolicy, gw *gwapiv1.Gateway, valid map[string]bool) (map[string]bool, error) {
	logger := log.FromContext(ctx)
	all := make([]policyTarget, len(policies))
	for i := range policies {
		all[i] = policyTarget{obj: &policies[i], refs: policies[i].Spec.TargetRefs}
	}

	routeOverrideExists := false
	for i := range policies {
		if targetsAnyRoute(all[i].refs) {
			if accepted, _, _ := evaluatePolicyAcceptance(all[i], all, valid); accepted {
				routeOverrideExists = true
				break
			}
		}
	}

	ancestor := gatewayAncestorRef(gw)
	affected := map[string]bool{}
	var firstErr error
	for i := range policies {
		prev := policies[i].Status.DeepCopy()
		accepted, reason, msg := evaluatePolicyAcceptance(all[i], all, valid)
		if reason == "TargetNotFound" {
			if removeAncestor(&policies[i].Status, ancestor, r.ControllerName) {
				if err := r.Client.Status().Update(ctx, &policies[i]); err != nil {
					logger.Error(err, "Failed to prune stale CloudflareOriginPolicy ancestor status", "policy", policies[i].Name)
					if firstErr == nil {
						firstErr = err
					}
				}
			}
			continue
		}
		upsertAncestorCondition(&policies[i].Status, ancestor, r.ControllerName,
			acceptedCondition(policies[i].Generation, accepted, reason, msg))
		if policies[i].Namespace == gw.Namespace && targetsResource(all[i].refs, gwapiv1.GroupName, "Gateway", gw.Name) {
			upsertAncestorCondition(&policies[i].Status, ancestor, r.ControllerName,
				overriddenCondition(policies[i].Generation, accepted && routeOverrideExists))
		}
		if !apiequality.Semantic.DeepEqual(prev, &policies[i].Status) {
			if err := r.Client.Status().Update(ctx, &policies[i]); err != nil {
				logger.Error(err, "Failed to update CloudflareOriginPolicy status", "policy", policies[i].Name)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		if accepted {
			addAffectedTargets(affected, policies[i].Namespace, all[i].refs, valid)
		}
	}
	return affected, firstErr
}

// applyOriginPolicies merges effective origin config into ingress rules by route
// identity (namespace/kind/name), independent of rule order.
func applyOriginPolicies(policies []cfv1alpha1.CloudflareOriginPolicy, gwNS, gwName string, rules []cfclient.BuiltRule) {
	cache := map[string]*cfclient.OriginRequest{}
	for i := range rules {
		key := targetKey(rules[i].RouteNamespace, rules[i].RouteKind, rules[i].RouteName)
		cfg, ok := cache[key]
		if !ok {
			cfg = effectiveOriginRequest(policies, gwNS, gwName, rules[i].RouteNamespace, rules[i].RouteKind, rules[i].RouteName)
			cache[key] = cfg
		}
		if cfg == nil {
			continue
		}
		base := rules[i].OriginRequest
		if base == nil {
			base = &cfclient.OriginRequest{}
		}
		rules[i].OriginRequest = cfclient.MergeOriginRequest(base, cfg)
	}
}
