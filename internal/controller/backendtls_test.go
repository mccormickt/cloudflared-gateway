package controller

import (
	"context"
	"testing"
	"time"

	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func makeBackendTLSPolicy(name, namespace, serviceName string, hostname string, wellKnownCA *gwapiv1.WellKnownCACertificatesType) *gwapiv1.BackendTLSPolicy {
	policy := &gwapiv1.BackendTLSPolicy{
		Name:      name,
		Namespace: namespace,
		Spec: gwapiv1.BackendTLSPolicySpec{
			TargetRefs: []gwapiv1.LocalPolicyTargetReferenceWithSectionName{{
				Group: "",
				Kind:  "Service",
				Name:  gwapiv1.ObjectName(serviceName),
			}},
			Validation: gwapiv1.BackendTLSPolicyValidation{
				Hostname: gwapiv1.PreciseHostname(hostname),
			},
		},
	}
	if wellKnownCA != nil {
		policy.Spec.Validation.WellKnownCACertificates = wellKnownCA
	}
	return policy
}

func TestGetBackendTLSConfig_WithHostname(t *testing.T) {
	scheme := testScheme()
	policy := makeBackendTLSPolicy("tls-policy", "default", "my-svc", "backend.internal", nil)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.OriginServerName == nil {
		t.Fatal("expected originServerName to be set")
	}
	if *cfg.OriginServerName != "backend.internal" {
		t.Errorf("expected originServerName 'backend.internal', got %q", *cfg.OriginServerName)
	}
	if cfg.NoTLSVerify != nil {
		t.Errorf("noTLSVerify should not be set when a policy exists, got %v", *cfg.NoTLSVerify)
	}
}

func TestGetBackendTLSConfig_SystemCAs(t *testing.T) {
	scheme := testScheme()
	system := gwapiv1.WellKnownCACertificatesSystem
	policy := makeBackendTLSPolicy("tls-policy", "default", "my-svc", "backend.internal", &system)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.OriginServerName == nil {
		t.Fatal("expected originServerName to be set")
	}
	if *cfg.OriginServerName != "backend.internal" {
		t.Errorf("expected originServerName 'backend.internal', got %q", *cfg.OriginServerName)
	}
	if cfg.NoTLSVerify != nil {
		t.Errorf("noTLSVerify should not be set when using system CAs, got %v", *cfg.NoTLSVerify)
	}
	// caPool is structurally unrepresentable for remotely-managed tunnels — the
	// domain OriginRequest type has no such field.
}

func TestGetBackendTLSConfig_NoPolicyFallback(t *testing.T) {
	scheme := testScheme()

	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.NoTLSVerify == nil || !*cfg.NoTLSVerify {
		t.Error("expected noTLSVerify=true when no BackendTLSPolicy exists")
	}
	if cfg.OriginServerName != nil {
		t.Errorf("originServerName should not be set without a policy, got %q", *cfg.OriginServerName)
	}
}

func TestGetBackendTLSConfig_PolicyDifferentService(t *testing.T) {
	scheme := testScheme()
	// Policy targets "other-svc", not "my-svc"
	policy := makeBackendTLSPolicy("tls-policy", "default", "other-svc", "other.internal", nil)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.NoTLSVerify == nil || !*cfg.NoTLSVerify {
		t.Error("expected noTLSVerify=true when no matching policy exists")
	}
}

func TestGetBackendTLSConfig_PolicyDifferentNamespace(t *testing.T) {
	scheme := testScheme()
	// Policy is in "other-ns", looking up in "default"
	policy := makeBackendTLSPolicy("tls-policy", "other-ns", "my-svc", "backend.internal", nil)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.NoTLSVerify == nil || !*cfg.NoTLSVerify {
		t.Error("expected noTLSVerify=true when policy is in different namespace")
	}
}

func TestGetBackendTLSConfig_WithCACertRefs(t *testing.T) {
	scheme := testScheme()
	policy := makeBackendTLSPolicy("tls-policy", "default", "my-svc", "backend.internal", nil)
	policy.Spec.Validation.CACertificateRefs = []gwapiv1.LocalObjectReference{{
		Group: "",
		Kind:  "ConfigMap",
		Name:  "ca-bundle",
	}}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.OriginServerName == nil || *cfg.OriginServerName != "backend.internal" {
		t.Error("expected originServerName to be set from hostname")
	}
	// caPool is not supported for remotely-managed tunnels — the domain
	// OriginRequest type has no such field, so it cannot be set.
	if cfg.NoTLSVerify != nil {
		t.Errorf("noTLSVerify should not be set when a policy exists, got %v", *cfg.NoTLSVerify)
	}
}

// T17: Test applyBackendTLSPolicies integration
func TestApplyBackendTLSPolicies(t *testing.T) {
	scheme := testScheme()
	policy := makeBackendTLSPolicy("tls-policy", "default", "tls-svc", "backend.internal", nil)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	p := gwapiv1.PortNumber(8443)
	tlsRoutes := []gwapiv1.TLSRoute{{
		Name: "tls-route", Namespace: "default",
		Spec: gwapiv1.TLSRouteSpec{
			Hostnames: []gwapiv1.Hostname{"secure.example.com"},
			Rules: []gwapiv1.TLSRouteRule{{
				BackendRefs: []gwapiv1.BackendRef{{
					Name: "tls-svc",
					Port: &p,
				}},
			}},
		},
	}}

	rules := []cfclient.BuiltRule{{
		Hostname:       "secure.example.com",
		Service:        "https://tls-svc.default:8443",
		OriginRequest:  &cfclient.OriginRequest{NoTLSVerify: new(true)},
		RouteKind:      "TLSRoute",
		RouteNamespace: "default",
		RouteName:      "tls-route",
	}}

	result, err := r.applyBackendTLSPolicies(context.Background(), rules, tlsRoutes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(result))
	}
	if result[0].OriginRequest == nil {
		t.Fatal("expected originRequest to be set")
	}
	if result[0].OriginRequest.OriginServerName == nil || *result[0].OriginRequest.OriginServerName != "backend.internal" {
		t.Errorf("expected originServerName 'backend.internal', got %v", result[0].OriginRequest.OriginServerName)
	}
	// Policy exists, so noTLSVerify should NOT be set
	if result[0].OriginRequest.NoTLSVerify != nil {
		t.Errorf("noTLSVerify should not be set when a BackendTLSPolicy exists, got %v", *result[0].OriginRequest.NoTLSVerify)
	}
}

func TestGetBackendTLSConfig_OldestWins(t *testing.T) {
	scheme := testScheme()
	t0 := time.Unix(1000, 0)
	older := makeBackendTLSPolicy("zzz-older", "default", "my-svc", "older.internal", nil)
	older.CreationTimestamp = metav1.NewTime(t0)
	newer := makeBackendTLSPolicy("aaa-newer", "default", "my-svc", "newer.internal", nil)
	newer.CreationTimestamp = metav1.NewTime(t0.Add(time.Hour))

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newer, older).Build()
	cfg, err := GetBackendTLSConfig(context.Background(), c, "default", "my-svc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.OriginServerName == nil || *cfg.OriginServerName != "older.internal" {
		t.Fatalf("expected oldest policy hostname older.internal, got %v", cfg.OriginServerName)
	}
}

func TestApplyBackendTLSPolicies_SameHostnameDifferentRoutes(t *testing.T) {
	scheme := testScheme()
	p1 := makeBackendTLSPolicy("p1", "default", "svc-a", "a.internal", nil)
	p2 := makeBackendTLSPolicy("p2", "default", "svc-b", "b.internal", nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(p1, p2).Build()
	r := &GatewayReconciler{Client: c, CloudflareClient: newMockClient(), ControllerName: gwapiv1.GatewayController(ControllerName)}

	p := gwapiv1.PortNumber(443)
	tlsRoutes := []gwapiv1.TLSRoute{
		{
			Name: "r1", Namespace: "default",
			Spec: gwapiv1.TLSRouteSpec{
				Hostnames: []gwapiv1.Hostname{"shared.example.com"},
				Rules:     []gwapiv1.TLSRouteRule{{BackendRefs: []gwapiv1.BackendRef{{Name: "svc-a", Port: &p}}}},
			},
		},
		{
			Name: "r2", Namespace: "default",
			Spec: gwapiv1.TLSRouteSpec{
				Hostnames: []gwapiv1.Hostname{"shared.example.com"},
				Rules:     []gwapiv1.TLSRouteRule{{BackendRefs: []gwapiv1.BackendRef{{Name: "svc-b", Port: &p}}}},
			},
		},
	}

	rules := cfclient.BuildTLSIngressRules(tlsRoutes, cfclient.NilResolver)
	result, err := r.applyBackendTLSPolicies(context.Background(), rules, tlsRoutes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(result))
	}
	if result[0].OriginRequest == nil || result[0].OriginRequest.OriginServerName == nil || *result[0].OriginRequest.OriginServerName != "a.internal" {
		t.Errorf("route r1: expected a.internal, got %+v", result[0].OriginRequest)
	}
	if result[1].OriginRequest == nil || result[1].OriginRequest.OriginServerName == nil || *result[1].OriginRequest.OriginServerName != "b.internal" {
		t.Errorf("route r2: expected b.internal, got %+v", result[1].OriginRequest)
	}
}
