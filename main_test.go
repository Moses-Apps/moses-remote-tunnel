package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moses-platform/moses-tunnel/internal/tunnel"
)

func TestHealthEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/health", nil)
	w := httptest.NewRecorder()

	handleHealth(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /health: expected 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "healthy") {
		t.Errorf("GET /health: expected body with 'healthy', got %q", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "moses-tunnel") {
		t.Errorf("GET /health: expected service 'moses-tunnel', got %q", w.Body.String())
	}
}

// CHAT-8qiu0: the API is registered ONCE, under MOSES_BASE_PATH. When no
// base path is set that collapses to the canonical /api/v1/... path.
func TestRoutes_NoBasePath(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "")
	req := httptest.NewRequest("GET", "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /api/v1/status (no base path): expected 200, got %d", rec.Code)
	}
}

// CHAT-8qiu0: with a base path set the API MUST be reachable at the
// base-path-prefixed path — this is where the workspace-tool proxy and the
// browser both call it.
func TestRoutes_SubPathMount(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	req := httptest.NewRequest("GET", "/apps/t/x/api/v1/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /apps/t/x/api/v1/status: expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "moses-tunnel") {
		t.Errorf("GET /apps/t/x/api/v1/status: unexpected body %q", rec.Body.String())
	}
}

// CHAT-8qiu0: /health answers at BOTH the canonical path (kubelet probe,
// bypasses ingress) AND the base-path-prefixed path (sub-path callers).
func TestRoutes_SubPath_HealthAtBothPaths(t *testing.T) {
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	for _, path := range []string{"/health", "/apps/t/x/health"} {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: expected 200, got %d", path, rec.Code)
		}
	}
}

// CHAT-8qiu0: /api/openapi.json stays canonical (platform discovery hook).
func TestRoutes_OpenAPICanonical(t *testing.T) {
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	req := httptest.NewRequest("GET", "/api/openapi.json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /api/openapi.json: expected 200, got %d", rec.Code)
	}
}

// CHAT-8qiu0: the tunnel control endpoints mount under MOSES_BASE_PATH too.
func TestRoutes_TunnelControlEndpointsUnderBasePath(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{}) // not configured → enable 500s, but route resolves
	t.Cleanup(func() { tunnelManager = nil })

	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	for _, path := range []string{"/apps/t/x/api/v1/tunnel/enable", "/apps/t/x/api/v1/tunnel/disable"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		// Route must resolve (not 404). enable on an unconfigured manager
		// returns 500; disable on an idle manager returns 200.
		if rec.Code == http.StatusNotFound {
			t.Errorf("POST %s: route not registered (404)", path)
		}
	}
}

// CHAT-8qiu0 acceptance check: the OpenAPI spec's servers[] (if present)
// MUST stay base-path-free — the platform's openapi_parser folds
// servers[0].url into endpoint.Path and the proxy prepends MOSES_BASE_PATH.
func TestOpenAPISpec_ServersBasePathFree(t *testing.T) {
	specPath := filepath.Join("api", "openapi.json")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read OpenAPI spec %s: %v", specPath, err)
	}
	var spec struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI spec %s: %v", specPath, err)
	}
	for _, s := range spec.Servers {
		if strings.Contains(s.URL, "/apps/") {
			t.Errorf("servers[].url %q must not contain a /apps/ base-path prefix", s.URL)
		}
	}
}

// TestOpenAPISpec_DeclaresControlEndpoints: the spec must describe the three
// real control endpoints so the platform's discovery hook turns them into
// MCP tools.
func TestOpenAPISpec_DeclaresControlEndpoints(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("api", "openapi.json"))
	if err != nil {
		t.Fatalf("read OpenAPI spec: %v", err)
	}
	var spec struct {
		Paths map[string]map[string]interface{} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI spec: %v", err)
	}
	for _, want := range []string{"/health", "/api/v1/status", "/api/v1/tunnel/enable", "/api/v1/tunnel/disable"} {
		if _, ok := spec.Paths[want]; !ok {
			t.Errorf("OpenAPI spec missing path %q", want)
		}
	}
}

// TestRenderIndex_SubstitutesMosesConfig verifies the BLF-J server-side
// substitution: chart/deployment/api-base values are interpolated into the
// <meta name="moses-config"> tag the browser-logger snippet reads.
func TestRenderIndex_SubstitutesMosesConfig(t *testing.T) {
	loadIndexTemplate()
	if indexTemplate == nil {
		t.Fatal("indexTemplate is nil after loadIndexTemplate; embedded index.html missing or unparseable")
	}

	w := httptest.NewRecorder()
	if !renderIndex(w, indexContext{
		ChartID:      "chart-123",
		DeploymentID: "dep-abc",
		APIBase:      "http://moses.local",
	}) {
		t.Fatal("renderIndex returned false despite indexTemplate being set")
	}

	body := w.Body.String()
	for _, want := range []string{
		`name="moses-config"`,
		`data-chart-id="chart-123"`,
		`data-deployment-id="dep-abc"`,
		`data-api-base="http://moses.local"`,
		`moses-browser-logger.js`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered index missing %q\n--- body ---\n%s", want, body)
		}
	}
}

// TestRenderIndex_EmptyContextStillRendersTag verifies that when the env
// vars are absent the meta tag is still emitted (with empty data-* values).
func TestRenderIndex_EmptyContextStillRendersTag(t *testing.T) {
	loadIndexTemplate()
	if indexTemplate == nil {
		t.Fatal("indexTemplate is nil after loadIndexTemplate")
	}

	w := httptest.NewRecorder()
	if !renderIndex(w, indexContext{}) {
		t.Fatal("renderIndex returned false despite indexTemplate being set")
	}

	body := w.Body.String()
	if !strings.Contains(body, `name="moses-config"`) {
		t.Errorf("expected <meta name=\"moses-config\"> tag even with empty context\n--- body ---\n%s", body)
	}
	if !strings.Contains(body, `data-chart-id=""`) {
		t.Errorf("expected empty data-chart-id when env var missing\n--- body ---\n%s", body)
	}
}

// CHAT-pxeo.12: TestStatus_TenantMismatch403 verifies the 403 cross-check
// fires on /api/v1/status when the caller-supplied X-Moses-Tenant-ID header
// disagrees with the deploy-pinned MOSES_TENANT_ID env.
func TestStatus_TenantMismatch403(t *testing.T) {
	t.Setenv("MOSES_TENANT_ID", "self-tenant-uuid-deploy-pinned")
	t.Setenv("MOSES_DEPLOYED", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set("X-Moses-Tenant-ID", "caller-tenant-uuid-different")
	rec := httptest.NewRecorder()
	handleStatus(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%q", rec.Code, rec.Body.String())
	}
	got := rec.Body.String()
	if !strings.Contains(got, `"error":"tenant_mismatch"`) {
		t.Errorf("expected tenant_mismatch error, got %q", got)
	}
	if !strings.Contains(got, `"code":"E_TENANT_MISMATCH"`) {
		t.Errorf("expected E_TENANT_MISMATCH code, got %q", got)
	}
	if strings.Contains(got, "caller-tenant-uuid-different") || strings.Contains(got, "self-tenant-uuid-deploy-pinned") {
		t.Errorf("body must NOT echo any tenant UUID; got %q", got)
	}
}

// CHAT-w6gt: the happy-path /status response must NOT include tenant UUIDs.
func TestStatus_HappyPath_NoTenantUUIDsInBody(t *testing.T) {
	t.Setenv("MOSES_TENANT_ID", "self-tenant-uuid-deploy-pinned")
	t.Setenv("MOSES_DEPLOYED", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set("X-Moses-Tenant-ID", "self-tenant-uuid-deploy-pinned")
	rec := httptest.NewRecorder()
	handleStatus(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	got := rec.Body.String()
	if strings.Contains(got, "self_tenant_id") || strings.Contains(got, "caller_tenant_id") {
		t.Errorf("body must NOT include tenant JSON keys; got %q", got)
	}
	if strings.Contains(got, "self-tenant-uuid-deploy-pinned") {
		t.Errorf("body must NOT echo the tenant UUID; got %q", got)
	}
}

// CHAT-pxeo.12: with the strict check disabled the cross-check is skipped.
func TestStatus_StrictTenantCheckDisabled(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	req.Header.Set("X-Moses-Tenant-ID", "caller-different")
	rec := httptest.NewRecorder()
	handleStatus(rec, req)

	if rec.Code == http.StatusForbidden {
		t.Errorf("cross-check should be skipped, got 403")
	}
}

// CHAT-t5d1u.6: /api/v1/status carries a "tunnel" object with the secret-free
// snapshot — { enabled, running, publicURL, provider, tailnet } — and NEVER
// the auth key.
func TestStatus_IncludesSecretFreeTunnelSnapshot(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{AuthKey: "tskey-SECRET-must-not-leak", EdgeURL: "http://edge.local"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	handleStatus(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var body struct {
		Tunnel tunnel.State `json:"tunnel"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse status body: %v", err)
	}
	if body.Tunnel.Provider != tunnel.Provider {
		t.Errorf("tunnel.provider: got %q want %q", body.Tunnel.Provider, tunnel.Provider)
	}
	if body.Tunnel.Enabled || body.Tunnel.Running {
		t.Errorf("fresh tunnel: want enabled=false running=false, got %+v", body.Tunnel)
	}
	// The auth key must never appear anywhere in the response.
	if strings.Contains(rec.Body.String(), "tskey-SECRET-must-not-leak") {
		t.Errorf("SECURITY: /api/v1/status leaked the auth key:\n%s", rec.Body.String())
	}
	for _, forbidden := range []string{"TS_AUTHKEY", "authKey", "auth_key", "tskey"} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Errorf("SECURITY: /api/v1/status body contains forbidden token %q", forbidden)
		}
	}
}

// TestStatus_NilManagerTolerated: handleStatus must not panic when the
// process-wide manager is nil (defensive — only reachable in tests).
func TestStatus_NilManagerTolerated(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = nil

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	handleStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with nil manager, got %d", rec.Code)
	}
}

// CHAT-t5d1u.6: POST /api/v1/tunnel/enable on an unconfigured manager (no
// TS_AUTHKEY / MOSES_EDGE_URL) returns a structured 503 — a missing config
// is a not-ready state, not a server fault — and never leaks a secret.
func TestTunnelEnable_NotConfigured(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{}) // unconfigured
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/enable", nil)
	rec := httptest.NewRecorder()
	handleTunnelEnable(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("enable unconfigured: expected 503, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "E_TUNNEL_ERROR") {
		t.Errorf("expected E_TUNNEL_ERROR, got %q", rec.Body.String())
	}
}

// TestTunnelEnable_RejectsGET: a GET on the enable endpoint is 405.
func TestTunnelEnable_RejectsGET(t *testing.T) {
	tunnelManager = tunnel.NewManager(tunnel.Config{})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/enable", nil)
	rec := httptest.NewRecorder()
	handleTunnelEnable(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET enable: expected 405, got %d", rec.Code)
	}
}

// CHAT-t5d1u.6: POST /api/v1/tunnel/disable on an idle manager is a safe
// 200 no-op (idempotent).
func TestTunnelDisable_IdleIsNoOp(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/disable", nil)
	rec := httptest.NewRecorder()
	handleTunnelDisable(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("disable idle: expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tunnel"`) {
		t.Errorf("disable response should carry a tunnel snapshot, got %q", rec.Body.String())
	}
}

// CHAT-pxeo.12: the mutating tunnel endpoints honour the tenant cross-check —
// a mismatched X-Moses-Tenant-ID yields 403 before the tunnel is touched.
func TestTunnelEnable_TenantMismatch403(t *testing.T) {
	t.Setenv("MOSES_TENANT_ID", "self-tenant")
	t.Setenv("MOSES_DEPLOYED", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	tunnelManager = tunnel.NewManager(tunnel.Config{AuthKey: "k", EdgeURL: "http://edge"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/enable", nil)
	req.Header.Set("X-Moses-Tenant-ID", "different-tenant")
	rec := httptest.NewRecorder()
	handleTunnelEnable(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("enable with tenant mismatch: expected 403, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "E_TENANT_MISMATCH") {
		t.Errorf("expected E_TENANT_MISMATCH, got %q", rec.Body.String())
	}
}

// CHAT-pbup: TestEmbeddingHeadersMiddleware verifies withEmbeddingHeaders
// emits Content-Security-Policy: frame-ancestors per the resolved policy.
func TestEmbeddingHeadersMiddleware(t *testing.T) {
	saved := resolvedEmbeddingPolicy
	t.Cleanup(func() { resolvedEmbeddingPolicy = saved })

	cases := []struct {
		name           string
		policy         embeddingPolicy
		wantCSP        string
		wantXFOpresent bool
	}{
		{
			name:           "public",
			policy:         embeddingPolicy{cspFrameAncestors: "*"},
			wantCSP:        "frame-ancestors *",
			wantXFOpresent: false,
		},
		{
			name:           "moses-only with multi-origin",
			policy:         embeddingPolicy{cspFrameAncestors: "https://moses.example.com tauri://localhost"},
			wantCSP:        "frame-ancestors https://moses.example.com tauri://localhost",
			wantXFOpresent: false,
		},
		{
			name:           "denied",
			policy:         embeddingPolicy{cspFrameAncestors: "'none'", xFrameOptions: "DENY"},
			wantCSP:        "frame-ancestors 'none'",
			wantXFOpresent: true,
		},
		{
			name:           "with reportUri appended",
			policy:         embeddingPolicy{cspFrameAncestors: "*", reportURI: "/csp-report"},
			wantCSP:        "frame-ancestors *; report-uri /csp-report",
			wantXFOpresent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolvedEmbeddingPolicy = tc.policy
			h := withEmbeddingHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "<html></html>")
			}))
			r := httptest.NewRequest("GET", "/", nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			gotCSP := w.Header().Get("Content-Security-Policy")
			if gotCSP != tc.wantCSP {
				t.Errorf("CSP got=%q want=%q", gotCSP, tc.wantCSP)
			}
			gotXFO := w.Header().Get("X-Frame-Options")
			if tc.wantXFOpresent && gotXFO == "" {
				t.Errorf("X-Frame-Options expected non-empty for %s", tc.name)
			}
			if !tc.wantXFOpresent && gotXFO != "" {
				t.Errorf("X-Frame-Options expected empty for %s, got %q", tc.name, gotXFO)
			}
		})
	}
}

// TestStatusEndpoint_DoesNotLeakAuthKeyEvenViaContext is a belt-and-braces
// check that a fully-exercised status call (with a configured manager) leaves
// no auth-key trace in the JSON.
func TestStatusEndpoint_DoesNotLeakAuthKeyEvenViaContext(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{AuthKey: "tskey-leak-canary", EdgeURL: "http://edge"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	handleStatus(rec, req)

	if strings.Contains(rec.Body.String(), "tskey-leak-canary") {
		t.Fatalf("SECURITY: auth key leaked in /status: %s", rec.Body.String())
	}
}
