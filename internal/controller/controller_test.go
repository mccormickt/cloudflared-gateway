package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	cfv1alpha1 "github.com/mccormickt/cloudflared-gateway/api/v1alpha1"
	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ---------------------------------------------------------------------------
// Mock Cloudflare client
// ---------------------------------------------------------------------------

type mockCall struct {
	method string
	args   []any
}

type mockCloudflareClient struct {
	mu             sync.Mutex
	calls          []mockCall
	existingTunnel *cfclient.Tunnel
	accountID      string
	createErr      error
	deleteErr      error
	configErr      error
	zones          []cfclient.Zone
	dnsRecords     map[string][]cfclient.DNSRecord
	zonesErr       error
	listRecordsErr error
	applyErr       error
	nextRecordID   int
}

func newMockClient() *mockCloudflareClient {
	return &mockCloudflareClient{accountID: "test-account"}
}

func (m *mockCloudflareClient) withZones(zones ...cfclient.Zone) *mockCloudflareClient {
	m.zones = zones
	return m
}

func (m *mockCloudflareClient) seedDNSRecord(zoneID string, rec cfclient.DNSRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dnsRecords == nil {
		m.dnsRecords = map[string][]cfclient.DNSRecord{}
	}
	if rec.ID == "" {
		m.nextRecordID++
		rec.ID = fmt.Sprintf("seed-%d", m.nextRecordID)
	}
	m.dnsRecords[zoneID] = append(m.dnsRecords[zoneID], rec)
}

func (m *mockCloudflareClient) dnsRecordsFor(zoneID string) []cfclient.DNSRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cfclient.DNSRecord(nil), m.dnsRecords[zoneID]...)
}

func (m *mockCloudflareClient) withExistingTunnel(id, name string) *mockCloudflareClient {
	m.existingTunnel = &cfclient.Tunnel{ID: id, Name: name}
	return m
}

func (m *mockCloudflareClient) record(method string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mockCall{method: method, args: args})
}

func (m *mockCloudflareClient) getCalls() []mockCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]mockCall, len(m.calls))
	copy(result, m.calls)
	return result
}

func (m *mockCloudflareClient) AccountID() string { return m.accountID }

func (m *mockCloudflareClient) CreateTunnel(ctx context.Context, name string, secret []byte) (cfclient.Tunnel, error) {
	m.record("CreateTunnel", name)
	if m.createErr != nil {
		return cfclient.Tunnel{}, m.createErr
	}
	return cfclient.Tunnel{ID: "mock-tunnel-id", Name: name}, nil
}

func (m *mockCloudflareClient) GetTunnelByName(ctx context.Context, name string) (cfclient.Tunnel, error) {
	m.record("GetTunnelByName", name)
	if m.existingTunnel != nil && m.existingTunnel.Name == name {
		return *m.existingTunnel, nil
	}
	return cfclient.Tunnel{}, cfclient.ErrTunnelNotFound
}

func (m *mockCloudflareClient) DeleteTunnel(ctx context.Context, id string) error {
	m.record("DeleteTunnel", id)
	return m.deleteErr
}

func (m *mockCloudflareClient) UpdateTunnelConfiguration(ctx context.Context, tunnelID string, ingress []cfclient.IngressRule) error {
	m.record("UpdateTunnelConfiguration", tunnelID, len(ingress))
	return m.configErr
}

func (m *mockCloudflareClient) ListZones(ctx context.Context) ([]cfclient.Zone, error) {
	m.record("ListZones")
	return append([]cfclient.Zone(nil), m.zones...), m.zonesErr
}

func (m *mockCloudflareClient) ListDNSRecords(ctx context.Context, zoneID string) ([]cfclient.DNSRecord, error) {
	m.record("ListDNSRecords", zoneID)
	return m.dnsRecordsFor(zoneID), m.listRecordsErr
}

func (m *mockCloudflareClient) ApplyDNSChanges(ctx context.Context, zoneID string, changes cfclient.DNSChanges) error {
	m.record("ApplyDNSChanges", zoneID, len(changes.Creates), len(changes.Updates), len(changes.Deletes))
	if m.applyErr != nil {
		return m.applyErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dnsRecords == nil {
		m.dnsRecords = map[string][]cfclient.DNSRecord{}
	}
	del := map[string]bool{}
	for _, d := range changes.Deletes {
		del[d.ID] = true
	}
	upd := map[string]cfclient.DNSRecord{}
	for _, u := range changes.Updates {
		upd[u.ID] = u
	}
	recs := m.dnsRecords[zoneID]
	kept := recs[:0:0]
	for _, r := range recs {
		if del[r.ID] {
			continue
		}
		if u, ok := upd[r.ID]; ok {
			kept = append(kept, u)
		} else {
			kept = append(kept, r)
		}
	}
	for _, c := range changes.Creates {
		m.nextRecordID++
		c.ID = fmt.Sprintf("rec-%d", m.nextRecordID)
		kept = append(kept, c)
	}
	m.dnsRecords[zoneID] = kept
	return nil
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func testScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(gwapiv1.Install(s))
	utilruntime.Must(cfv1alpha1.AddToScheme(s))
	return s
}

func makeGatewayClass() *gwapiv1.GatewayClass {
	return &gwapiv1.GatewayClass{
		Name: "cloudflare-tunnel",
		Spec: gwapiv1.GatewayClassSpec{
			ControllerName: gwapiv1.GatewayController(ControllerName),
		},
	}
}

func makeGateway(name, namespace string) *gwapiv1.Gateway {
	from := gwapiv1.NamespacesFromSame
	return &gwapiv1.Gateway{
		APIVersion: "gateway.networking.k8s.io/v1",
		Kind:       "Gateway",
		Name:       name,
		Namespace:  namespace,
		UID:        "test-uid",
		Generation: 1,
		Spec: gwapiv1.GatewaySpec{
			GatewayClassName: "cloudflare-tunnel",
			Listeners: []gwapiv1.Listener{{
				Name:     "http",
				Port:     80,
				Protocol: gwapiv1.HTTPProtocolType,
				AllowedRoutes: &gwapiv1.AllowedRoutes{
					Namespaces: &gwapiv1.RouteNamespaces{From: &from},
				},
			}},
		},
	}
}

func makeHTTPRoute(name, namespace, gwName string) *gwapiv1.HTTPRoute {
	gwGroup := gwapiv1.Group(gwapiv1.GroupName)
	gwKind := gwapiv1.Kind("Gateway")
	gwNS := gwapiv1.Namespace(namespace)
	port := gwapiv1.PortNumber(80)

	return &gwapiv1.HTTPRoute{
		Name:      name,
		Namespace: namespace,
		Spec: gwapiv1.HTTPRouteSpec{
			CommonRouteSpec: gwapiv1.CommonRouteSpec{
				ParentRefs: []gwapiv1.ParentReference{{
					Group:     &gwGroup,
					Kind:      &gwKind,
					Namespace: &gwNS,
					Name:      gwapiv1.ObjectName(gwName),
				}},
			},
			Hostnames: []gwapiv1.Hostname{"example.com"},
			Rules: []gwapiv1.HTTPRouteRule{{
				BackendRefs: []gwapiv1.HTTPBackendRef{{
					Name: "web-svc",
					Port: &port,
				}},
			}},
		},
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestReconcile_NoMatchingGatewayClass(t *testing.T) {
	scheme := testScheme()
	// Gateway exists but GatewayClass doesn't
	gw := makeGateway("test-gw", "default")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter > 0 {
		t.Error("should not requeue")
	}

	calls := mock.getCalls()
	if len(calls) != 0 {
		t.Errorf("expected no Cloudflare API calls, got %d", len(calls))
	}
}

func TestReconcile_WrongControllerName(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := &gwapiv1.GatewayClass{
		Name: "cloudflare-tunnel",
		Spec: gwapiv1.GatewayClassSpec{
			ControllerName: "other-controller",
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, gc).Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter > 0 {
		t.Error("should not requeue")
	}

	calls := mock.getCalls()
	if len(calls) != 0 {
		t.Errorf("expected no Cloudflare API calls, got %d", len(calls))
	}
}

func TestReconcile_CreatesNewTunnel(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	calls := mock.getCalls()

	// Should have: GetTunnelByName, CreateTunnel, UpdateTunnelConfiguration
	var hasGet, hasCreate, hasConfig bool
	for _, call := range calls {
		switch call.method {
		case "GetTunnelByName":
			hasGet = true
		case "CreateTunnel":
			hasCreate = true
		case "UpdateTunnelConfiguration":
			hasConfig = true
		}
	}

	if !hasGet {
		t.Error("expected GetTunnelByName call")
	}
	if !hasCreate {
		t.Error("expected CreateTunnel call")
	}
	if !hasConfig {
		t.Error("expected UpdateTunnelConfiguration call")
	}

	// Verify Secret was created
	var secret v1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{
		Name:      TunnelSecretName("test-gw"),
		Namespace: "default",
	}, &secret); err != nil {
		t.Fatalf("expected tunnel secret to exist: %v", err)
	}

	// Verify tunnel-secret key has 32 bytes
	if len(secret.Data[tunnelSecretKey]) != 32 {
		t.Errorf("tunnel secret should be 32 bytes, got %d", len(secret.Data[tunnelSecretKey]))
	}
}

func TestReconcile_ExistingTunnelUpdatesConfig(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	mock := newMockClient().withExistingTunnel("existing-id", TunnelName(gw))

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	calls := mock.getCalls()

	// Should NOT create a new tunnel
	for _, call := range calls {
		if call.method == "CreateTunnel" {
			t.Error("should not create tunnel when one exists")
		}
	}

	// Should still push config
	var hasConfig bool
	for _, call := range calls {
		if call.method == "UpdateTunnelConfiguration" {
			hasConfig = true
		}
	}
	if !hasConfig {
		t.Error("expected UpdateTunnelConfiguration call")
	}
}

func TestReconcile_HTTPRouteIngressRules(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()
	route := makeHTTPRoute("web-route", "default", "test-gw")

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc, route).
		WithStatusSubresource(gw, gc, route).
		Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check that UpdateTunnelConfiguration was called with 2 rules (1 route rule + 1 catch-all)
	calls := mock.getCalls()
	for _, call := range calls {
		if call.method == "UpdateTunnelConfiguration" {
			ingressLen := call.args[1].(int)
			if ingressLen != 2 {
				t.Errorf("expected 2 ingress rules (1 route + catch-all), got %d", ingressLen)
			}
		}
	}
}

func TestReconcile_GatewayNotFound(t *testing.T) {
	scheme := testScheme()

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "nonexistent", Namespace: "default",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter > 0 {
		t.Error("should not requeue for deleted gateway")
	}
}

func TestCleanup_BestEffort(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build()
	mock := newMockClient().withExistingTunnel("tunnel-id", TunnelName(gw))

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	err := r.cleanup(context.Background(), gw)

	// Should succeed (no resources to delete from K8s is OK)
	if err != nil {
		t.Fatalf("cleanup should succeed: %v", err)
	}

	// Verify tunnel deletion was attempted
	calls := mock.getCalls()
	var hasDelete bool
	for _, call := range calls {
		if call.method == "DeleteTunnel" {
			hasDelete = true
			if call.args[0] != "tunnel-id" {
				t.Errorf("expected tunnel-id, got %v", call.args[0])
			}
		}
	}
	if !hasDelete {
		t.Error("expected DeleteTunnel call")
	}
}

func TestRouteAttachment_SameNamespace(t *testing.T) {
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	from := gwapiv1.NamespacesFromSame
	gw := &gwapiv1.Gateway{
		Name:      "test-gw",
		Namespace: "default",
		Spec: gwapiv1.GatewaySpec{
			Listeners: []gwapiv1.Listener{{
				Name:     "http",
				Protocol: gwapiv1.HTTPProtocolType,
				AllowedRoutes: &gwapiv1.AllowedRoutes{
					Namespaces: &gwapiv1.RouteNamespaces{From: &from},
				},
			}},
		},
	}
	parentRefs := []gwapiv1.ParentReference{{Name: "test-gw", Namespace: new(gwapiv1.Namespace("default"))}}

	_, listeners, reason, err := routeAttachmentHostnames(ctx, c, gw, parentRefs, "default", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) == 0 || reason != "" {
		t.Errorf("same-namespace HTTPRoute should be allowed, got listeners=%v reason=%s", listeners, reason)
	}

	_, listeners, reason, err = routeAttachmentHostnames(ctx, c, gw, parentRefs, "other", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 0 || reason != gwapiv1.RouteReasonNotAllowedByListeners {
		t.Errorf("different-namespace HTTPRoute should be rejected with NotAllowedByListeners, got listeners=%v reason=%s", listeners, reason)
	}
}

func TestRouteAttachment_ProtocolMismatch(t *testing.T) {
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	from := gwapiv1.NamespacesFromAll
	gw := &gwapiv1.Gateway{
		Name:      "test-gw",
		Namespace: "default",
		Spec: gwapiv1.GatewaySpec{
			Listeners: []gwapiv1.Listener{{
				Name:     "tls",
				Protocol: gwapiv1.TLSProtocolType,
				AllowedRoutes: &gwapiv1.AllowedRoutes{
					Namespaces: &gwapiv1.RouteNamespaces{From: &from},
				},
			}},
		},
	}
	parentRefs := []gwapiv1.ParentReference{{Name: "test-gw", Namespace: new(gwapiv1.Namespace("default"))}}

	_, listeners, reason, _ := routeAttachmentHostnames(ctx, c, gw, parentRefs, "default", "HTTPRoute", nil)
	if len(listeners) != 0 || reason != gwapiv1.RouteReasonNotAllowedByListeners {
		t.Errorf("HTTPRoute should not attach to TLS listener, got listeners=%v reason=%s", listeners, reason)
	}
	_, listeners, reason, _ = routeAttachmentHostnames(ctx, c, gw, parentRefs, "default", "TLSRoute", nil)
	if len(listeners) == 0 || reason != "" {
		t.Errorf("TLSRoute should attach to TLS listener, got listeners=%v reason=%s", listeners, reason)
	}
}

// ---------------------------------------------------------------------------
// Tests: Error policy
// ---------------------------------------------------------------------------

func TestReconcile_PermanentErrorNoRequeue(t *testing.T) {
	scheme := testScheme()
	// Gateway with empty UID triggers a terminal error
	gw := makeGateway("test-gw", "default")
	gw.UID = "" // clear UID
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	mock := newMockClient()

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("expected TerminalError, got: %v", err)
	}
	if result.RequeueAfter > 0 {
		t.Error("should not requeue for permanent error")
	}
}

func TestReconcile_RetriableErrorRequeues(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	mock := newMockClient()
	mock.createErr = fmt.Errorf("API rate limit exceeded")

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{
		Name: "test-gw", Namespace: "default",
	})

	if err == nil {
		t.Error("retriable error should be returned for requeue")
	}
}

// ---------------------------------------------------------------------------
// Tests: Namespace selector
// ---------------------------------------------------------------------------

func TestNamespaceSelector_MatchLabels(t *testing.T) {
	scheme := testScheme()
	ns := &v1.Namespace{
		Name:   "team-a",
		Labels: map[string]string{"team": "alpha", "env": "prod"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	ctx := context.Background()

	from := gwapiv1.NamespacesFromSelector
	gw := &gwapiv1.Gateway{
		Name:      "test-gw",
		Namespace: "default",
		Spec: gwapiv1.GatewaySpec{
			Listeners: []gwapiv1.Listener{{
				Name:     "http",
				Protocol: gwapiv1.HTTPProtocolType,
				AllowedRoutes: &gwapiv1.AllowedRoutes{
					Namespaces: &gwapiv1.RouteNamespaces{
						From: &from,
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"team": "alpha"},
						},
					},
				},
			}},
		},
	}
	parentRefs := []gwapiv1.ParentReference{{Name: "test-gw", Namespace: new(gwapiv1.Namespace("default"))}}

	_, listeners, _, err := routeAttachmentHostnames(ctx, c, gw, parentRefs, "team-a", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) == 0 {
		t.Error("namespace with matching labels should be allowed")
	}

	// Non-matching namespace
	nsB := &v1.Namespace{
		Name:   "team-b",
		Labels: map[string]string{"team": "beta"},
	}
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, nsB).Build()

	_, listeners, _, err = routeAttachmentHostnames(ctx, c, gw, parentRefs, "team-b", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 0 {
		t.Error("namespace with non-matching labels should not be allowed")
	}
}

func TestNamespaceSelector_MatchExpressions(t *testing.T) {
	scheme := testScheme()
	ns := &v1.Namespace{
		Name:   "staging",
		Labels: map[string]string{"env": "staging"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	ctx := context.Background()

	from := gwapiv1.NamespacesFromSelector
	gw := &gwapiv1.Gateway{
		Name:      "test-gw",
		Namespace: "default",
		Spec: gwapiv1.GatewaySpec{
			Listeners: []gwapiv1.Listener{{
				Name:     "http",
				Protocol: gwapiv1.HTTPProtocolType,
				AllowedRoutes: &gwapiv1.AllowedRoutes{
					Namespaces: &gwapiv1.RouteNamespaces{
						From: &from,
						Selector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{{
								Key:      "env",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"staging", "prod"},
							}},
						},
					},
				},
			}},
		},
	}
	parentRefs := []gwapiv1.ParentReference{{Name: "test-gw", Namespace: new(gwapiv1.Namespace("default"))}}

	_, listeners, _, err := routeAttachmentHostnames(ctx, c, gw, parentRefs, "staging", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) == 0 {
		t.Error("namespace matching In expression should be allowed")
	}

	// DoesNotExist test
	gw.Spec.Listeners[0].AllowedRoutes.Namespaces.Selector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      "restricted",
			Operator: metav1.LabelSelectorOpDoesNotExist,
		}},
	}

	_, listeners, _, err = routeAttachmentHostnames(ctx, c, gw, parentRefs, "staging", "HTTPRoute", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) == 0 {
		t.Error("namespace without 'restricted' label should match DoesNotExist")
	}
}

// ---------------------------------------------------------------------------
// Tests: ReferenceGrant
// ---------------------------------------------------------------------------

func TestReferenceGrant_Allowed(t *testing.T) {
	scheme := testScheme()
	grant := &gwapiv1.ReferenceGrant{
		Name:      "allow-routes",
		Namespace: "backend",
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{
				Group:     "gateway.networking.k8s.io",
				Kind:      "HTTPRoute",
				Namespace: "frontend",
			}},
			To: []gwapiv1.ReferenceGrantTo{{
				Group: "",
				Kind:  "Service",
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(grant).Build()

	allowed, err := CheckReferenceGrant(context.Background(), c, "frontend", "HTTPRoute", "backend", "Service", "api-svc")
	if err != nil {
		t.Fatal(err)
	}
	if !allowed {
		t.Error("ReferenceGrant should allow cross-namespace reference")
	}
}

func TestReferenceGrant_Denied(t *testing.T) {
	scheme := testScheme()
	// Grant exists but for different source namespace
	grant := &gwapiv1.ReferenceGrant{
		Name:      "allow-routes",
		Namespace: "backend",
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{
				Group:     "gateway.networking.k8s.io",
				Kind:      "HTTPRoute",
				Namespace: "other-ns",
			}},
			To: []gwapiv1.ReferenceGrantTo{{
				Group: "",
				Kind:  "Service",
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(grant).Build()

	allowed, err := CheckReferenceGrant(context.Background(), c, "frontend", "HTTPRoute", "backend", "Service", "api-svc")
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Error("ReferenceGrant should deny when source namespace doesn't match")
	}
}

func TestReferenceGrantTo_XBackendGroupAllowed(t *testing.T) {
	scheme := testScheme()
	grant := &gwapiv1.ReferenceGrant{
		Name: "allow-xbackend", Namespace: "backend",
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{
				Group:     "gateway.networking.k8s.io",
				Kind:      "HTTPRoute",
				Namespace: "frontend",
			}},
			To: []gwapiv1.ReferenceGrantTo{{
				Group: "gateway.networking.x-k8s.io",
				Kind:  "XBackend",
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(grant).Build()

	allowed, err := CheckReferenceGrantTo(context.Background(), c, "frontend", "HTTPRoute", "backend", "gateway.networking.x-k8s.io", "XBackend", "ext")
	if err != nil {
		t.Fatal(err)
	}
	if !allowed {
		t.Error("ReferenceGrant should allow cross-namespace XBackend reference")
	}
}

func TestReferenceGrantTo_CoreGrantDoesNotAuthorizeXBackend(t *testing.T) {
	scheme := testScheme()
	// A core-group grant must not authorize an extension-group (XBackend) ref.
	grant := &gwapiv1.ReferenceGrant{
		Name: "allow-core", Namespace: "backend",
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{
				Group:     "gateway.networking.k8s.io",
				Kind:      "HTTPRoute",
				Namespace: "frontend",
			}},
			To: []gwapiv1.ReferenceGrantTo{{Group: "", Kind: "XBackend"}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(grant).Build()

	allowed, err := CheckReferenceGrantTo(context.Background(), c, "frontend", "HTTPRoute", "backend", "gateway.networking.x-k8s.io", "XBackend", "ext")
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Error("a core-group grant must not authorize an XBackend reference")
	}
}

// ---------------------------------------------------------------------------
// Tests: BuildCloudflaredDeployment — Infrastructure propagation
// ---------------------------------------------------------------------------

func TestBuildDeployment_InfrastructureLabels(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	gw.Spec.Infrastructure = &gwapiv1.GatewayInfrastructure{
		Labels: map[gwapiv1.LabelKey]gwapiv1.LabelValue{
			"team":        "platform",
			"environment": "prod",
		},
		Annotations: map[gwapiv1.AnnotationKey]gwapiv1.AnnotationValue{
			"prometheus.io/scrape": "true",
			"custom.io/owner":      "team-a",
		},
	}

	deploy := BuildCloudflaredDeployment(gw, "test-secret", nil)

	// Check deployment-level labels
	if deploy.Labels["team"] != "platform" {
		t.Errorf("deployment label 'team': got %q, want %q", deploy.Labels["team"], "platform")
	}
	if deploy.Labels["environment"] != "prod" {
		t.Errorf("deployment label 'environment': got %q, want %q", deploy.Labels["environment"], "prod")
	}
	// Original label should still be present
	if deploy.Labels["app"] != "cloudflared-test-gw" {
		t.Errorf("deployment label 'app': got %q, want %q", deploy.Labels["app"], "cloudflared-test-gw")
	}

	// Check pod template labels
	if deploy.Spec.Template.Labels["team"] != "platform" {
		t.Errorf("pod template label 'team': got %q, want %q", deploy.Spec.Template.Labels["team"], "platform")
	}
	if deploy.Spec.Template.Labels["environment"] != "prod" {
		t.Errorf("pod template label 'environment': got %q, want %q", deploy.Spec.Template.Labels["environment"], "prod")
	}

	// Check deployment-level annotations
	if deploy.Annotations["prometheus.io/scrape"] != "true" {
		t.Errorf("deployment annotation 'prometheus.io/scrape': got %q, want %q", deploy.Annotations["prometheus.io/scrape"], "true")
	}
	if deploy.Annotations["custom.io/owner"] != "team-a" {
		t.Errorf("deployment annotation 'custom.io/owner': got %q, want %q", deploy.Annotations["custom.io/owner"], "team-a")
	}

	// Check pod template annotations
	if deploy.Spec.Template.Annotations["prometheus.io/scrape"] != "true" {
		t.Errorf("pod template annotation 'prometheus.io/scrape': got %q, want %q", deploy.Spec.Template.Annotations["prometheus.io/scrape"], "true")
	}
	if deploy.Spec.Template.Annotations["custom.io/owner"] != "team-a" {
		t.Errorf("pod template annotation 'custom.io/owner': got %q, want %q", deploy.Spec.Template.Annotations["custom.io/owner"], "team-a")
	}
}

func TestBuildDeployment_NoInfrastructure(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	// No Infrastructure set (nil)

	deploy := BuildCloudflaredDeployment(gw, "test-secret", nil)

	// Original labels should be present and unchanged
	if deploy.Labels["app"] != "cloudflared-test-gw" {
		t.Errorf("deployment label 'app': got %q, want %q", deploy.Labels["app"], "cloudflared-test-gw")
	}
	if deploy.Labels[ManagedByLabelKey] != ManagedByLabelValue {
		t.Errorf("deployment label %q: got %q, want %q", ManagedByLabelKey, deploy.Labels[ManagedByLabelKey], ManagedByLabelValue)
	}
	if len(deploy.Labels) != 2 {
		t.Errorf("expected 2 deployment labels, got %d", len(deploy.Labels))
	}
	if deploy.Spec.Template.Labels["app"] != "cloudflared-test-gw" {
		t.Errorf("pod template label 'app': got %q, want %q", deploy.Spec.Template.Labels["app"], "cloudflared-test-gw")
	}
	if len(deploy.Spec.Template.Labels) != 1 {
		t.Errorf("expected 1 pod template label, got %d", len(deploy.Spec.Template.Labels))
	}

	// Annotations should be nil
	if deploy.Annotations != nil {
		t.Errorf("expected nil deployment annotations, got %v", deploy.Annotations)
	}
	if deploy.Spec.Template.Annotations != nil {
		t.Errorf("expected nil pod template annotations, got %v", deploy.Spec.Template.Annotations)
	}
}

func TestBuildDeployment_InfrastructureLabelsOnly(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	gw.Spec.Infrastructure = &gwapiv1.GatewayInfrastructure{
		Labels: map[gwapiv1.LabelKey]gwapiv1.LabelValue{
			"team": "platform",
		},
		// No annotations
	}

	deploy := BuildCloudflaredDeployment(gw, "test-secret", nil)

	if deploy.Labels["team"] != "platform" {
		t.Errorf("deployment label 'team': got %q, want %q", deploy.Labels["team"], "platform")
	}
	// Annotations should remain nil since none were specified
	if deploy.Annotations != nil {
		t.Errorf("expected nil deployment annotations, got %v", deploy.Annotations)
	}
	if deploy.Spec.Template.Annotations != nil {
		t.Errorf("expected nil pod template annotations, got %v", deploy.Spec.Template.Annotations)
	}
}

func TestReferenceGrant_NamedTarget(t *testing.T) {
	scheme := testScheme()
	targetName := gwapiv1.ObjectName("specific-svc")
	grant := &gwapiv1.ReferenceGrant{
		Name:      "allow-specific",
		Namespace: "backend",
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{
				Group:     "gateway.networking.k8s.io",
				Kind:      "HTTPRoute",
				Namespace: "frontend",
			}},
			To: []gwapiv1.ReferenceGrantTo{{
				Group: "",
				Kind:  "Service",
				Name:  &targetName,
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(grant).Build()

	// Matching name
	allowed, _ := CheckReferenceGrant(context.Background(), c, "frontend", "HTTPRoute", "backend", "Service", "specific-svc")
	if !allowed {
		t.Error("should allow when target name matches")
	}

	// Non-matching name
	allowed, _ = CheckReferenceGrant(context.Background(), c, "frontend", "HTTPRoute", "backend", "Service", "other-svc")
	if allowed {
		t.Error("should deny when target name doesn't match")
	}
}

// ---------------------------------------------------------------------------
// T19: Cleanup failure continuation
// ---------------------------------------------------------------------------

func TestCleanup_FailureContinuation(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")

	// Create a deployment and secret that cleanup should try to delete
	deployName := DeploymentName("test-gw")
	deploy := &appsv1.Deployment{
		Name:      deployName,
		Namespace: "default",
	}
	secretName := TunnelSecretName("test-gw")
	secret := &v1.Secret{
		Name:      secretName,
		Namespace: "default",
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, deploy, secret).Build()
	mock := newMockClient().withExistingTunnel("tunnel-id", TunnelName(gw))
	mock.deleteErr = fmt.Errorf("tunnel delete API error")

	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	err := r.cleanup(context.Background(), gw)

	// Should return the first error (tunnel deletion)
	if err == nil {
		t.Fatal("cleanup should return error when tunnel deletion fails")
	}
	if err.Error() != "tunnel delete API error" {
		t.Errorf("expected tunnel delete error, got: %v", err)
	}

	// Verify all three cleanup steps were attempted despite the tunnel delete error
	calls := mock.getCalls()
	var hasGet, hasDelete bool
	for _, call := range calls {
		switch call.method {
		case "GetTunnelByName":
			hasGet = true
		case "DeleteTunnel":
			hasDelete = true
		}
	}
	if !hasGet {
		t.Error("expected GetTunnelByName call")
	}
	if !hasDelete {
		t.Error("expected DeleteTunnel call")
	}

	// Deployment and secret should still have been attempted for deletion
	// (they would succeed since the fake client allows it)
	var existingDeploy appsv1.Deployment
	deployErr := c.Get(context.Background(), types.NamespacedName{Name: deployName, Namespace: "default"}, &existingDeploy)
	if deployErr == nil {
		t.Error("deployment should have been deleted despite tunnel delete failure")
	}

	var existingSecret v1.Secret
	secretErr := c.Get(context.Background(), types.NamespacedName{Name: secretName, Namespace: "default"}, &existingSecret)
	if secretErr == nil {
		t.Error("secret should have been deleted despite tunnel delete failure")
	}
}

// ---------------------------------------------------------------------------
// T20: Infrastructure label collision with 'app' label
// ---------------------------------------------------------------------------

func TestBuildDeployment_InfrastructureLabelCollision(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	gw.Spec.Infrastructure = &gwapiv1.GatewayInfrastructure{
		Labels: map[gwapiv1.LabelKey]gwapiv1.LabelValue{
			"app": "override",
		},
	}

	deploy := BuildCloudflaredDeployment(gw, "test-secret", nil)

	// Infrastructure labels are layered onto the object/template labels, so the
	// 'app' label there reflects the override.
	if deploy.Labels["app"] != "override" {
		t.Errorf("infrastructure 'app' label should override built-in object label, got %q", deploy.Labels["app"])
	}

	// The selector is immutable on a Deployment, so it must never be affected by
	// infrastructure labels — it always keeps the built-in identity label.
	wantSelector := DeploymentName(gw.Name)
	if got := deploy.Spec.Selector.MatchLabels["app"]; got != wantSelector {
		t.Errorf("selector 'app' label must stay %q, got %q", wantSelector, got)
	}
}

func TestBuildDeployment_PodLabelsDoNotPolluteSelector(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	cfg := &cfv1alpha1.CloudflareTunnelConfigSpec{
		PodLabels: map[string]string{"team": "alpha", "app": "should-not-leak"},
	}

	deploy := BuildCloudflaredDeployment(gw, "test-secret", cfg)

	// PodLabels apply to the pod template.
	if deploy.Spec.Template.Labels["team"] != "alpha" {
		t.Errorf("expected pod template to carry podLabel team=alpha, got %q", deploy.Spec.Template.Labels["team"])
	}

	// The immutable selector must not pick up any pod labels — otherwise a later
	// change to PodLabels makes the Deployment update fail (selector is immutable).
	wantSelector := DeploymentName(gw.Name)
	if got := deploy.Spec.Selector.MatchLabels["app"]; got != wantSelector {
		t.Errorf("selector 'app' must stay %q, got %q", wantSelector, got)
	}
	if _, leaked := deploy.Spec.Selector.MatchLabels["team"]; leaked {
		t.Errorf("podLabel 'team' must not leak into the immutable selector: %v", deploy.Spec.Selector.MatchLabels)
	}
}

// ---------------------------------------------------------------------------
// T18: CloudflareOriginPolicy application tests
// ---------------------------------------------------------------------------

func makeOriginPolicy(name, namespace, targetKind, targetName string, spec cfv1alpha1.CloudflareOriginPolicySpec) cfv1alpha1.CloudflareOriginPolicy {
	spec.TargetRefs = []gwapiv1.LocalPolicyTargetReference{{
		Group: gwapiv1.GroupName,
		Kind:  gwapiv1.Kind(targetKind),
		Name:  gwapiv1.ObjectName(targetName),
	}}
	return cfv1alpha1.CloudflareOriginPolicy{
		Name: name, Namespace: namespace,
		Spec: spec,
	}
}

func TestFindAccessConfigForTarget_OldestWins(t *testing.T) {
	mkPolicy := func(name, team string, createdUnix int64) cfv1alpha1.CloudflareAccessPolicy {
		return cfv1alpha1.CloudflareAccessPolicy{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.Unix(createdUnix, 0),
			Spec: cfv1alpha1.CloudflareAccessPolicySpec{
				TargetRefs: []gwapiv1.LocalPolicyTargetReference{{
					Group: gwapiv1.GroupName,
					Kind:  "Gateway",
					Name:  "gw",
				}},
				TeamName: team,
			},
		}
	}

	// 'zzz' is the older policy and must win, even though 'aaa' sorts first and
	// would be returned by a naive first-match (client List order is not
	// creationTimestamp-ordered). This must agree with the Conflicted/Accepted
	// status decided by evaluatePolicyAcceptance/policyOlderThan.
	older := mkPolicy("zzz", "good-team", 100)
	newer := mkPolicy("aaa", "evil-team", 200)

	for _, order := range [][]cfv1alpha1.CloudflareAccessPolicy{
		{newer, older},
		{older, newer},
	} {
		cfg := findAccessConfigForTarget(order, "default", gwapiv1.GroupName, "Gateway", "gw")
		if cfg == nil {
			t.Fatalf("expected a matching access config, got nil")
		}
		if cfg.TeamName != "good-team" {
			t.Errorf("oldest policy should win: want team good-team, got %q (order %v)", cfg.TeamName, order)
		}
	}
}

func httpRouteWithBackend(name string, hostnames ...gwapiv1.Hostname) gwapiv1.HTTPRoute {
	port := gwapiv1.PortNumber(80)
	return gwapiv1.HTTPRoute{
		Name: name, Namespace: "default",
		Spec: gwapiv1.HTTPRouteSpec{
			Hostnames: hostnames,
			Rules: []gwapiv1.HTTPRouteRule{{
				BackendRefs: []gwapiv1.HTTPBackendRef{{
					Name: gwapiv1.ObjectName("svc-" + name),
					Port: &port,
				}},
			}},
		},
	}
}

func TestApplyOriginPolicies_OnlyTargetedRoute(t *testing.T) {
	routes := []gwapiv1.HTTPRoute{
		httpRouteWithBackend("route-untargeted", "a.example.com"),
		httpRouteWithBackend("route-targeted", "b.example.com"),
	}
	rules := cfclient.BuildIngressRules(routes, cfclient.NilResolver)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rules))
	}

	policies := []cfv1alpha1.CloudflareOriginPolicy{
		makeOriginPolicy("p", "default", "HTTPRoute", "route-targeted",
			cfv1alpha1.CloudflareOriginPolicySpec{ProxyType: new("socks")}),
	}
	applyOriginPolicies(policies, "default", "gw", rules)

	if rules[0].OriginRequest != nil {
		t.Errorf("untargeted route should have nil originRequest, got %+v", rules[0].OriginRequest)
	}
	if rules[1].OriginRequest == nil || rules[1].OriginRequest.ProxyType == nil || *rules[1].OriginRequest.ProxyType != "socks" {
		t.Errorf("expected proxyType 'socks' on targeted route, got %+v", rules[1].OriginRequest)
	}
}

func TestApplyOriginPolicies_MultiHostname(t *testing.T) {
	routes := []gwapiv1.HTTPRoute{httpRouteWithBackend("multi-host", "a.example.com", "b.example.com")}
	rules := cfclient.BuildIngressRules(routes, cfclient.NilResolver)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules (one per hostname), got %d", len(rules))
	}

	policies := []cfv1alpha1.CloudflareOriginPolicy{
		makeOriginPolicy("p", "default", "HTTPRoute", "multi-host",
			cfv1alpha1.CloudflareOriginPolicySpec{DisableChunkedEncoding: new(true)}),
	}
	applyOriginPolicies(policies, "default", "gw", rules)

	for i, rule := range rules {
		if rule.OriginRequest == nil || rule.OriginRequest.DisableChunkedEncoding == nil || !*rule.OriginRequest.DisableChunkedEncoding {
			t.Errorf("rule %d: expected disableChunkedEncoding=true, got %+v", i, rule.OriginRequest)
		}
	}
}

// Inherited precedence: a Gateway-level policy is the default; a route-level
// policy overrides it for that route.
func TestApplyOriginPolicies_InheritedPrecedence(t *testing.T) {
	routes := []gwapiv1.HTTPRoute{httpRouteWithBackend("route", "a.example.com")}
	rules := cfclient.BuildIngressRules(routes, cfclient.NilResolver)

	policies := []cfv1alpha1.CloudflareOriginPolicy{
		makeOriginPolicy("gw-default", "default", "Gateway", "gw",
			cfv1alpha1.CloudflareOriginPolicySpec{
				NoHappyEyeballs:        new(true),
				DisableChunkedEncoding: new(true),
			}),
		makeOriginPolicy("route-override", "default", "HTTPRoute", "route",
			cfv1alpha1.CloudflareOriginPolicySpec{NoHappyEyeballs: new(false)}),
	}
	applyOriginPolicies(policies, "default", "gw", rules)

	or := rules[0].OriginRequest
	if or == nil {
		t.Fatal("expected originRequest")
	}
	// Route-level wins for noHappyEyeballs.
	if or.NoHappyEyeballs == nil || *or.NoHappyEyeballs {
		t.Errorf("route-level noHappyEyeballs=false should win, got %v", or.NoHappyEyeballs)
	}
	// Gateway-level default inherited where the route is silent.
	if or.DisableChunkedEncoding == nil || !*or.DisableChunkedEncoding {
		t.Errorf("expected gateway-level disableChunkedEncoding=true inherited, got %v", or.DisableChunkedEncoding)
	}
}

func TestServiceToGateways(t *testing.T) {
	local := gwapiv1.BackendObjectReference{Name: "api"}
	remote := gwapiv1.BackendObjectReference{Name: "api", Namespace: new(gwapiv1.Namespace("backends"))}
	base := &gwapiv1.HTTPRoute{
		Name: "http", Namespace: "backends",
		Spec: gwapiv1.HTTPRouteSpec{
			CommonRouteSpec: gwapiv1.CommonRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "http-gw"}, {Name: "http-gw"}}},
			Rules: []gwapiv1.HTTPRouteRule{{BackendRefs: []gwapiv1.HTTPBackendRef{
				{Name: "unrelated"},
				{BackendObjectReference: local},
			}}},
		},
	}
	objects := make([]client.Object, 0, 10)
	objects = append(objects,
		base,
		&gwapiv1.GRPCRoute{
			Name: "grpc", Namespace: "apps",
			Spec: gwapiv1.GRPCRouteSpec{
				CommonRouteSpec: gwapiv1.CommonRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "grpc-gw", Namespace: new(gwapiv1.Namespace("gateways"))}}},
				Rules:           []gwapiv1.GRPCRouteRule{{BackendRefs: []gwapiv1.GRPCBackendRef{{BackendObjectReference: remote}}}},
			},
		},
		&gwapiv1.TLSRoute{
			Name: "tls", Namespace: "backends",
			Spec: gwapiv1.TLSRouteSpec{
				CommonRouteSpec: gwapiv1.CommonRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "tls-gw"}}},
				Rules:           []gwapiv1.TLSRouteRule{{BackendRefs: []gwapiv1.BackendRef{{Name: "api", Group: new(gwapiv1.Group("core")), Kind: new(gwapiv1.Kind("Service"))}}}},
			},
		},
		&gwapiv1.TCPRoute{
			Name: "tcp", Namespace: "apps",
			Spec: gwapiv1.TCPRouteSpec{
				CommonRouteSpec: gwapiv1.CommonRouteSpec{ParentRefs: []gwapiv1.ParentReference{{Name: "tcp-gw"}}},
				Rules:           []gwapiv1.TCPRouteRule{{BackendRefs: []gwapiv1.BackendRef{{BackendObjectReference: remote}}}},
			},
		},
		&gwapiv1.Gateway{Name: "unrelated-gw", Namespace: "backends"},
	)
	for _, tc := range []struct {
		name string
		ns   string
		ref  gwapiv1.BackendObjectReference
	}{
		{name: "other-name", ns: "backends", ref: gwapiv1.BackendObjectReference{Name: "other"}},
		{name: "other-default-namespace", ns: "apps", ref: local},
		{name: "other-explicit-namespace", ns: "backends", ref: gwapiv1.BackendObjectReference{Name: "api", Namespace: new(gwapiv1.Namespace("elsewhere"))}},
		{name: "other-group", ns: "backends", ref: gwapiv1.BackendObjectReference{Name: "api", Group: new(gwapiv1.Group("example.com"))}},
		{name: "other-kind", ns: "backends", ref: gwapiv1.BackendObjectReference{Name: "api", Kind: new(gwapiv1.Kind("ConfigMap"))}},
	} {
		route := base.DeepCopy()
		route.Name, route.Namespace = tc.name, tc.ns
		route.Spec.ParentRefs = []gwapiv1.ParentReference{{Name: "unrelated-gw"}}
		route.Spec.Rules[0].BackendRefs = []gwapiv1.HTTPBackendRef{{BackendObjectReference: tc.ref}}
		objects = append(objects, route)
	}
	r := &GatewayReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objects...).Build()}
	svc := &v1.Service{Name: "api", Namespace: "backends"}
	requests := r.serviceToGateways(context.Background(), svc)
	want := map[types.NamespacedName]bool{
		{Namespace: "backends", Name: "http-gw"}: true,
		{Namespace: "gateways", Name: "grpc-gw"}: true,
		{Namespace: "backends", Name: "tls-gw"}:  true,
		{Namespace: "apps", Name: "tcp-gw"}:      true,
	}
	for _, request := range requests {
		if !want[request.NamespacedName] {
			t.Fatalf("unexpected or duplicate Gateway: %v", request)
		}
		delete(want, request.NamespacedName)
	}
	if len(want) != 0 {
		t.Fatalf("missing Gateways: %v", want)
	}
	if got := r.serviceToGateways(context.Background(), &v1.Service{Name: "unused", Namespace: "backends"}); len(got) != 0 {
		t.Fatalf("unreferenced Service must not enqueue Gateways: %v", got)
	}
}

func TestReconcile_NoOpSkipsCloudflareCalls(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()
	route := makeHTTPRoute("web", "default", "test-gw")

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc, route).
		WithStatusSubresource(gw, gc, route).
		Build()
	mock := newMockClient()
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	req := reconcile.Request{Name: "test-gw", Namespace: "default"}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile failed: %v", err)
	}

	mock.mu.Lock()
	mock.calls = nil
	mock.mu.Unlock()

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
	if calls := mock.getCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 Cloudflare calls on no-op reconcile, got %v", calls)
	}
}

func TestReconcile_RejectedAndDetachedRouteStatus(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()

	// Route in another namespace is disallowed by default NamespacesFromSame.
	rejected := makeHTTPRoute("disallowed", "other", "test-gw")
	rejected.Spec.ParentRefs[0].Namespace = new(gwapiv1.Namespace("default"))

	// Detached route no longer references test-gw, but carries stale parent status.
	detached := makeHTTPRoute("detached", "default", "some-other-gw")
	detached.Status.Parents = []gwapiv1.RouteParentStatus{{
		ParentRef: gwapiv1.ParentReference{
			Group:     new(gwapiv1.Group(gwapiv1.GroupName)),
			Kind:      new(gwapiv1.Kind("Gateway")),
			Namespace: new(gwapiv1.Namespace("default")),
			Name:      "test-gw",
		},
		ControllerName: gwapiv1.GatewayController(ControllerName),
	}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc, rejected, detached).
		WithStatusSubresource(gw, gc, rejected, detached).
		Build()
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: newMockClient(),
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{Name: "test-gw", Namespace: "default"}); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	var gotRejected gwapiv1.HTTPRoute
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(rejected), &gotRejected); err != nil {
		t.Fatalf("get rejected route: %v", err)
	}
	if len(gotRejected.Status.Parents) != 1 {
		t.Fatalf("expected 1 parent status on rejected route, got %d", len(gotRejected.Status.Parents))
	}
	var foundRejected bool
	for _, cond := range gotRejected.Status.Parents[0].Conditions {
		if cond.Type == string(gwapiv1.RouteConditionAccepted) &&
			cond.Status == metav1.ConditionFalse &&
			cond.Reason == string(gwapiv1.RouteReasonNotAllowedByListeners) {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Errorf("expected Accepted=False/NotAllowedByListeners on rejected route, got %+v", gotRejected.Status.Parents[0].Conditions)
	}

	var gotDetached gwapiv1.HTTPRoute
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(detached), &gotDetached); err != nil {
		t.Fatalf("get detached route: %v", err)
	}
	if len(gotDetached.Status.Parents) != 0 {
		t.Errorf("expected stale parent status pruned on detached route, got %+v", gotDetached.Status.Parents)
	}
}

func TestReconcile_PerListenerCounts(t *testing.T) {
	scheme := testScheme()
	from := gwapiv1.NamespacesFromSame
	gw := makeGateway("test-gw", "default")
	gw.Spec.Listeners = []gwapiv1.Listener{
		{
			Name:          "http-a",
			Port:          80,
			Protocol:      gwapiv1.HTTPProtocolType,
			Hostname:      new(gwapiv1.Hostname("a.example.com")),
			AllowedRoutes: &gwapiv1.AllowedRoutes{Namespaces: &gwapiv1.RouteNamespaces{From: &from}},
		},
		{
			Name:          "http-b",
			Port:          80,
			Protocol:      gwapiv1.HTTPProtocolType,
			Hostname:      new(gwapiv1.Hostname("b.example.com")),
			AllowedRoutes: &gwapiv1.AllowedRoutes{Namespaces: &gwapiv1.RouteNamespaces{From: &from}},
		},
	}
	gc := makeGatewayClass()
	routeA := makeHTTPRoute("route-a", "default", "test-gw")
	routeA.Spec.Hostnames = []gwapiv1.Hostname{"a.example.com"}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc, routeA).
		WithStatusSubresource(gw, gc, routeA).
		Build()
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: newMockClient(),
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{Name: "test-gw", Namespace: "default"}); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	var gotGW gwapiv1.Gateway
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(gw), &gotGW); err != nil {
		t.Fatalf("get gateway: %v", err)
	}
	counts := map[gwapiv1.SectionName]int32{}
	for _, ls := range gotGW.Status.Listeners {
		counts[ls.Name] = ls.AttachedRoutes
	}
	if counts["http-a"] != 1 || counts["http-b"] != 0 {
		t.Fatalf("listener counts = %v, want http-a=1 http-b=0", counts)
	}
}

func TestApplyDeployment_PropagatesAnnotationsAndPreservesServerAnnotations(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	existing := BuildCloudflaredDeployment(gw, TunnelSecretName(gw.Name), nil)
	existing.Annotations = map[string]string{"deployment.kubernetes.io/revision": "3"}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, existing).Build()
	r := &GatewayReconciler{Client: c, CloudflareClient: newMockClient(), ControllerName: gwapiv1.GatewayController(ControllerName)}

	gw.Spec.Infrastructure = &gwapiv1.GatewayInfrastructure{
		Annotations: map[gwapiv1.AnnotationKey]gwapiv1.AnnotationValue{
			"custom.io/owner": "netops",
		},
	}
	desired := BuildCloudflaredDeployment(gw, TunnelSecretName(gw.Name), nil)
	if err := r.applyDeployment(context.Background(), gw, desired); err != nil {
		t.Fatalf("applyDeployment failed: %v", err)
	}

	var got appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), &got); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if got.Annotations["custom.io/owner"] != "netops" {
		t.Errorf("expected custom.io/owner=netops, got %v", got.Annotations)
	}
	if got.Annotations["deployment.kubernetes.io/revision"] != "3" {
		t.Errorf("expected server annotation preserved, got %v", got.Annotations)
	}
}

func TestCrossNamespacePolicyIsolation(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	routeDefault := makeHTTPRoute("app", "default", "test-gw")
	routeOther := makeHTTPRoute("app", "other", "test-gw")

	policies := []cfv1alpha1.CloudflareAccessPolicy{
		*makeAccessPolicy("default-pol", "default", "default-team", true, nil, "HTTPRoute", "app"),
	}
	rules := cfclient.BuildIngressRules([]gwapiv1.HTTPRoute{*routeDefault, *routeOther}, cfclient.NilResolver)
	rules = applyAccessPolicies(policies, rules, gw)

	if rules[0].OriginRequest == nil || rules[0].OriginRequest.Access == nil || rules[0].OriginRequest.Access.TeamName != "default-team" {
		t.Errorf("default/app should receive default-team access policy, got %+v", rules[0].OriginRequest)
	}
	if rules[1].OriginRequest != nil && rules[1].OriginRequest.Access != nil {
		t.Errorf("other/app must not receive policy from default namespace, got %+v", rules[1].OriginRequest.Access)
	}
}

func TestReconcile_GatewayPolicyAffectedPersisted(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: newMockClient(),
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	req := reconcile.Request{Name: "test-gw", Namespace: "default"}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile failed: %v", err)
	}

	// Attach an access policy to the already-reconciled Gateway.
	pol := makeAccessPolicy("gw-access", "default", "team", true, nil, "Gateway", "test-gw")
	if err := c.Create(context.Background(), pol); err != nil {
		t.Fatalf("create policy: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}

	var gotGW gwapiv1.Gateway
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(gw), &gotGW); err != nil {
		t.Fatalf("get gateway: %v", err)
	}
	var found bool
	for _, cond := range gotGW.Status.Conditions {
		if cond.Type == accessPolicyAffectedConditionType && cond.Status == metav1.ConditionTrue {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s=True persisted on Gateway, got %+v", accessPolicyAffectedConditionType, gotGW.Status.Conditions)
	}
}

func TestReconcile_LegacyTunnelAdopted(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	gw.Status.Addresses = []gwapiv1.GatewayStatusAddress{{
		Type:  new(gwapiv1.HostnameAddressType),
		Value: "legacy-id.cfargotunnel.com",
	}}
	gc := makeGatewayClass()

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gw, gc).
		WithStatusSubresource(gw, gc, &cfv1alpha1.CloudflareAccessPolicy{}).
		Build()
	mock := newMockClient().withExistingTunnel("legacy-id", "test-gw")
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{Name: "test-gw", Namespace: "default"}); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	for _, call := range mock.getCalls() {
		if call.method == "CreateTunnel" {
			t.Fatal("legacy tunnel should be adopted instead of creating a new tunnel")
		}
	}
}

func TestBuildDeployment_ControllerLabelsProtectedAndTCPProtocol(t *testing.T) {
	gw := makeGateway("test-gw", "default")
	gw.Spec.Infrastructure = &gwapiv1.GatewayInfrastructure{
		Labels: map[gwapiv1.LabelKey]gwapiv1.LabelValue{
			"app":                               "hijacked",
			gwapiv1.LabelKey(ManagedByLabelKey): "someone-else",
		},
	}
	deploy := BuildCloudflaredDeployment(gw, "test-secret", nil)
	if deploy.Labels[ManagedByLabelKey] != ManagedByLabelValue {
		t.Errorf("managed-by label overwritten: %q", deploy.Labels[ManagedByLabelKey])
	}
	if deploy.Spec.Template.Labels["app"] != "cloudflared-test-gw" {
		t.Errorf("pod app label overwritten: %q", deploy.Spec.Template.Labels["app"])
	}
	if deploy.Spec.Template.Spec.Containers[0].Ports[0].Protocol != v1.ProtocolTCP {
		t.Errorf("metrics port protocol = %q, want TCP", deploy.Spec.Template.Spec.Containers[0].Ports[0].Protocol)
	}
}

func TestRouteEventToGateways_IncludesStatusParents(t *testing.T) {
	r := &GatewayReconciler{ControllerName: gwapiv1.GatewayController(ControllerName)}
	route := &gwapiv1.HTTPRoute{
		Name:      "web",
		Namespace: "apps",
		Status: gwapiv1.HTTPRouteStatus{
			RouteStatus: gwapiv1.RouteStatus{
				Parents: []gwapiv1.RouteParentStatus{{
					ParentRef: gwapiv1.ParentReference{
						Namespace: new(gwapiv1.Namespace("gateways")),
						Name:      "detached-gw",
					},
					ControllerName: gwapiv1.GatewayController(ControllerName),
				}},
			},
		},
	}
	reqs := r.routeEventToGateways(context.Background(), route)
	if len(reqs) != 1 || reqs[0].Namespace != "gateways" || reqs[0].Name != "detached-gw" {
		t.Fatalf("expected detached Gateway gateways/detached-gw enqueued, got %+v", reqs)
	}
}

func TestApplyDeployment_PreservesPodTemplateAnnotationsAndTokenHash(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	existing := BuildCloudflaredDeployment(gw, TunnelSecretName(gw.Name), nil)
	existing.Spec.Template.Annotations = map[string]string{
		"kubectl.kubernetes.io/restartedAt": "2026-01-01T00:00:00Z",
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, existing).Build()
	r := &GatewayReconciler{Client: c, CloudflareClient: newMockClient(), ControllerName: gwapiv1.GatewayController(ControllerName)}

	desired := BuildCloudflaredDeployment(gw, TunnelSecretName(gw.Name), nil)
	setDeploymentTokenHash(desired, "sample-token")
	if err := r.applyDeployment(context.Background(), gw, desired); err != nil {
		t.Fatalf("applyDeployment failed: %v", err)
	}

	var got appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), &got); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if got.Spec.Template.Annotations[tokenHashAnnotation] == "" {
		t.Error("expected token-hash pod template annotation")
	}
	if got.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] != "2026-01-01T00:00:00Z" {
		t.Errorf("expected restartedAt pod annotation preserved, got %v", got.Spec.Template.Annotations)
	}
}

func TestTunnelName_NoCrossNamespaceCollision(t *testing.T) {
	gw1 := makeGateway("prod", "team-a")
	gw2 := makeGateway("a-prod", "team")
	if TunnelName(gw1) == TunnelName(gw2) {
		t.Fatalf("TunnelName collided: %q == %q", TunnelName(gw1), TunnelName(gw2))
	}
	longGW := makeGateway("very-long-gateway-name-that-exceeds-sixty-three-characters-total", "very-long-namespace-name")
	if n := TunnelName(longGW); len(n) > maxTunnelNameLen {
		t.Errorf("TunnelName length = %d, want <= %d (%q)", len(n), maxTunnelNameLen, n)
	}
}

func TestReconcile_GatewayClassDeletedBeforeGateway(t *testing.T) {
	scheme := testScheme()
	gw := makeGateway("test-gw", "default")
	now := metav1.Now()
	gw.DeletionTimestamp = &now
	gw.Finalizers = []string{finalizerName}

	// GatewayClass is already deleted (absent from client).
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build()
	mock := newMockClient().withExistingTunnel("tunnel-id", TunnelName(gw))
	r := &GatewayReconciler{
		Client:           c,
		CloudflareClient: mock,
		ControllerName:   gwapiv1.GatewayController(ControllerName),
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{Name: gw.Name, Namespace: gw.Namespace}); err != nil {
		t.Fatalf("reconcile failed when GatewayClass is missing: %v", err)
	}

	var got gwapiv1.Gateway
	err := c.Get(context.Background(), client.ObjectKeyFromObject(gw), &got)
	if err == nil && len(got.Finalizers) != 0 {
		t.Fatalf("expected finalizer removed, got %v", got.Finalizers)
	}
}

func TestFinalizeIngressRules_SingleFinalCatchAll(t *testing.T) {
	l7 := []cfclient.BuiltRule{
		{IngressRule: cfclient.IngressRule{Hostname: "a.example.com", Service: "http://a.default:80"}},
		{IngressRule: cfclient.IngressRule{Hostname: "bad.example.com", Service: "http://bad.default:80"}, InvalidRegex: true},
	}
	tcp := []cfclient.BuiltRule{
		{IngressRule: cfclient.IngressRule{Service: "tcp://db.default:5432"}},
	}
	got := finalizeIngressRules(l7, nil, tcp)
	if len(got) != 2 {
		t.Fatalf("expected 2 rules (1 specific + 1 catch-all), got %+v", got)
	}
	if got[0].Hostname != "a.example.com" || got[1].Service != "tcp://db.default:5432" {
		t.Fatalf("unexpected rule order: %+v", got)
	}
}

func TestAcceptedAccessPolicies_ConflictedPolicyNotEnforcedOnOtherTargets(t *testing.T) {
	t0 := metav1.Unix(1000, 0)
	t1 := metav1.Unix(2000, 0)
	older := cfv1alpha1.CloudflareAccessPolicy{
		Name: "older", Namespace: "default", CreationTimestamp: t0,
		Spec: cfv1alpha1.CloudflareAccessPolicySpec{
			TargetRefs: []gwapiv1.LocalPolicyTargetReference{{Group: gwapiv1.GroupName, Kind: "HTTPRoute", Name: "r1"}},
			TeamName:   "team-old",
			Required:   true,
		},
	}
	newer := cfv1alpha1.CloudflareAccessPolicy{
		Name: "newer", Namespace: "default", CreationTimestamp: t1,
		Spec: cfv1alpha1.CloudflareAccessPolicySpec{
			TargetRefs: []gwapiv1.LocalPolicyTargetReference{
				{Group: gwapiv1.GroupName, Kind: "HTTPRoute", Name: "r1"},
				{Group: gwapiv1.GroupName, Kind: "HTTPRoute", Name: "r2"},
			},
			TeamName: "team-new",
			Required: true,
		},
	}

	valid := map[string]bool{
		targetKey("default", "HTTPRoute", "r1"): true,
		targetKey("default", "HTTPRoute", "r2"): true,
	}
	accepted := acceptedAccessPolicies([]cfv1alpha1.CloudflareAccessPolicy{older, newer}, valid)
	if len(accepted) != 1 || accepted[0].Name != "older" {
		t.Fatalf("expected only older policy accepted, got %+v", accepted)
	}
}

func TestResolveTunnelConfig_UnsupportedGatewayClassParametersRef(t *testing.T) {
	gc := makeGatewayClass()
	gc.Spec.ParametersRef = &gwapiv1.ParametersReference{
		Group: "other.example.com",
		Kind:  "OtherConfig",
		Name:  "cfg",
	}
	gw := makeGateway("test-gw", "default")
	r := &GatewayReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme()).Build()}

	_, ok, msg := r.resolveTunnelConfig(context.Background(), gw, gc)
	if ok || msg == "" {
		t.Fatalf("expected classParamsOK=false for unsupported parametersRef, got ok=%v msg=%q", ok, msg)
	}
}
