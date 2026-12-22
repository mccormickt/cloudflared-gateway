package controller

import (
	"context"
	"fmt"
	"strings"

	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// GetBackendTLSConfig looks up the winning BackendTLSPolicy targeting the given
// service (oldest wins per GEP-713) and returns the corresponding Cloudflare
// OriginRequest. When no matching policy exists, it returns noTLSVerify: true.
func GetBackendTLSConfig(ctx context.Context, c client.Client, serviceNS, serviceName string) (*cfclient.OriginRequest, error) {
	var policyList gwapiv1.BackendTLSPolicyList
	if err := c.List(ctx, &policyList, client.InNamespace(serviceNS)); err != nil {
		return nil, fmt.Errorf("listing BackendTLSPolicies in %s: %w", serviceNS, err)
	}

	var winner *gwapiv1.BackendTLSPolicy
	for i := range policyList.Items {
		if !policyTargetsService(policyList.Items[i].Spec.TargetRefs, serviceName) {
			continue
		}
		if winner == nil || policyOlderThan(&policyList.Items[i], winner) {
			winner = &policyList.Items[i]
		}
	}
	if winner != nil {
		return buildOriginRequestFromPolicy(winner), nil
	}

	return &cfclient.OriginRequest{NoTLSVerify: new(true)}, nil
}

// policyTargetsService checks whether any of the policy's targetRefs reference
// the named Service (group="" or "core", kind="Service").
func policyTargetsService(refs []gwapiv1.LocalPolicyTargetReferenceWithSectionName, serviceName string) bool {
	for _, ref := range refs {
		group := string(ref.Group)
		if group != "" && group != "core" {
			continue
		}
		if string(ref.Kind) != "Service" {
			continue
		}
		if string(ref.Name) == serviceName {
			return true
		}
	}
	return false
}

// buildOriginRequestFromPolicy maps BackendTLSPolicy validation fields to
// Cloudflare OriginRequest.
func buildOriginRequestFromPolicy(policy *gwapiv1.BackendTLSPolicy) *cfclient.OriginRequest {
	cfg := &cfclient.OriginRequest{}
	if hostname := string(policy.Spec.Validation.Hostname); hostname != "" {
		cfg.OriginServerName = &hostname
	}
	return cfg
}

// applyBackendTLSPolicies overrides the originRequest on TLS ingress rules
// based on BackendTLSPolicy resources targeting the backend services.
func (r *GatewayReconciler) applyBackendTLSPolicies(ctx context.Context, rules []cfclient.BuiltRule, tlsRoutes []gwapiv1.TLSRoute) ([]cfclient.BuiltRule, error) {
	if len(tlsRoutes) == 0 {
		return rules, nil
	}

	type backendKey struct {
		namespace string
		name      string
	}
	type ruleKey struct {
		namespace string
		name      string
		index     int
	}
	ruleToBackend := make(map[ruleKey]backendKey)

	for i := range tlsRoutes {
		route := &tlsRoutes[i]
		routeNS := route.Namespace
		if routeNS == "" {
			routeNS = "default"
		}
		for ri, rule := range route.Spec.Rules {
			if len(rule.BackendRefs) == 0 {
				continue
			}
			ref := rule.BackendRefs[0]
			group, kind := backendRefGroupKind(ref.BackendObjectReference)
			if (group != "" && group != "core") || kind != serviceKind {
				continue
			}
			ns := routeNS
			if ref.Namespace != nil {
				ns = string(*ref.Namespace)
			}
			ruleToBackend[ruleKey{routeNS, route.Name, ri}] = backendKey{namespace: ns, name: string(ref.Name)}
		}
	}

	tlsConfigCache := make(map[backendKey]*cfclient.OriginRequest)

	for i := range rules {
		if strings.HasPrefix(rules[i].Service, "http_status:") {
			continue
		}
		rNS := rules[i].RouteNamespace
		if rNS == "" {
			rNS = "default"
		}
		bk, ok := ruleToBackend[ruleKey{rNS, rules[i].RouteName, rules[i].RuleIndex}]
		if !ok {
			continue
		}
		cfg, cached := tlsConfigCache[bk]
		if !cached {
			var err error
			cfg, err = GetBackendTLSConfig(ctx, r.Client, bk.namespace, bk.name)
			if err != nil {
				return nil, err
			}
			tlsConfigCache[bk] = cfg
		}
		// Copy per rule so subsequent in-place origin merges do not mutate the cache entry.
		cfgCopy := *cfg
		rules[i].OriginRequest = &cfgCopy
	}

	return rules, nil
}
