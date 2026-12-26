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

// acceptedOriginPolicies filters policies to those accepted under GEP-713
// conflict resolution against valid targets.
func acceptedOriginPolicies(policies []cfv1alpha1.CloudflareOriginPolicy, valid map[string]bool) []cfv1alpha1.CloudflareOriginPolicy {
	all := make([]policyTarget, len(policies))
	for i := range policies {
		all[i] = policyTarget{obj: &policies[i], refs: policies[i].Spec.TargetRefs}
	}
	winners := buildPolicyWinners(all, valid)
	var accepted []cfv1alpha1.CloudflareOriginPolicy
	for i := range policies {
		if ok, _, _ := evaluatePolicyAcceptanceWithWinners(all[i], winners, valid); ok {
			accepted = append(accepted, policies[i])
		}
	}
	return accepted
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

// patchOriginPolicyStatuses sets GEP-713 ancestor status on CloudflareOriginPolicy
// resources that target this Gateway or one of its attached routes, using
// Status().Patch and skipping no-op writes.
func (r *GatewayReconciler) patchOriginPolicyStatuses(ctx context.Context, policies []cfv1alpha1.CloudflareOriginPolicy, gw *gwapiv1.Gateway, valid map[string]bool) (map[string]bool, error) {
	logger := log.FromContext(ctx)
	all := make([]policyTarget, len(policies))
	for i := range policies {
		all[i] = policyTarget{obj: &policies[i], refs: policies[i].Spec.TargetRefs}
	}
	winners := buildPolicyWinners(all, valid)

	type evalResult struct {
		accepted bool
		reason   string
		msg      string
	}
	results := make([]evalResult, len(policies))
	routeOverrideExists := false
	for i := range policies {
		accepted, reason, msg := evaluatePolicyAcceptanceWithWinners(all[i], winners, valid)
		results[i] = evalResult{accepted: accepted, reason: reason, msg: msg}
		if accepted && targetsAnyAttachedRoute(policies[i].Namespace, all[i].refs, valid) {
			routeOverrideExists = true
		}
	}

	ancestor := gatewayAncestorRef(gw)
	affected := map[string]bool{}
	var firstErr error
	for i := range policies {
		orig := policies[i].DeepCopy()
		res := results[i]
		if res.reason == "TargetNotFound" {
			if removeAncestor(&policies[i].Status, ancestor, r.ControllerName) {
				if err := r.Client.Status().Patch(ctx, &policies[i], client.MergeFrom(orig)); err != nil {
					logger.Error(err, "Failed to prune stale CloudflareOriginPolicy ancestor status", "policy", policies[i].Name)
					if firstErr == nil {
						firstErr = err
					}
				}
			}
			continue
		}
		upsertAncestorCondition(&policies[i].Status, ancestor, r.ControllerName,
			acceptedCondition(policies[i].Generation, res.accepted, res.reason, res.msg))
		if policies[i].Namespace == gw.Namespace && targetsResource(all[i].refs, gwapiv1.GroupName, "Gateway", gw.Name) {
			upsertAncestorCondition(&policies[i].Status, ancestor, r.ControllerName,
				overriddenCondition(policies[i].Generation, res.accepted && routeOverrideExists))
		}
		if !apiequality.Semantic.DeepEqual(&orig.Status, &policies[i].Status) {
			if err := r.Client.Status().Patch(ctx, &policies[i], client.MergeFrom(orig)); err != nil {
				logger.Error(err, "Failed to patch CloudflareOriginPolicy status", "policy", policies[i].Name)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		if res.accepted {
			addAffectedTargets(affected, policies[i].Namespace, all[i].refs, valid)
		}
	}
	return affected, firstErr
}

// applyOriginPolicies merges effective origin config into ingress rules by route
// identity (namespace/kind/name) in O(P + R) time.
func applyOriginPolicies(policies []cfv1alpha1.CloudflareOriginPolicy, gwNS, gwName string, rules []cfclient.BuiltRule) {
	if len(policies) == 0 {
		return
	}
	byTarget := map[string]*cfv1alpha1.CloudflareOriginPolicy{}
	for i := range policies {
		p := &policies[i]
		for _, ref := range p.Spec.TargetRefs {
			if string(ref.Group) != gwapiv1.GroupName {
				continue
			}
			key := targetKey(p.Namespace, string(ref.Kind), string(ref.Name))
			if cur := byTarget[key]; cur == nil || policyOlderThan(p, cur) {
				byTarget[key] = p
			}
		}
	}

	var gwCfg *cfclient.OriginRequest
	if p := byTarget[targetKey(gwNS, "Gateway", gwName)]; p != nil {
		gwCfg = originRequestFromPolicy(p)
	}

	cache := map[string]*cfclient.OriginRequest{}
	for i := range rules {
		key := targetKey(rules[i].RouteNamespace, rules[i].RouteKind, rules[i].RouteName)
		cfg, ok := cache[key]
		if !ok {
			var routeCfg *cfclient.OriginRequest
			if p := byTarget[key]; p != nil {
				routeCfg = originRequestFromPolicy(p)
			}
			cfg = cfclient.MergeOriginRequest(routeCfg, gwCfg)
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
