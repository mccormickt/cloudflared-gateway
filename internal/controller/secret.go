package controller

import (
	"context"
	"crypto/rand"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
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
// Returns the secret bytes, whether the secret was regenerated, and any error.
// When the Secret already exists without the controller's cache-scoping label
// (e.g. after upgrading from an earlier release), apiReader is used to adopt and
// label it.
func EnsureTunnelSecret(ctx context.Context, c client.Client, apiReader client.Reader, gw *gwapiv1.Gateway) ([]byte, bool, error) {
	if apiReader == nil {
		apiReader = c
	}
	secretName := TunnelSecretName(gw.Name)
	nn := types.NamespacedName{Name: secretName, Namespace: gw.Namespace}

	var existing v1.Secret
	err := c.Get(ctx, nn, &existing)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, false, fmt.Errorf("getting tunnel secret: %w", err)
		}

		secret, err := generateTunnelSecret()
		if err != nil {
			return nil, false, err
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
			return nil, false, fmt.Errorf("setting controller reference on tunnel secret: %w", err)
		}
		if err := c.Create(ctx, newSecret); err != nil {
			if !errors.IsAlreadyExists(err) {
				return nil, false, fmt.Errorf("creating tunnel secret: %w", err)
			}
			// Secret exists in the cluster without the managed-by cache label; read
			// directly from the API server and adopt it into the scoped cache.
			if err := apiReader.Get(ctx, nn, &existing); err != nil {
				return nil, false, fmt.Errorf("getting existing tunnel secret: %w", err)
			}
		} else {
			return secret, false, nil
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

	data, ok := existing.Data[tunnelSecretKey]
	if ok && len(data) == secretSize {
		if needsUpdate {
			if err := c.Update(ctx, &existing); err != nil {
				return nil, false, fmt.Errorf("labeling tunnel secret: %w", err)
			}
		}
		return data, false, nil
	}

	secret, err := generateTunnelSecret()
	if err != nil {
		return nil, false, err
	}

	if existing.Data == nil {
		existing.Data = make(map[string][]byte)
	}
	existing.Data[tunnelSecretKey] = secret
	if err := c.Update(ctx, &existing); err != nil {
		return nil, false, fmt.Errorf("updating tunnel secret: %w", err)
	}
	return secret, true, nil
}

// StoreTunnelToken stores the assembled tunnel token in the Secret when it differs
// from the currently stored value.
func StoreTunnelToken(ctx context.Context, c client.Client, namespace, secretName, token string) error {
	nn := types.NamespacedName{Name: secretName, Namespace: namespace}

	var secret v1.Secret
	if err := c.Get(ctx, nn, &secret); err != nil {
		return fmt.Errorf("getting secret for token storage: %w", err)
	}

	if string(secret.Data[tunnelTokenKey]) == token {
		return nil
	}

	if secret.StringData == nil {
		secret.StringData = make(map[string]string)
	}
	secret.StringData[tunnelTokenKey] = token

	if err := c.Update(ctx, &secret); err != nil {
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
