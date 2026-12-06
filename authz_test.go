package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moses-platform/moses-tunnel/internal/config"
	"github.com/moses-platform/moses-tunnel/internal/tunnel"
)

// operatorRoute is one control-plane route and whether it is operator-only
// (state-changing, or hands out the one-time Tailscale login URL).
type operatorRoute struct {
	method, path string
}

// operatorRoutes are the routes a person operates from the panel. None of them
// may be reachable by an agent (App Tools call) or by an anonymous caller.
var operatorRoutes = []operatorRoute{
	{http.MethodPost, "/api/v1/tunnel/enable"},
	{http.MethodPost, "/api/v1/tunnel/disable"},
	{http.MethodPost, "/api/v1/tunnel/config"},
	{http.MethodPost, "/api/v1/tunnel/auth/start"},
	{http.MethodGet, "/api/v1/tunnel/auth/status"},
	{http.MethodGet, "/api/v1/tunnel/edge-detect"},
}

// stubFunneler keeps these tests off the network: it never joins a tailnet.
type stubFunneler struct{}

func (stubFunneler) Start(context.Context, tunnel.Config) (string, string, net.Listener, error) {
	return "", "", nil, context.Canceled
}
func (stubFunneler) Close() error { return nil }

// useStubManager installs an offline Manager and a temp state dir.
func useStubManager(t *testing.T) {
	t.Helper()
	t.Setenv("TS_STATE_DIR", t.TempDir())
	t.Setenv("MOSES_EDGE_URL", "http://edge.invalid") // short-circuits edge-detect's network probe
	tunnelManager = tunnel.NewManager(tunnel.Config{}).WithFunneler(func() tunnel.Funneler { return stubFunneler{} })
	t.Cleanup(func() { tunnelManager = nil })
}

func serveControl(t *testing.T, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	registerAPIRoutes(mux, "")
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// The platform's workspace-tool proxy marks every agent/MCP call with these
// headers (the app gateway strips them from browser traffic). An agent must
// never be able to open, close or reconfigure remote access, nor read the
// Tailscale login URL, even if an operation were listed in the OpenAPI spec.
func TestOperatorRoutes_RefuseAgentCalls(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	useStubManager(t)

	markers := []string{
		"X-Moses-MCP-Source", "X-Moses-Tool-ID", "X-Moses-API-Key-ID",
		"X-Moses-Gateway-Auth", "X-Moses-Roles",
	}
	for _, rt := range operatorRoutes {
		for _, m := range markers {
			rec := serveControl(t, rt.method, rt.path, map[string]string{m: "x"})
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s with %s: expected 403, got %d (%s)", rt.method, rt.path, m, rec.Code, rec.Body.String())
				continue
			}
			if !strings.Contains(rec.Body.String(), "agent_forbidden") {
				t.Errorf("%s %s with %s: expected agent_forbidden code, got %s", rt.method, rt.path, m, rec.Body.String())
			}
		}
	}
}

// On a deployed pod the app gateway delivers X-Moses-User-ID and
// X-Moses-Tenant-ID on every authenticated request. An operator route with no
// (or "none") identity is anonymous or came around the gateway: refuse.
func TestOperatorRoutes_DeployedRequireGatewayIdentity(t *testing.T) {
	t.Setenv("MOSES_DEPLOYED", "1")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	t.Setenv("MOSES_TUNNEL_OPERATOR_ROLE", "") // explicit opt-out: identity checks only
	useStubManager(t)
	self := config.SelfTenantID()
	user := "11111111-1111-4111-8111-111111111111"

	for _, rt := range operatorRoutes {
		for name, hdr := range map[string]map[string]string{
			"no headers":      {},
			"user none":       {"X-Moses-User-ID": "none", "X-Moses-Tenant-ID": self},
			"user not a uuid": {"X-Moses-User-ID": "admin", "X-Moses-Tenant-ID": self},
			"no tenant":       {"X-Moses-User-ID": user},
		} {
			rec := serveControl(t, rt.method, rt.path, hdr)
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s %s (%s): expected 401/403, got %d", rt.method, rt.path, name, rec.Code)
			}
		}
		ok := serveControl(t, rt.method, rt.path, map[string]string{"X-Moses-User-ID": user, "X-Moses-Tenant-ID": self})
		if ok.Code == http.StatusUnauthorized || ok.Code == http.StatusForbidden {
			t.Errorf("%s %s with gateway identity: guard refused a valid viewer (%d %s)", rt.method, rt.path, ok.Code, ok.Body.String())
		}
	}
}

// A role requirement is opt-in and exact.
func TestOperatorRoutes_OptionalRoleRequirement(t *testing.T) {
	t.Setenv("MOSES_DEPLOYED", "1")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	t.Setenv("MOSES_TUNNEL_OPERATOR_ROLE", "operator")
	useStubManager(t)
	self := config.SelfTenantID()
	base := map[string]string{"X-Moses-User-ID": "11111111-1111-4111-8111-111111111111", "X-Moses-Tenant-ID": self}

	rec := serveControl(t, http.MethodPost, "/api/v1/tunnel/disable", base)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no role: expected 403, got %d", rec.Code)
	}
	withRole := map[string]string{"X-Moses-App-Role": "operator"}
	for k, v := range base {
		withRole[k] = v
	}
	rec = serveControl(t, http.MethodPost, "/api/v1/tunnel/disable", withRole)
	if rec.Code != http.StatusOK {
		t.Errorf("role operator: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// Read-only status stays available to agents (it carries no secret and no
// login URL) — only operator routes are closed to them.
func TestStatus_StillReadableThroughAppTools(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	rec := serveControl(t, http.MethodGet, "/api/v1/status", map[string]string{"X-Moses-MCP-Source": "moses-manager"})
	if rec.Code != http.StatusOK {
		t.Errorf("GET status via App Tools: expected 200, got %d", rec.Code)
	}
}

// App Tools: every operation in the OpenAPI spec becomes an MCP tool an agent
// can call. The spec must therefore list ONLY harmless reads.
func TestOpenAPI_ExposesNoControlOperations(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(openapiSpec, &spec); err != nil {
		t.Fatalf("openapi.json: %v", err)
	}
	allowed := map[string]bool{"GET /health": true, "GET /api/v1/status": true}
	for p, ops := range spec.Paths {
		for method := range ops {
			if !allowed[strings.ToUpper(method)+" "+p] {
				t.Errorf("openapi.json exposes %s %s as an agent tool; tunnel control must stay panel-only", strings.ToUpper(method), p)
			}
		}
	}
}

// The login URL and runtime config are for the person only: no caching.
func TestControlResponses_NotCacheable(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	handler := withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tunnel/auth/status", nil))
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store on /api/v1/*", got)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options: nosniff")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options: nosniff on /health")
	}
}

// The status JSON is readable by agents: it must never carry the login link.
func TestStatus_NeverContainsAuthURL(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	rec := serveControl(t, http.MethodGet, "/api/v1/status", nil)
	if strings.Contains(strings.ToLower(rec.Body.String()), "authurl") {
		t.Errorf("status JSON mentions authURL: %s", rec.Body.String())
	}
}

const wantRoleReason = "'operator' role"

// Control FAILS CLOSED: on a deployed pod, with the role variable unset, nobody
// operates the tunnel until a tenant admin grants the operator app role.
func TestOperatorRole_DefaultsClosedOnDeployedPod(t *testing.T) {
	t.Setenv("MOSES_DEPLOYED", "1")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	os.Unsetenv("MOSES_TUNNEL_OPERATOR_ROLE")
	useStubManager(t)
	self := config.SelfTenantID()
	viewer := map[string]string{"X-Moses-User-ID": "11111111-1111-4111-8111-111111111111", "X-Moses-Tenant-ID": self, "X-Moses-App-Role": "none"}
	for _, rt := range operatorRoutes {
		rec := serveControl(t, rt.method, rt.path, viewer)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), wantRoleReason) || !strings.Contains(rec.Body.String(), "App Roles") {
			t.Errorf("%s %s without role: %d %s; want 403 naming the operator role and App Roles", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}
	// Read-only status stays visible and tells the panel why controls are off.
	rec := serveControl(t, http.MethodGet, "/api/v1/status", viewer)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"canOperate":false`) || !strings.Contains(rec.Body.String(), `"requiredRole":"operator"`) {
		t.Errorf("status without role: %d %s", rec.Code, rec.Body.String())
	}
	// With the role: allowed (and canOperate true).
	viewer["X-Moses-App-Role"] = "operator"
	if rec := serveControl(t, http.MethodPost, "/api/v1/tunnel/disable", viewer); rec.Code != http.StatusOK {
		t.Errorf("with role: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveControl(t, http.MethodGet, "/api/v1/status", viewer); !strings.Contains(rec.Body.String(), `"canOperate":true`) {
		t.Errorf("status with role: %s", rec.Body.String())
	}
}

// An explicit empty value is the (not recommended) opt-out.
func TestOperatorRole_ExplicitEmptyOpensToTenantMembers(t *testing.T) {
	t.Setenv("MOSES_DEPLOYED", "1")
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "true")
	t.Setenv("MOSES_TUNNEL_OPERATOR_ROLE", "")
	useStubManager(t)
	v := map[string]string{"X-Moses-User-ID": "11111111-1111-4111-8111-111111111111", "X-Moses-Tenant-ID": config.SelfTenantID()}
	if rec := serveControl(t, http.MethodPost, "/api/v1/tunnel/disable", v); rec.Code != http.StatusOK {
		t.Errorf("opt-out: %d", rec.Code)
	}
}

// The panel says plainly why controls are unavailable.
func TestStatic_PanelExplainsMissingOperatorRole(t *testing.T) {
	js, html := readStatic(t, "app.js"), readStatic(t, "index.html")
	if !strings.Contains(js, "canOperate") || !strings.Contains(html, "role-notice") {
		t.Errorf("panel must read status.canOperate and render #role-notice")
	}
	for _, want := range []string{"You can see the tunnel", "' role for this app", "operator", "Access", "App Roles"} {
		if !strings.Contains(js+html, want) {
			t.Errorf("panel text missing %q", want)
		}
	}
}

// ─── Review follow-up 1: the second node's login link ──────────────────────

// loginFunneler is a tailnet-free apps-node funneler that needs a sign-in.
type loginFunneler struct {
	stubFunneler
	url  string
	done chan struct{}
}

func (l *loginFunneler) BeginAuth(context.Context, tunnel.Config) error { return nil }
func (l *loginFunneler) AuthSnapshot(context.Context) tunnel.AuthState {
	select {
	case <-l.done:
		return tunnel.AuthState{Authenticated: true}
	default:
		return tunnel.AuthState{InProgress: true, AuthURL: l.url, BackendState: "NeedsLogin"}
	}
}

type primaryStub struct{ stubFunneler }

func (primaryStub) Start(context.Context, tunnel.Config) (string, string, net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	return "https://p.tailfoo.ts.net", "tailfoo.ts.net", ln, err
}

const canaryLoginURL = "https://login.tailscale.com/a/CANARY-APPS-LOGIN"

// P1-1: with the apps node waiting for sign-in, the login link is on the
// operator-gated auth/status route only: never in status (agent-readable), never
// for an agent-marked call, never in the OpenAPI document.
func TestAppsLoginLink_OnlyOnOperatorRoute(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	t.Setenv("TS_STATE_DIR", t.TempDir())
	lf := &loginFunneler{url: canaryLoginURL, done: make(chan struct{})}
	defer close(lf.done)
	m := tunnel.NewManager(tunnel.Config{EdgeURL: "http://edge.invalid", StateDir: t.TempDir(), Hostname: "p", AppsNode: true}).
		WithFunneler(func() tunnel.Funneler { return primaryStub{} }).
		WithAppsFunneler(func() tunnel.Funneler { return lf }).
		WithApprovalProbe(func(context.Context, string, string) tunnel.ProbeResult { return tunnel.ProbeApproved })
	tunnelManager = m
	t.Cleanup(func() { _ = m.Disable(context.Background()); tunnelManager = nil })
	if err := m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for m.AppsStatus().Phase != tunnel.AppsNeedsLogin && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if m.AppsStatus().Phase != tunnel.AppsNeedsLogin {
		t.Fatalf("apps node never needed login: %+v", m.AppsStatus())
	}

	// Status (what agents read): the phase says "needs sign-in", the link is absent.
	rec := serveControl(t, http.MethodGet, "/api/v1/status", nil)
	if !strings.Contains(rec.Body.String(), `"needs_login"`) {
		t.Errorf("status should say the second address needs sign-in: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "CANARY-APPS-LOGIN") || strings.Contains(rec.Body.String(), "login.tailscale.com") {
		t.Fatalf("status leaks the apps login link: %s", rec.Body.String())
	}
	// The operator route returns it.
	rec = serveControl(t, http.MethodGet, "/api/v1/tunnel/auth/status", nil)
	var resp struct {
		Apps struct {
			AuthURL string `json:"authURL"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Apps.AuthURL != canaryLoginURL {
		t.Errorf("operator route: %d %s", rec.Code, rec.Body.String())
	}
	// A non-operator (agent-marked call; role missing) is refused and gets no link.
	rec = serveControl(t, http.MethodGet, "/api/v1/tunnel/auth/status", map[string]string{"X-Moses-MCP-Source": "x"})
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "CANARY") {
		t.Errorf("agent call: %d %s", rec.Code, rec.Body.String())
	}
	t.Setenv("MOSES_DEPLOYED", "1")
	t.Setenv("MOSES_TUNNEL_OPERATOR_ROLE", "operator")
	rec = serveControl(t, http.MethodGet, "/api/v1/tunnel/auth/status", map[string]string{
		"X-Moses-User-ID": "11111111-1111-4111-8111-111111111111", "X-Moses-Tenant-ID": config.SelfTenantID(),
	})
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "CANARY") {
		t.Errorf("member without the operator role: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOpenAPI_NeverMentionsAnyLoginLink(t *testing.T) {
	if strings.Contains(strings.ToLower(string(openapiSpec)), "authurl") {
		t.Error("openapi.json (agent-visible) must not describe any login-link field")
	}
}

// P3-7: switching the second address on or off is logged with the operator id,
// never with anything else from the request.
func TestAppsToggle_IsLoggedWithOperatorID(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	useStubManager(t)
	var buf strings.Builder
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	post := func(body string, hdr map[string]string) {
		mux := http.NewServeMux()
		registerAPIRoutes(mux, "")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config", strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		mux.ServeHTTP(httptest.NewRecorder(), req)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	post(`{"appsNode":true,"tsAuthKey":"tskey-SECRET-KEY"}`, map[string]string{"X-Moses-User-ID": uid, "X-Cookie-Ish": "leak"})
	post(`{"appsNode":false}`, map[string]string{"X-Moses-User-ID": "not-a-uuid <script>"})
	out := buf.String()
	for _, want := range []string{"switched on by operator " + uid, "switched off by operator unknown"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SECRET", "script", "leak"} {
		if strings.Contains(out, bad) {
			t.Errorf("log leaks %q:\n%s", bad, out)
		}
	}
}

// P3-6: the second node's name may not equal the first's.
func TestTunnelConfig_PostRejectsAppsHostnameEqualToPrimary(t *testing.T) {
	t.Setenv("MOSES_STRICT_TENANT_CHECK", "false")
	for body, want := range map[string]int{
		`{"appsHostname":"Node-One"}`:                 http.StatusBadRequest,
		`{"hostname":"other","appsHostname":"other"}`: http.StatusBadRequest,
		`{"appsHostname":"node-two"}`:                 http.StatusOK,
	} {
		dir := t.TempDir()
		t.Setenv("TS_STATE_DIR", dir)
		t.Setenv("TS_HOSTNAME", "node-one")
		tunnelManager = tunnel.NewManager(tunnel.Config{StateDir: dir, Hostname: "node-one"})
		mux := http.NewServeMux()
		registerAPIRoutes(mux, "")
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/api/v1/tunnel/config", strings.NewReader(body)))
		if r.Code != want {
			t.Errorf("%s: %d, want %d (%s)", body, r.Code, want, r.Body.String())
		}
	}
	tunnelManager = nil
}
