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

// TestCSRF_FetchMetadataOnMutatingEndpoints verifies that the connector's own
// state-changing control endpoints reject cross-site (and cross-subdomain
// same-site) browser requests via Sec-Fetch-Site, while letting same-origin,
// user-initiated, and non-browser (header-absent) requests through. The
// tenant check is disabled here to isolate the CSRF behaviour.
func TestCSRF_FetchMetadataOnMutatingEndpoints(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{})
	t.Cleanup(func() { tunnelManager = nil })

	mux := http.NewServeMux()
	registerAPIRoutes(mux, "")

	// disable on an idle manager returns 200 when the request is allowed,
	// so it cleanly distinguishes "blocked (403)" from "passed the guard".
	const path = "/api/v1/tunnel/disable"

	for _, site := range []string{"cross-site", "same-site"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("Sec-Fetch-Site=%q: got %d, want 403 (cross-origin CSRF must be blocked)", site, rec.Code)
		}
	}

	for _, site := range []string{"same-origin", "none", ""} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden {
			t.Errorf("Sec-Fetch-Site=%q: got 403, want allowed through to handler", site)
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

// TestOpenAPISpec_DeclaresReadOnlyEndpoints: the spec is what the platform's
// discovery hook turns into agent tools, so it publishes only the harmless
// reads. Control operations are deliberately absent (see
// TestOpenAPI_ExposesNoControlOperations in authz_test.go).
func TestOpenAPISpec_DeclaresReadOnlyEndpoints(t *testing.T) {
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
	for _, want := range []string{"/health", "/api/v1/status"} {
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
	// The auth key VALUE must never appear anywhere in the response. The
	// runtime-config view carries an "authKeyConfigured" boolean (a status
	// indicator, not the secret) — so the guard targets the secret value and
	// genuinely secret-carrying tokens, not the bare "authKey" substring.
	if strings.Contains(rec.Body.String(), "tskey-SECRET-must-not-leak") {
		t.Errorf("SECURITY: /api/v1/status leaked the auth key:\n%s", rec.Body.String())
	}
	for _, forbidden := range []string{"TS_AUTHKEY", "auth_key", "tskey-", `"tsAuthKey"`} {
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

// CHAT-t5d1u.6 runtime-config: POST /api/v1/tunnel/config persists a partial
// config, refreshes the Manager, and returns the secret-free view. The auth
// key is accepted but NEVER echoed back.
func TestTunnelConfig_PostPersistsAndRefreshes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("TS_AUTHKEY", "")
	t.Setenv("MOSES_EDGE_URL", "")
	t.Setenv("TS_HOSTNAME", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")

	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	body := `{"tsAuthKey":"tskey-POST-canary","edgeURL":"http://edge.local","hostname":"desk-1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST config: expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	// The auth key must NEVER be echoed.
	if strings.Contains(rec.Body.String(), "tskey-POST-canary") {
		t.Fatalf("SECURITY: POST /config echoed the auth key: %s", rec.Body.String())
	}
	for _, forbidden := range []string{"tsAuthKey", "TS_AUTHKEY"} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Errorf("SECURITY: POST /config body contains forbidden token %q", forbidden)
		}
	}

	// The view must report the connector as configured now.
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse config response: %v", err)
	}
	if !resp.Config.AuthKeyConfigured || !resp.Config.EdgeURLConfigured {
		t.Errorf("after POST: connector should be configured, got %+v", resp.Config)
	}
	if resp.Config.EdgeURL != "http://edge.local" || resp.Config.Hostname != "desk-1" {
		t.Errorf("after POST: non-secret values not reflected, got %+v", resp.Config)
	}

	// The Manager must have been refreshed so a subsequent Enable would see
	// the new wiring.
	if !tunnelManager.Configured() {
		t.Error("after POST /config the Manager should be Configured()")
	}

	// And the file on disk must hold the auth key (it is the connector's
	// private state on its own PVC).
	rc, err := tunnel.LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if rc.TSAuthKey == nil || *rc.TSAuthKey != "tskey-POST-canary" {
		t.Errorf("persisted file should hold the auth key, got %v", rc.TSAuthKey)
	}
}

// TestTunnelConfig_PostMergesPartialUpdate: a second POST that only sets the
// hostname must not wipe the previously-saved auth key / edge URL.
func TestTunnelConfig_PostMergesPartialUpdate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("TS_AUTHKEY", "")
	t.Setenv("MOSES_EDGE_URL", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	// First POST: full config.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"tsAuthKey":"tskey-merge","edgeURL":"http://edge.local"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first POST: got %d", rec.Code)
	}

	// Second POST: ONLY the hostname.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"hostname":"desk-renamed"}`))
	rec = httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second POST: got %d body=%q", rec.Code, rec.Body.String())
	}

	rc, err := tunnel.LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if rc.TSAuthKey == nil || *rc.TSAuthKey != "tskey-merge" {
		t.Errorf("merge: auth key should survive a hostname-only POST, got %v", rc.TSAuthKey)
	}
	if rc.EdgeURL == nil || *rc.EdgeURL != "http://edge.local" {
		t.Errorf("merge: edge URL should survive a hostname-only POST, got %v", rc.EdgeURL)
	}
	if rc.Hostname == nil || *rc.Hostname != "desk-renamed" {
		t.Errorf("merge: hostname should be updated, got %v", rc.Hostname)
	}
}

// TestTunnelConfig_PostRejectsBadEdgeURL: a non-absolute edgeURL is a 400.
func TestTunnelConfig_PostRejectsBadEdgeURL(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"edgeURL":"not-a-url"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad edgeURL: expected 400, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "E_TUNNEL_ERROR") {
		t.Errorf("expected E_TUNNEL_ERROR, got %q", rec.Body.String())
	}
}

// TestTunnelConfig_PostRejectsBadJSON: a malformed body is a 400.
func TestTunnelConfig_PostRejectsBadJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{not json`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: expected 400, got %d", rec.Code)
	}
}

// TestTunnelConfig_Get: GET /api/v1/tunnel/config reports the secret-free
// view and NEVER the auth key.
func TestTunnelConfig_Get(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{
		AuthKey:  "tskey-GET-canary",
		EdgeURL:  "http://edge.local",
		Hostname: "desk-1",
	})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/config", nil)
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET config: expected 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "tskey-GET-canary") {
		t.Fatalf("SECURITY: GET /config leaked the auth key: %s", rec.Body.String())
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse GET config: %v", err)
	}
	if !resp.Config.AuthKeyConfigured || !resp.Config.EdgeURLConfigured {
		t.Errorf("GET config: expected configured, got %+v", resp.Config)
	}
	if resp.Config.EdgeURL != "http://edge.local" {
		t.Errorf("GET config: edgeURL not reported, got %q", resp.Config.EdgeURL)
	}
}

// TestTunnelConfig_RejectsPUT: an unsupported method is 405.
func TestTunnelConfig_RejectsPUT(t *testing.T) {
	tunnelManager = tunnel.NewManager(tunnel.Config{})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPut, "/api/v1/tunnel/config", nil)
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT config: expected 405, got %d", rec.Code)
	}
}

// TestTunnelConfig_PostTenantMismatch403: the config POST honours the tenant
// cross-check before it persists anything.
func TestTunnelConfig_PostTenantMismatch403(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_TENANT_ID", "self-tenant")
	t.Setenv("MOSES_DEPLOYED", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"edgeURL":"http://edge.local"}`))
	req.Header.Set("X-Moses-Tenant-ID", "different-tenant")
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("config POST with tenant mismatch: expected 403, got %d", rec.Code)
	}
	// Nothing must have been persisted.
	if _, err := os.Stat(filepath.Join(dir, "runtime-config.json")); !os.IsNotExist(err) {
		t.Errorf("a 403'd POST must not persist a config file (stat err=%v)", err)
	}
}

// TestTunnelConfig_PersistedEnableResume: a persisted runtime config with
// enabled=true means a fresh ResolveConfig reports the enable intent — the
// boot probe resumes the tunnel a human already consented to.
func TestTunnelConfig_PersistedEnableResume(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("TS_AUTHKEY", "env-key")
	t.Setenv("MOSES_EDGE_URL", "http://env-edge")
	t.Setenv("MOSES_TUNNEL_AUTOSTART", "") // autostart OFF on purpose

	// Simulate a prior user-consented enable: persistEnableIntent writes
	// enabled=true into the runtime-config file.
	persistEnableIntent(true)

	cfg, rc, err := tunnel.ResolveConfig()
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	// The boot probe condition: autostart OR persisted enable intent.
	wantResume := tunnel.AutoStartRequested() || tunnel.PersistedEnableIntent(rc)
	if !wantResume {
		t.Error("a persisted enabled=true must trigger a boot resume even with autostart off")
	}
	if cfg.AuthKey != "env-key" || cfg.EdgeURL != "http://env-edge" {
		t.Errorf("resolved config should still carry the env wiring, got %+v", cfg)
	}

	// A subsequent disable persists enabled=false → no resume.
	persistEnableIntent(false)
	_, rc, err = tunnel.ResolveConfig()
	if err != nil {
		t.Fatalf("ResolveConfig after disable: %v", err)
	}
	if tunnel.PersistedEnableIntent(rc) {
		t.Error("after persistEnableIntent(false) the resume intent must be cleared")
	}
}

// CHAT-8qiu0: the /api/v1/tunnel/config endpoint mounts under MOSES_BASE_PATH.
func TestRoutes_TunnelConfigUnderBasePath(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{})
	t.Cleanup(func() { tunnelManager = nil })

	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	req := httptest.NewRequest(http.MethodGet, "/apps/t/x/api/v1/tunnel/config", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Errorf("GET /apps/t/x/api/v1/tunnel/config: route not registered (404)")
	}
}

// ─── Feature A: exposure-scope config ────────────────────────────────────

// TestTunnelConfig_PostScopeAndAppPath: a POST that sets exposureScope=app +
// a valid appPathPrefix persists and is reflected in the secret-free view.
func TestTunnelConfig_PostScopeAndAppPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("TS_AUTHKEY", "")
	t.Setenv("MOSES_EDGE_URL", "")
	t.Setenv("MOSES_TUNNEL_SCOPE", "")
	t.Setenv("MOSES_TUNNEL_APP_PATH", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	body := `{"exposureScope":"app","appPathPrefix":"/apps/acme/notes"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST scope config: expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse config response: %v", err)
	}
	if resp.Config.ExposureScope != tunnel.ScopeApp {
		t.Errorf("scope: got %q want app", resp.Config.ExposureScope)
	}
	if resp.Config.AppPathPrefix != "/apps/acme/notes/" {
		t.Errorf("app path: got %q want /apps/acme/notes/", resp.Config.AppPathPrefix)
	}
}

// TestTunnelConfig_PostRejectsBadScope: an unrecognised exposureScope is a 400
// — a typo must not silently coerce to whole-platform exposure.
func TestTunnelConfig_PostRejectsBadScope(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"exposureScope":"everything"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad scope: expected 400, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// TestTunnelConfig_PostRejectsAppScopeWithoutPrefix: exposureScope=app with no
// appPathPrefix is a 400 — "app" scope must never fall through to whole-platform.
func TestTunnelConfig_PostRejectsAppScopeWithoutPrefix(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_TUNNEL_SCOPE", "")
	t.Setenv("MOSES_TUNNEL_APP_PATH", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"exposureScope":"app"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("app scope without prefix: expected 400, got %d body=%q", rec.Code, rec.Body.String())
	}
	// Nothing must have been persisted.
	if _, err := os.Stat(filepath.Join(dir, "runtime-config.json")); !os.IsNotExist(err) {
		t.Errorf("a rejected POST must not persist a config file (stat err=%v)", err)
	}
}

// TestTunnelConfig_PostRejectsNonAppsPathPrefix: an appPathPrefix that is not
// an /apps/ path is rejected when scope=app.
func TestTunnelConfig_PostRejectsNonAppsPathPrefix(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_TUNNEL_SCOPE", "")
	t.Setenv("MOSES_TUNNEL_APP_PATH", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"exposureScope":"app","appPathPrefix":"/admin/foo"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("non-/apps prefix: expected 400, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// TestTunnelConfig_GetCarriesScopeView: GET reports the default platform scope.
func TestTunnelConfig_GetCarriesScopeView(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	t.Setenv("MOSES_TUNNEL_SCOPE", "")
	tunnelManager = tunnel.NewManager(tunnel.Config{
		AuthKey: "k", EdgeURL: "http://edge.local", ExposureScope: tunnel.ScopePlatform,
	})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/config", nil)
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config: expected 200, got %d", rec.Code)
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse GET config: %v", err)
	}
	if resp.Config.ExposureScope != tunnel.ScopePlatform {
		t.Errorf("GET config scope: got %q want platform", resp.Config.ExposureScope)
	}
}

// ─── Access mode: funnel (public) vs tailnet (private) ───────────────────

// TestTunnelConfig_PostAccessMode: a POST that sets accessMode=tailnet
// persists and is reflected in the secret-free view.
func TestTunnelConfig_PostAccessMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("TS_AUTHKEY", "")
	t.Setenv("MOSES_EDGE_URL", "")
	t.Setenv("MOSES_TUNNEL_ACCESS_MODE", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"accessMode":"tailnet"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST accessMode: expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse config response: %v", err)
	}
	if resp.Config.AccessMode != tunnel.AccessTailnet {
		t.Errorf("access mode: got %q want tailnet", resp.Config.AccessMode)
	}
	// The Manager must have been refreshed so a subsequent Enable sees it.
	if tunnelManager.EffectiveConfig().AccessMode != tunnel.AccessTailnet {
		t.Errorf("Manager not refreshed with the new access mode")
	}
	// And the file on disk must hold it.
	rc, err := tunnel.LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if rc.AccessMode == nil || *rc.AccessMode != "tailnet" {
		t.Errorf("persisted file should hold the access mode, got %v", rc.AccessMode)
	}
}

// TestTunnelConfig_PostRejectsBadAccessMode: an unrecognised accessMode is a
// 400 — a typo must not silently coerce to public-Funnel exposure.
func TestTunnelConfig_PostRejectsBadAccessMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"accessMode":"public-ish"}`))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad accessMode: expected 400, got %d body=%q", rec.Code, rec.Body.String())
	}
	// Nothing must have been persisted.
	if _, err := os.Stat(filepath.Join(dir, "runtime-config.json")); !os.IsNotExist(err) {
		t.Errorf("a rejected POST must not persist a config file (stat err=%v)", err)
	}
}

// TestTunnelConfig_GetCarriesAccessModeView: GET reports the default funnel
// access mode when nothing else is set — zero behaviour change.
func TestTunnelConfig_GetCarriesAccessModeView(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	t.Setenv("MOSES_TUNNEL_ACCESS_MODE", "")
	tunnelManager = tunnel.NewManager(tunnel.Config{
		AuthKey: "k", EdgeURL: "http://edge.local",
	})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/config", nil)
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config: expected 200, got %d", rec.Code)
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse GET config: %v", err)
	}
	if resp.Config.AccessMode != tunnel.AccessFunnel {
		t.Errorf("GET config access mode: got %q want funnel", resp.Config.AccessMode)
	}
}

// TestTunnelConfig_PostAccessModeAndScopeCompose: a single POST may set both
// the access mode and the exposure scope — they are independent axes.
func TestTunnelConfig_PostAccessModeAndScopeCompose(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_TUNNEL_SCOPE", "")
	t.Setenv("MOSES_TUNNEL_APP_PATH", "")
	t.Setenv("MOSES_TUNNEL_ACCESS_MODE", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	body := `{"accessMode":"tailnet","exposureScope":"app","appPathPrefix":"/apps/acme/notes"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST access+scope: expected 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	var resp struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse config response: %v", err)
	}
	if resp.Config.AccessMode != tunnel.AccessTailnet {
		t.Errorf("access mode: got %q want tailnet", resp.Config.AccessMode)
	}
	if resp.Config.ExposureScope != tunnel.ScopeApp {
		t.Errorf("exposure scope: got %q want app", resp.Config.ExposureScope)
	}
	if resp.Config.AppPathPrefix != "/apps/acme/notes/" {
		t.Errorf("app path prefix: got %q", resp.Config.AppPathPrefix)
	}
}

// TestStatus_IncludesAccessModeInConfigView: GET /api/v1/status carries the
// resolved access mode in its config view.
func TestStatus_IncludesAccessModeInConfigView(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	t.Setenv("MOSES_TUNNEL_ACCESS_MODE", "")
	tunnelManager = tunnel.NewManager(tunnel.Config{
		AuthKey: "k", EdgeURL: "http://edge.local", AccessMode: tunnel.AccessTailnet,
	})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	handleStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: expected 200, got %d", rec.Code)
	}
	var body struct {
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse status body: %v", err)
	}
	if body.Config.AccessMode != tunnel.AccessTailnet {
		t.Errorf("status config.accessMode: got %q want tailnet", body.Config.AccessMode)
	}
}

// ─── Feature C: edge auto-detect + interactive auth endpoints ─────────────

// TestEdgeDetect_PrefersEnv: when MOSES_EDGE_URL is injected the edge-detect
// endpoint returns it with source "env" and runs no network probe.
func TestEdgeDetect_PrefersEnv(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	t.Setenv("MOSES_EDGE_URL", "http://moses-gateway.moses.svc.cluster.local")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/edge-detect", nil)
	rec := httptest.NewRecorder()
	handleEdgeDetect(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("edge-detect: expected 200, got %d", rec.Code)
	}
	var resp struct {
		Detected bool   `json:"detected"`
		Source   string `json:"source"`
		EdgeURL  string `json:"edgeURL"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse edge-detect: %v", err)
	}
	if !resp.Detected || resp.Source != "env" {
		t.Errorf("edge-detect with env set: got %+v want detected/env", resp)
	}
	if resp.EdgeURL != "http://moses-gateway.moses.svc.cluster.local" {
		t.Errorf("edge-detect edgeURL: got %q", resp.EdgeURL)
	}
}

// TestEdgeDetect_RejectsPOST: edge-detect is GET-only.
func TestEdgeDetect_RejectsPOST(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/edge-detect", nil)
	rec := httptest.NewRecorder()
	handleEdgeDetect(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST edge-detect: expected 405, got %d", rec.Code)
	}
}

// TestAuthStatus_NoLoginInProgress: GET /auth/status with no interactive
// login active returns a zero auth state.
func TestAuthStatus_NoLoginInProgress(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{EdgeURL: "http://edge.local"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/auth/status", nil)
	rec := httptest.NewRecorder()
	handleAuthStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth/status: expected 200, got %d", rec.Code)
	}
	var resp struct {
		Auth tunnel.AuthState `json:"auth"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse auth/status: %v", err)
	}
	if resp.Auth.InProgress || resp.Auth.Authenticated {
		t.Errorf("no login in progress: want zero AuthState, got %+v", resp.Auth)
	}
}

// TestAuthStatus_RejectsPOST: auth/status is GET-only.
func TestAuthStatus_RejectsPOST(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/auth/status", nil)
	rec := httptest.NewRecorder()
	handleAuthStatus(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST auth/status: expected 405, got %d", rec.Code)
	}
}

// TestAuthStart_RejectsGET: auth/start is POST-only.
func TestAuthStart_RejectsGET(t *testing.T) {
	tunnelManager = tunnel.NewManager(tunnel.Config{EdgeURL: "http://edge.local"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/auth/start", nil)
	rec := httptest.NewRecorder()
	handleAuthStart(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET auth/start: expected 405, got %d", rec.Code)
	}
}

// TestAuthStart_TenantMismatch403: auth/start honours the tenant cross-check.
func TestAuthStart_TenantMismatch403(t *testing.T) {
	t.Setenv("MOSES_TENANT_ID", "self-tenant")
	t.Setenv("MOSES_DEPLOYED", "")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	tunnelManager = tunnel.NewManager(tunnel.Config{EdgeURL: "http://edge.local"})
	t.Cleanup(func() { tunnelManager = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/auth/start", nil)
	req.Header.Set("X-Moses-Tenant-ID", "different-tenant")
	rec := httptest.NewRecorder()
	handleAuthStart(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("auth/start tenant mismatch: expected 403, got %d", rec.Code)
	}
}

// TestRoutes_NewEndpointsUnderBasePath: the edge-detect + auth endpoints mount
// under MOSES_BASE_PATH alongside the existing control endpoints.
func TestRoutes_NewEndpointsUnderBasePath(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{EdgeURL: "http://edge.local"})
	t.Cleanup(func() { tunnelManager = nil })

	mux := http.NewServeMux()
	registerAPIRoutes(mux, "/apps/t/x")
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/apps/t/x/api/v1/tunnel/edge-detect"},
		{http.MethodGet, "/apps/t/x/api/v1/tunnel/auth/status"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Errorf("%s %s: route not registered (404)", tc.method, tc.path)
		}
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

// ─── Second address for apps (1.2.0) ─────────────────────────────────────

// The second address is off unless a person switches it on, and the status
// reports that without any key.
func TestStatus_AppsNodeOffByDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir, AuthKey: "tskey-fake-DO-NOT-LOG", Hostname: "n1"})
	t.Cleanup(func() { tunnelManager = nil })

	rec := httptest.NewRecorder()
	handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	var resp struct {
		Tunnel tunnel.State             `json:"tunnel"`
		Config tunnel.RuntimeConfigView `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Tunnel.Apps.Enabled || resp.Tunnel.Apps.Phase != tunnel.AppsOff || resp.Config.AppsNode {
		t.Errorf("second address must default to off: %+v / %+v", resp.Tunnel.Apps, resp.Config)
	}
	if resp.Config.AppsHostname != "n1-apps" || resp.Tunnel.Apps.Hostname != "n1-apps" {
		t.Errorf("default name: %q / %q", resp.Config.AppsHostname, resp.Tunnel.Apps.Hostname)
	}
	if strings.Contains(rec.Body.String(), "tskey-") {
		t.Errorf("status leaks the auth key: %s", rec.Body.String())
	}
}

func TestTunnelConfig_PostAppsNodePersists(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })

	rec := httptest.NewRecorder()
	handleTunnelConfig(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
		strings.NewReader(`{"appsNode":true,"appsHostname":"My-Apps"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", rec.Code, rec.Body.String())
	}
	if c := tunnelManager.EffectiveConfig(); !c.AppsNode || c.AppsHostname != "my-apps" {
		t.Errorf("Manager not refreshed: %+v", c)
	}
	rc, err := tunnel.LoadRuntimeConfig(dir)
	if err != nil || rc.AppsNode == nil || !*rc.AppsNode {
		t.Errorf("not persisted: %+v %v", rc, err)
	}
}

func TestTunnelConfig_PostRejectsBadAppsHostname(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TS_STATE_DIR", dir)
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir})
	t.Cleanup(func() { tunnelManager = nil })
	for _, bad := range []string{"a.b", "-x", "x-", "has space", "UPPER_case", strings.Repeat("a", 64)} {
		rec := httptest.NewRecorder()
		handleTunnelConfig(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config",
			strings.NewReader(`{"appsHostname":"`+bad+`"}`)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("appsHostname %q: %d, want 400", bad, rec.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "runtime-config.json")); !os.IsNotExist(err) {
		t.Errorf("a rejected POST must not persist anything (%v)", err)
	}
}

// The second node has no route of its own in the control server.
func TestRoutes_NoAppsNodeControlRoute(t *testing.T) {
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "")
	for _, p := range []string{"/api/v1/apps-node", "/api/v1/tunnel/apps", "/api/v1/tunnel/apps/enable"} {
		if _, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, p, nil)); pattern != "" {
			t.Errorf("unexpected control route %q (pattern %q)", p, pattern)
		}
	}
}
