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

// listAccessPolicies returns all CloudflareAccessPolicy resources across the
// given namespaces plus any policies carrying an ancestor entry for gw (so stale
// ancestor entries are pruned even after the last route in a namespace detaches).
func (r *GatewayReconciler) listAccessPolicies(ctx context.Context, gw *gwapiv1.Gateway, namespaces []string) ([]cfv1alpha1.CloudflareAccessPolicy, error) {
	seen := map[types.NamespacedName]bool{}
	var out []cfv1alpha1.CloudflareAccessPolicy
	appendUnique := func(items []cfv1alpha1.CloudflareAccessPolicy) {
		for i := range items {
			key := client.ObjectKeyFromObject(&items[i])
			if !seen[key] {
				seen[key] = true
				out = append(out, items[i])
			}
		}
	}

	if !r.indexed {
		var policyList cfv1alpha1.CloudflareAccessPolicyList
		if err := r.Client.List(ctx, &policyList); err != nil {
			return nil, fmt.Errorf("listing CloudflareAccessPolicy resources: %w", err)
		}
		appendUnique(policyList.Items)
		return out, nil
	}

	for _, ns := range namespaces {
		var policyList cfv1alpha1.CloudflareAccessPolicyList
		if err := r.Client.List(ctx, &policyList, client.InNamespace(ns)); err != nil {
			return nil, fmt.Errorf("listing CloudflareAccessPolicy resources in %s: %w", ns, err)
		}
		appendUnique(policyList.Items)
	}
	if gw != nil {
		var staleList cfv1alpha1.CloudflareAccessPolicyList
		if err := r.Client.List(ctx, &staleList, &client.ListOptions{
			FieldSelector: fields.OneTermEqualSelector(policyAncestorGatewayIndex, gw.Namespace+"/"+gw.Name),
		}); err != nil {
			return nil, fmt.Errorf("listing CloudflareAccessPolicy ancestors for %s/%s: %w", gw.Namespace, gw.Name, err)
		}
		appendUnique(staleList.Items)
	}
	return out, nil
}

// applyAccessPolicies sets originRequest.access on matching ingress rules by
// route identity (namespace/kind/name). A Gateway-level policy in gw.Namespace
// wins over route-level policies; otherwise each rule matches a policy in its
// own namespace.
func applyAccessPolicies(policies []cfv1alpha1.CloudflareAccessPolicy, rules []cfclient.BuiltRule, gw *gwapiv1.Gateway) []cfclient.BuiltRule {
	if len(policies) == 0 {
		return rules
	}

	gatewayAccessCfg := findAccessConfigForTarget(policies, gw.Namespace, gwapiv1.GroupName, "Gateway", gw.Name)

	for i := range rules {
		cfg := gatewayAccessCfg
		if cfg == nil {
			cfg = findAccessConfigForTarget(policies, rules[i].RouteNamespace, gwapiv1.GroupName, rules[i].RouteKind, rules[i].RouteName)
		}
		if cfg == nil {
			continue
		}
		if rules[i].OriginRequest == nil {
			rules[i].OriginRequest = &cfclient.OriginRequest{}
		}
		rules[i].OriginRequest.Access = cfg
	}

	return rules
}

// patchAccessPolicyStatuses sets GEP-713 ancestor status on CloudflareAccessPolicy
// resources that target this Gateway or one of its attached routes, and skips
// no-op status writes. Returns the set of target keys (namespace/kind/name)
// affected by an accepted policy.
func (r *GatewayReconciler) patchAccessPolicyStatuses(ctx context.Context, policies []cfv1alpha1.CloudflareAccessPolicy, gw *gwapiv1.Gateway, valid map[string]bool) (map[string]bool, error) {
	logger := log.FromContext(ctx)

	all := make([]policyTarget, len(policies))
	for i := range policies {
		all[i] = policyTarget{obj: &policies[i], refs: policies[i].Spec.TargetRefs}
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
					logger.Error(err, "Failed to prune stale CloudflareAccessPolicy ancestor status", "policy", policies[i].Name)
					if firstErr == nil {
						firstErr = err
					}
				}
			}
			continue
		}
		upsertAncestorCondition(&policies[i].Status, ancestor, r.ControllerName,
			acceptedCondition(policies[i].Generation, accepted, reason, msg))
		if !apiequality.Semantic.DeepEqual(prev, &policies[i].Status) {
			if err := r.Client.Status().Update(ctx, &policies[i]); err != nil {
				logger.Error(err, "Failed to update CloudflareAccessPolicy status", "policy", policies[i].Name)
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

// prunePolicyAncestorStatus removes this Gateway's ancestor entry from every
// CloudflareAccessPolicy and CloudflareOriginPolicy across all namespaces.
func (r *GatewayReconciler) prunePolicyAncestorStatus(ctx context.Context, gw *gwapiv1.Gateway) {
	logger := log.FromContext(ctx)
	ancestor := gatewayAncestorRef(gw)

	var accessList cfv1alpha1.CloudflareAccessPolicyList
	if err := r.Client.List(ctx, &accessList); err != nil {
		logger.Error(err, "Cleanup: failed to list CloudflareAccessPolicy for status pruning")
	} else {
		for i := range accessList.Items {
			if removeAncestor(&accessList.Items[i].Status, ancestor, r.ControllerName) {
				if err := r.Client.Status().Update(ctx, &accessList.Items[i]); err != nil {
					logger.Error(err, "Cleanup: failed to prune CloudflareAccessPolicy ancestor status", "policy", accessList.Items[i].Name)
				}
			}
		}
	}

	var originList cfv1alpha1.CloudflareOriginPolicyList
	if err := r.Client.List(ctx, &originList); err != nil {
		logger.Error(err, "Cleanup: failed to list CloudflareOriginPolicy for status pruning")
		return
	}
	for i := range originList.Items {
		if removeAncestor(&originList.Items[i].Status, ancestor, r.ControllerName) {
			if err := r.Client.Status().Update(ctx, &originList.Items[i]); err != nil {
				logger.Error(err, "Cleanup: failed to prune CloudflareOriginPolicy ancestor status", "policy", originList.Items[i].Name)
			}
		}
	}
}

// targetsResource checks if any targetRef matches the given group/kind/name.
func targetsResource(refs []gwapiv1.LocalPolicyTargetReference, group, kind, name string) bool {
	for _, ref := range refs {
		if string(ref.Group) == group && string(ref.Kind) == kind && string(ref.Name) == name {
			return true
		}
	}
	return false
}

// findAccessConfigForTarget returns the winning CloudflareAccessPolicy config
// in targetNS targeting the given group/kind/name (oldest wins per GEP-713).
func findAccessConfigForTarget(policies []cfv1alpha1.CloudflareAccessPolicy, targetNS, group, kind, name string) *cfclient.AccessConfig {
	if targetNS == "" {
		targetNS = "default"
	}
	var winner *cfv1alpha1.CloudflareAccessPolicy
	for i := range policies {
		pNS := policies[i].Namespace
		if pNS == "" {
			pNS = "default"
		}
		if pNS != targetNS || !targetsResource(policies[i].Spec.TargetRefs, group, kind, name) {
			continue
		}
		if winner == nil || policyOlderThan(&policies[i], winner) {
			winner = &policies[i]
		}
	}
	if winner == nil {
		return nil
	}
	return &cfclient.AccessConfig{
		Required: winner.Spec.Required,
		TeamName: winner.Spec.TeamName,
		AudTag:   winner.Spec.AudTag,
	}
}
