package controller

import (
	"context"
	"crypto/rand"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	tunnelSecretKey = "tunnel-secret"
	tunnelTokenKey  = "tunnel-token"
	secretSize      = 32
)

// TunnelSecretName returns the K8s Secret name for a Gateway's tunnel secret.
func TunnelSecretName(gwName string) string {
	return fmt.Sprintf("cloudflared-%s-tunnel-secret", gwName)
}

// EnsureTunnelSecret ensures a K8s Secret exists with a valid 32-byte tunnel secret.
// Returns the up-to-date Secret object, the secret bytes, whether the secret was
// regenerated, and any error. When the Secret already exists without the
// controller's cache-scoping label, apiReader is used to adopt, label, and set
// its controller OwnerReference.
func EnsureTunnelSecret(ctx context.Context, c client.Client, apiReader client.Reader, gw *gwapiv1.Gateway) (*v1.Secret, []byte, bool, error) {
	if apiReader == nil {
		apiReader = c
	}
	secretName := TunnelSecretName(gw.Name)
	nn := types.NamespacedName{Name: secretName, Namespace: gw.Namespace}

	var existing v1.Secret
	err := c.Get(ctx, nn, &existing)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, nil, false, fmt.Errorf("getting tunnel secret: %w", err)
		}

		secret, err := generateTunnelSecret()
		if err != nil {
			return nil, nil, false, err
		}

		newSecret := &v1.Secret{
			Name:      secretName,
			Namespace: gw.Namespace,
			Labels: map[string]string{
				ManagedByLabelKey: ManagedByLabelValue,
			},
			Data: map[string][]byte{
				tunnelSecretKey: secret,
			},
		}
		if err := controllerutil.SetControllerReference(gw, newSecret, c.Scheme()); err != nil {
			return nil, nil, false, fmt.Errorf("setting controller reference on tunnel secret: %w", err)
		}
		if err := c.Create(ctx, newSecret); err != nil {
			if !errors.IsAlreadyExists(err) {
				return nil, nil, false, fmt.Errorf("creating tunnel secret: %w", err)
			}
			if err := apiReader.Get(ctx, nn, &existing); err != nil {
				return nil, nil, false, fmt.Errorf("getting existing tunnel secret: %w", err)
			}
		} else {
			return newSecret, secret, false, nil
		}
	}

	needsUpdate := false
	if existing.Labels[ManagedByLabelKey] != ManagedByLabelValue {
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[ManagedByLabelKey] = ManagedByLabelValue
		needsUpdate = true
	}
	if !metav1.IsControlledBy(&existing, gw) {
		if err := controllerutil.SetControllerReference(gw, &existing, c.Scheme()); err != nil {
			return nil, nil, false, fmt.Errorf("setting controller reference on adopted tunnel secret: %w", err)
		}
		needsUpdate = true
	}

	data, ok := existing.Data[tunnelSecretKey]
	if ok && len(data) == secretSize {
		if needsUpdate {
			if err := c.Update(ctx, &existing); err != nil {
				return nil, nil, false, fmt.Errorf("updating adopted tunnel secret: %w", err)
			}
		}
		return &existing, data, false, nil
	}

	secret, err := generateTunnelSecret()
	if err != nil {
		return nil, nil, false, err
	}

	if existing.Data == nil {
		existing.Data = make(map[string][]byte)
	}
	existing.Data[tunnelSecretKey] = secret
	if err := c.Update(ctx, &existing); err != nil {
		return nil, nil, false, fmt.Errorf("updating tunnel secret: %w", err)
	}
	return &existing, secret, true, nil
}

// StoreTunnelToken patches the assembled tunnel token onto secret when it differs
// from the currently stored value, operating on the up-to-date Secret returned by
// EnsureTunnelSecret to avoid informer cache lag.
func StoreTunnelToken(ctx context.Context, c client.Client, secret *v1.Secret, token string) error {
	if string(secret.Data[tunnelTokenKey]) == token {
		return nil
	}

	orig := secret.DeepCopy()
	if secret.StringData == nil {
		secret.StringData = make(map[string]string)
	}
	secret.StringData[tunnelTokenKey] = token

	if err := c.Patch(ctx, secret, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("storing tunnel token: %w", err)
	}
	return nil
}

func generateTunnelSecret() ([]byte, error) {
	secret := make([]byte, secretSize)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("generating tunnel secret: %w", err)
	}
	return secret, nil
}
