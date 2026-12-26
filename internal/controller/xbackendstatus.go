package controller

import (
	"context"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	apisxv1alpha1 "sigs.k8s.io/gateway-api/apisx/v1alpha1"
)

// maxXBackendAncestors caps the ancestors list reported on an XBackend.
const maxXBackendAncestors = 16

// patchXBackendStatuses reconciles the GEP-713 ancestor status on XBackends for
// this Gateway. XBackends this Gateway serves get an Accepted ancestor condition;
// previously served XBackends have this Gateway's ancestor entry pruned.
func (r *GatewayReconciler) patchXBackendStatuses(ctx context.Context, gw *gwapiv1.Gateway, col *xbBackends) error {
	if col == nil {
		return nil
	}
	ancestor := gatewayAncestorRef(gw)
	cn := r.ControllerName

	candidates, err := r.candidateXBackends(ctx, gw, col)
	if err != nil {
		return err
	}

	var firstErr error
	for i := range candidates {
		xb := candidates[i]
		orig := xb.DeepCopy()
		managed := col.fetched[xbKey{xb.Namespace, xb.Name}] != nil

		var changed bool
		if managed {
			_, reason := translateXBackend(xb, "")
			changed = upsertXBackendAncestor(&xb.Status, ancestor, cn, xbAcceptedCondition(xb.Generation, reason))
		} else {
			changed = removeXBackendAncestor(&xb.Status, ancestor, cn)
		}

		if changed {
			if err := r.Client.Status().Patch(ctx, xb, client.MergeFrom(orig)); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (r *GatewayReconciler) candidateXBackends(ctx context.Context, gw *gwapiv1.Gateway, col *xbBackends) ([]*apisxv1alpha1.XBackend, error) {
	if !r.indexed {
		var list apisxv1alpha1.XBackendList
		if err := r.Client.List(ctx, &list); err != nil {
			return nil, err
		}
		out := make([]*apisxv1alpha1.XBackend, len(list.Items))
		for i := range list.Items {
			out[i] = &list.Items[i]
		}
		return out, nil
	}

	seen := map[xbKey]bool{}
	var out []*apisxv1alpha1.XBackend
	for k, xb := range col.fetched {
		seen[k] = true
		out = append(out, xb.DeepCopy())
	}

	var staleList apisxv1alpha1.XBackendList
	if err := r.Client.List(ctx, &staleList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(xBackendAncestorGatewayIndex, gw.Namespace+"/"+gw.Name),
	}); err != nil {
		return nil, err
	}
	for i := range staleList.Items {
		k := xbKey{staleList.Items[i].Namespace, staleList.Items[i].Name}
		if !seen[k] {
			seen[k] = true
			out = append(out, &staleList.Items[i])
		}
	}
	return out, nil
}

// pruneXBackendAncestorStatus removes this Gateway's ancestor entry from every
// XBackend carrying it on Gateway deletion.
func (r *GatewayReconciler) pruneXBackendAncestorStatus(ctx context.Context, gw *gwapiv1.Gateway) error {
	if !r.ExperimentalBackends {
		return nil
	}
	ancestor := gatewayAncestorRef(gw)
	cn := r.ControllerName

	var list apisxv1alpha1.XBackendList
	var listOpts []client.ListOption
	if r.indexed {
		listOpts = append(listOpts, &client.ListOptions{
			FieldSelector: fields.OneTermEqualSelector(xBackendAncestorGatewayIndex, gw.Namespace+"/"+gw.Name),
		})
	}
	if err := r.Client.List(ctx, &list, listOpts...); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return err
	}

	var firstErr error
	for i := range list.Items {
		xb := &list.Items[i]
		orig := xb.DeepCopy()
		if !removeXBackendAncestor(&xb.Status, ancestor, cn) {
			continue
		}
		if err := r.Client.Status().Patch(ctx, xb, client.MergeFrom(orig)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// xbAcceptedCondition builds the XBackend Accepted condition from a resolution
// reason ("" means accepted).
func xbAcceptedCondition(generation int64, reason string) metav1.Condition {
	if reason == reasonResolvedOK {
		return metav1.Condition{
			Type:               "Accepted",
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             "Accepted",
			Message:            "Backend is accepted",
		}
	}
	condReason, message := "UnsupportedProtocol", "Backend uses a protocol or TLS mode Cloudflare tunnels cannot serve"
	switch reason {
	case reasonUnsupportedCACerts:
		condReason = "UnsupportedCACerts"
		message = "Backend pins custom caCertificateRefs, which are not supported; use wellKnownCACertificates: System"
	case reasonUnsupportedTLSValidation:
		condReason = "UnsupportedTLSValidation"
		message = "Backend requires unsupported subjectAltNames or CA trust; use hostname validation with system CAs"
	case reasonInvalidBackendPort:
		condReason = reasonInvalidBackendPort
		message = "Set spec.port.number to a value from 1 through 65535; migrate spec.port.port to spec.port.number when upgrading from v1.6"
	}
	return metav1.Condition{
		Type:               "Accepted",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             condReason,
		Message:            message,
	}
}

// upsertXBackendAncestor sets a condition on the BackendAncestorStatus entry for
// the given ancestor/controller, returning true when status changed.
func upsertXBackendAncestor(status *apisxv1alpha1.BackendStatus, ancestor gwapiv1.ParentReference, cn gwapiv1.GatewayController, cond metav1.Condition) bool {
	for i := range status.Ancestors {
		a := &status.Ancestors[i]
		if ancestorRefEqual(a.AncestorRef, ancestor) && a.ControllerName == cn {
			prev := append([]metav1.Condition(nil), a.Conditions...)
			apimeta.SetStatusCondition(&a.Conditions, cond)
			return !apiequality.Semantic.DeepEqual(prev, a.Conditions)
		}
	}
	if len(status.Ancestors) >= maxXBackendAncestors {
		return false
	}
	var conds []metav1.Condition
	apimeta.SetStatusCondition(&conds, cond)
	status.Ancestors = append(status.Ancestors, apisxv1alpha1.BackendAncestorStatus{
		AncestorRef:    ancestor,
		ControllerName: cn,
		Conditions:     conds,
	})
	return true
}

// removeXBackendAncestor deletes this controller's ancestor entry for the given
// Gateway, returning true if an entry was removed.
func removeXBackendAncestor(status *apisxv1alpha1.BackendStatus, ancestor gwapiv1.ParentReference, cn gwapiv1.GatewayController) bool {
	for i := range status.Ancestors {
		a := &status.Ancestors[i]
		if ancestorRefEqual(a.AncestorRef, ancestor) && a.ControllerName == cn {
			status.Ancestors = append(status.Ancestors[:i], status.Ancestors[i+1:]...)
			return true
		}
	}
	return false
}
