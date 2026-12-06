// moses-tunnel — a Moses-deployed connector app that exposes a desktop Moses
// install for remote access through an embedded Tailscale node.
//
// The connector supports TWO access modes (orthogonal to the exposure scope):
//   - "funnel" (default — unchanged): Tailscale Funnel — reachable from the
//     PUBLIC internet on a stable https://<node>.<tailnet>.ts.net URL.
//   - "tailnet" (private): listens on the TAILNET ONLY — reachable solely by
//     the user's own Tailscale devices, governed by Tailscale ACLs, zero
//     public-internet exposure.
//
// ONE BINARY, THREE JOBS (CHAT-t5d1u.6):
//
//	(a) HTTP control server  — the control-panel UI + /health +
//	    /api/openapi.json + /api/v1/* control endpoints. This is the
//	    fullstack-unified template pattern, unchanged: MOSES_BASE_PATH
//	    routing, withEmbeddingHeaders (CSP/embedding) middleware, the
//	    BLF-J index template, the internal/config tenant contract.
//	(b) Tunnel client        — a Tailscale node embedded via
//	    tailscale.com/tsnet (package internal/tunnel). Joins a tailnet with
//	    TS_AUTHKEY, persists node state under TS_STATE_DIR (a mounted
//	    volume → stable hostname), and opens either a Funnel listener
//	    (funnel mode) or a tailnet-only TLS listener (tailnet mode).
//	(c) Reverse proxy        — inbound traffic is reverse-proxied to
//	    MOSES_EDGE_URL (the in-cluster Gateway / ingress controller). The
//	    inbound Host header is preserved untouched so the platform's CSRF
//	    Origin==Host check holds; WebSockets (/api/v1/ai/ws) carry through.
//
// The control server (a) and the reverse proxy (c) are TWO separate HTTP
// servers on TWO separate listeners: the control server on :PORT (the
// Kubernetes Service / Moses app proxy), the reverse proxy on the tsnet
// listener (:443 — public via Funnel, or tailnet-only). They never share a mux.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/moses-platform/moses-tunnel/internal/config"
	"github.com/moses-platform/moses-tunnel/internal/tunnel"
)

//go:embed static/*
var staticFiles embed.FS

//go:embed api/openapi.json
var openapiSpec []byte

// indexTemplate is parsed once at startup from the embedded static/index.html.
// It renders the Moses browser-logger meta tag using MOSES_CHART_ID,
// MOSES_DEPLOYMENT_ID, and MOSES_API_BASE env vars (BLF-J / CHAT-ry35). When
// the env vars are absent the tag still renders but with empty values, and
// the snippet's readConfig() short-circuits to a no-op.
var indexTemplate *template.Template

// indexContext is the data struct rendered into static/index.html. The
// fields match the data-* attributes on the <meta name="moses-config"> tag.
type indexContext struct {
	ChartID      string
	DeploymentID string
	APIBase      string
}

// tunnelManager is the process-wide tunnel lifecycle owner. It is created in
// main() and shared by the control endpoint handlers. Package-level so the
// handlers (and their tests) reach it without threading it through every
// signature, mirroring the template's package-level startTime pattern.
var tunnelManager *tunnel.Manager

// loadIndexTemplate parses the embedded static/index.html into indexTemplate.
// Idempotent — safe to call from tests.
func loadIndexTemplate() {
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Printf("WARN: failed to create static sub-filesystem: %v", err)
		return
	}
	data, err := fs.ReadFile(staticFS, "index.html")
	if err != nil {
		log.Printf("WARN: failed to read embedded static/index.html: %v", err)
		return
	}
	tmpl, err := template.New("index.html").Parse(string(data))
	if err != nil {
		log.Printf("WARN: failed to parse static/index.html as template; serving raw: %v", err)
		return
	}
	indexTemplate = tmpl
}

// renderIndex renders indexTemplate into w with the given context. Returns
// whether the template was rendered (false → caller should fall back to the
// file server). Extracted for test coverage of the BLF-J substitution.
func renderIndex(w http.ResponseWriter, ctx indexContext) bool {
	if indexTemplate == nil {
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := indexTemplate.Execute(w, ctx); err != nil {
		log.Printf("WARN: failed to render index.html template: %v", err)
	}
	return true
}

func main() {
	// CHAT-pxeo.12: hard fail-fast when MOSES_TENANT_ID is unset on a
	// deployed pod. The contract is symmetrical with the other templates.
	config.Validate()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	// CHAT-pbup: prefer MOSES_BASE_PATH (canonical) over BASE_URL (deprecated
	// alias). Both carry the same value during the N-2 deprecation window.
	baseURL := strings.TrimSuffix(os.Getenv("MOSES_BASE_PATH"), "/")
	if baseURL == "" {
		baseURL = strings.TrimSuffix(os.Getenv("BASE_URL"), "/")
		if baseURL != "" {
			log.Printf("WARN: BASE_URL is deprecated; please set MOSES_BASE_PATH instead. See DEPRECATIONS.md")
		}
	}

	// Build the tunnel manager from the LAYERED config: env values are the
	// deploy-time fallback, the persisted runtime-config file (written by the
	// control panel) overrides them. The TS_AUTHKEY value is read into the
	// Config here and never logged.
	effectiveCfg, persistedRC, cfgErr := tunnel.ResolveConfig()
	if cfgErr != nil {
		// A malformed persisted file should not crash the connector — fall
		// back to the env layer so the panel can still rewrite the config.
		log.Printf("tunnel: WARN failed to load persisted runtime config, using env only: %v", cfgErr)
		effectiveCfg = tunnel.EnvConfig()
		persistedRC = tunnel.RuntimeConfig{}
	}
	log.Printf("tunnel: %s; node name %q", tunnel.DescribeState(effectiveCfg.StateDir), tunnel.EffectiveHostname(effectiveCfg))
	tunnelManager = tunnel.NewManager(effectiveCfg).
		WithEnablePersister(persistEnableIntent)

	// Auto-start the Funnel on boot when EITHER:
	//   - the operator opted in via MOSES_TUNNEL_AUTOSTART, OR
	//   - the persisted runtime config records enabled=true (a human already
	//     consented from the control panel, so a pod restart should resume).
	// The tunnel must also have an edge URL AND a way to authenticate the node:
	// either a pre-set auth key (Configured()) OR a prior interactive login
	// whose node creds are persisted in the state dir. A fresh deploy with no
	// persisted config and autostart off does NOT expose the platform — opt-in
	// is preserved.
	wantAutoStart := tunnel.AutoStartRequested() || tunnel.PersistedEnableIntent(persistedRC)
	// The persisted enable intent implies the node was authenticated once and
	// its creds are on the PVC, so a resume can run even without an auth key —
	// only the edge URL is required for that path.
	canAutoStart := tunnelManager.Configured() ||
		(tunnel.PersistedEnableIntent(persistedRC) && tunnelManager.EdgeConfigured())
	if wantAutoStart && canAutoStart {
		go func() {
			log.Printf("tunnel: auto-start requested (env autostart or persisted enable intent) — bringing the Funnel up")
			// A bounded context: a key-less resume against a node that is NOT
			// actually authenticated would otherwise block on tsnet's Up().
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			if err := tunnelManager.Enable(ctx); err != nil {
				log.Printf("tunnel: auto-start failed: %v", err)
			}
		}()
	}

	mux := http.NewServeMux()

	// Register health / OpenAPI / control routes (see registerAPIRoutes).
	registerAPIRoutes(mux, baseURL)

	// Static files — served at BASE_URL prefix via Go embed.
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatalf("Failed to create static sub-filesystem: %v", err)
	}

	loadIndexTemplate()

	fileServer := http.FileServer(http.FS(staticFS))

	// indexHandler renders index.html through the parsed template (BLF-J),
	// falling back to the file server for every other asset.
	indexHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if renderIndex(w, indexContext{
				ChartID:      os.Getenv("MOSES_CHART_ID"),
				DeploymentID: os.Getenv("MOSES_DEPLOYMENT_ID"),
				APIBase:      os.Getenv("MOSES_API_BASE"),
			}) {
				return
			}
		}
		fileServer.ServeHTTP(w, r)
	}

	if baseURL != "" {
		mux.Handle(baseURL+"/", http.StripPrefix(baseURL, http.HandlerFunc(indexHandler)))
	} else {
		mux.HandleFunc("/", indexHandler)
	}

	srv := &http.Server{
		Addr: ":" + port,
		// No CORS headers: the control panel is served same-origin by this
		// binary, and the platform's WorkspaceToolProxy calls this API
		// in-cluster server-to-server (no browser, no preflight). The platform
		// origin is per-install dynamic, so there is no fixed origin to allow.
		// withEmbeddingHeaders emits the Content-Security-Policy frame-ancestors
		// policy (MOSES_EMBEDDING_FRAMING) on HTML responses; JSON / OpenAPI
		// responses skip it.
		Handler:      withSecurityHeaders(withEmbeddingHeaders(mux)),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown — stop the control server AND tear the tunnel down.
	go func() {
		log.Printf("Control server starting on :%s (BASE_URL=%s)", port, baseURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Tear the Funnel + reverse proxy down before the control server so the
	// public surface closes first. Shutdown (not Disable) leaves the
	// persisted enable intent untouched — a pod restart resumes a tunnel the
	// user had on.
	if err := tunnelManager.Shutdown(ctx); err != nil {
		log.Printf("tunnel: shutdown error: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("Server forced shutdown: %v", err)
	}
	log.Println("Server stopped")
}

// registerAPIRoutes wires the health / OpenAPI / control routes onto mux.
// Single source of truth shared by main() and the tests.
//
// MOSES ROUTING (CHAT-8qiu0). Moses deploys apps at a sub-path; the pod
// receives that path in MOSES_BASE_PATH and the ingress does NOT strip it.
// The platform's workspace-tool proxy calls the app's API *under*
// MOSES_BASE_PATH, so the API is registered ONCE there — baseURL is "" for
// standalone/dev deploys and "/apps/<tenant>/<slug>" for Moses sub-path
// deploys.
//
//   - /health: registered at BOTH /health and {baseURL}/health.
//   - /api/openapi.json: stays canonical — the platform's discovery hook
//     fetches it at the bare path.
//   - /api/v1/* : registered ONCE under baseURL.
func registerAPIRoutes(mux *http.ServeMux, baseURL string) {
	// Health check — canonical for the K8s probe, plus the base-path alias.
	mux.HandleFunc("/health", handleHealth)
	if baseURL != "" {
		mux.HandleFunc(baseURL+"/health", handleHealth)
	}

	// OpenAPI spec — canonical only, the WorkspaceToolProxy discovery hook.
	mux.HandleFunc("/api/openapi.json", handleOpenAPI)

	// Control endpoints — registered ONCE under MOSES_BASE_PATH.
	//   GET  /api/v1/status            — secret-free tunnel snapshot.
	//   GET  /api/v1/tunnel/config     — secret-free runtime-config view.
	//   POST /api/v1/tunnel/config     — persist runtime config (merge).
	//   POST /api/v1/tunnel/enable     — start the Funnel + reverse proxy.
	//   POST /api/v1/tunnel/disable    — stop them.
	//   GET  /api/v1/tunnel/edge-detect — auto-detect the in-cluster edge URL.
	//   POST /api/v1/tunnel/auth/start  — begin interactive Tailscale login.
	//   GET  /api/v1/tunnel/auth/status — poll the interactive-login state.
	mux.HandleFunc(baseURL+"/api/v1/status", handleStatus)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/config", handleTunnelConfig)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/enable", handleTunnelEnable)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/disable", handleTunnelDisable)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/edge-detect", handleEdgeDetect)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/auth/start", handleAuthStart)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/auth/status", handleAuthStatus)
}

// persistEnableIntent is the Manager's enable-persister hook (see
// Manager.WithEnablePersister). It records the user's last on/off intent into
// the persisted runtime-config file so a pod restart can resume a tunnel the
// user had on. A persistence failure is logged, never fatal — the in-memory
// tunnel state is still correct; only the cross-restart resume is affected.
//
// The state directory is taken from the env layer (the file lives inside it);
// the auth key is never touched here.
func persistEnableIntent(enabled bool) {
	stateDir := tunnel.EnvConfig().StateDir
	if _, err := tunnel.SaveRuntimeConfig(stateDir, tunnel.RuntimeConfig{Enabled: &enabled}); err != nil {
		log.Printf("tunnel: WARN failed to persist enable intent (enabled=%v): %v", enabled, err)
	}
}

// mosesContext holds Moses platform headers extracted from the request.
//
// CHAT-pxeo.12: CallerTenantID is the value of X-Moses-Tenant-ID from
// the inbound request — it represents the *caller's* tenant context,
// NOT this app's self-identification. Self tenant comes from the
// MOSES_TENANT_ID env (config.SelfTenantID()).
//
// CHAT-w6gt: tenant UUIDs are kept for internal logic (the 403
// cross-check, audit trails) but omitted from JSON responses.
type mosesContext struct {
	SelfTenantID   string `json:"-"`
	CallerTenantID string `json:"-"`
	UserID         string `json:"user_id"`
	ChartID        string `json:"chart_id"`
	RequestID      string `json:"request_id"`
}

func getMosesContext(r *http.Request) mosesContext {
	return mosesContext{
		SelfTenantID:   config.SelfTenantID(),
		CallerTenantID: r.Header.Get("X-Moses-Tenant-ID"),
		UserID:         r.Header.Get("X-Moses-User-ID"),
		ChartID:        r.Header.Get("X-Moses-Chart-ID"),
		RequestID:      r.Header.Get("X-Moses-Request-ID"),
	}
}

// strictTenantCheckEnabled gates the 403 cross-check. Default true.
func strictTenantCheckEnabled() bool {
	v := strings.TrimSpace(os.Getenv("MOSES_STRICT_TENANT_CHECK"))
	if v == "" {
		return true
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// enforceTenantMatch returns true and writes a 403 when the caller-supplied
// header tenant disagrees with the deploy-pinned self tenant. Body
// intentionally omits UUIDs. Applied to the mutating tunnel endpoints and
// the diagnostic status endpoint.
func enforceTenantMatch(w http.ResponseWriter, r *http.Request) bool {
	if !strictTenantCheckEnabled() {
		return false
	}
	caller := strings.TrimSpace(r.Header.Get("X-Moses-Tenant-ID"))
	if caller == "" || caller == config.SelfTenantID() {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"tenant_mismatch","code":"E_TENANT_MISMATCH"}`))
	return true
}

// rejectCrossSiteCSRF blocks browser-initiated cross-site (and cross-
// subdomain "same-site") state-changing requests using the Sec-Fetch-Site
// fetch-metadata header. This is the CSRF defense for the connector's OWN
// mutating control endpoints — enable / disable / reconfigure flip a
// public-internet exposure switch, so a forged request from another origin
// reaching them matters even though the platform ingress ForwardAuth is the
// primary access gate. Modern browsers send Sec-Fetch-Site on every request
// and forbid scripts from spoofing it, and the connector emits no permissive
// CORS headers, so a page on another origin cannot drive these endpoints.
//
// Allowed: header absent (non-browser server-to-server callers, or older
// browsers — a CSRF attack requires a victim's modern browser, which always
// sends the header), "same-origin", or "none" (user-initiated, e.g. a typed
// URL — not a forgery). Rejected (403): "cross-site" and "same-site".
//
// Rejecting "same-site" is safe because the control panel HTML and this API
// are served by the SAME binary at the SAME origin under one subpath, so a
// legitimate panel call is always "same-origin", never "same-site". If the
// serving model ever split the panel and API across sibling subdomains this
// would need revisiting.
//
// Returns true when it has written the 403 and the caller should stop.
func rejectCrossSiteCSRF(w http.ResponseWriter, r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"cross_site_blocked","code":"E_CROSS_SITE"}`))
	return true
}

// embeddingPolicy is the resolved CSP frame-ancestors policy this server
// emits on HTML responses. Set once at startup from env vars (CHAT-pbup).
type embeddingPolicy struct {
	cspFrameAncestors string
	xFrameOptions     string // "" -> omit header
	reportURI         string
}

var resolvedEmbeddingPolicy = func() embeddingPolicy {
	framing := os.Getenv("MOSES_EMBEDDING_FRAMING")
	if framing == "" {
		framing = "moses-only" // appType default for hybrid
	}
	allowed := os.Getenv("MOSES_EMBEDDING_ALLOWED_ANCESTORS")
	report := os.Getenv("MOSES_EMBEDDING_REPORT_URI")

	switch framing {
	case "public":
		return embeddingPolicy{cspFrameAncestors: "*", reportURI: report}
	case "denied":
		return embeddingPolicy{cspFrameAncestors: "'none'", xFrameOptions: "DENY", reportURI: report}
	default: // moses-only
		if allowed == "" {
			allowed = "'self'"
		}
		return embeddingPolicy{cspFrameAncestors: allowed, reportURI: report}
	}
}()

// withEmbeddingHeaders attaches Content-Security-Policy: frame-ancestors
// (and optionally X-Frame-Options for the strict "denied" case) to responses.
func withEmbeddingHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy := "frame-ancestors " + resolvedEmbeddingPolicy.cspFrameAncestors
		if resolvedEmbeddingPolicy.reportURI != "" {
			policy += "; report-uri " + resolvedEmbeddingPolicy.reportURI
		}
		w.Header().Set("Content-Security-Policy", policy)
		if resolvedEmbeddingPolicy.xFrameOptions != "" {
			w.Header().Set("X-Frame-Options", resolvedEmbeddingPolicy.xFrameOptions)
		}
		next.ServeHTTP(w, r)
	})
}

// appVersion is reported by GET /api/v1/status; keep it equal to the version in
// moses-app.config.json and api/openapi.json.
const appVersion = "1.2.0"

var startTime = time.Now()

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "healthy",
		"service": "moses-tunnel",
	})
}

func handleOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(openapiSpec)
}

// tunnelSnapshot returns the current tunnel state, tolerating a nil manager
// (only possible in a unit test that calls a handler without main() wiring).
func tunnelSnapshot() tunnel.State {
	if tunnelManager == nil {
		return tunnel.State{Provider: tunnel.Provider}
	}
	return tunnelManager.Status()
}

// handleStatus answers GET /api/v1/status with a secret-free snapshot of the
// tunnel — { enabled, running, publicURL, provider, tailnet } — plus the
// secret-free runtime-config view so the panel can render configured /
// not-configured state from a single call. The TS_AUTHKEY is NEVER included
// (neither tunnel.State nor RuntimeConfigView carries a secret field).
func handleStatus(w http.ResponseWriter, r *http.Request) {
	if enforceTenantMatch(w, r) {
		return
	}
	mc := getMosesContext(r)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"app":     "moses-tunnel",
		"version": appVersion,
		"uptime":  time.Since(startTime).Round(time.Second).String(),
		"tunnel":  tunnelSnapshot(),
		"config":  runtimeConfigView(),
		"moses":   mc,
		"viewer":  viewerView(r),
		"env": map[string]string{
			"port":            os.Getenv("PORT"),
			"base_url":        os.Getenv("BASE_URL"),
			"moses_base_path": os.Getenv("MOSES_BASE_PATH"),
		},
	})
}

// writeTunnelResult writes the post-mutation tunnel snapshot as JSON. Shared
// by the enable/disable handlers so the response shape stays identical to the
// "tunnel" object in GET /api/v1/status.
func writeTunnelResult(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"tunnel": tunnelSnapshot(),
	})
}

// handleTunnelEnable answers POST /api/v1/tunnel/enable. It starts the
// Funnel listener + reverse proxy. Idempotent.
//
// AUTHORIZATION: as with every Moses-deployed app, the binding access gate is
// the platform ingress ForwardAuth (VerifyAppAccess) on this app's route;
// enforceTenantMatch below is only defense-in-depth against an explicit
// cross-tenant header. Since this toggle exposes the whole platform, the
// deployment MUST keep this app's route behind that ingress auth.
func handleTunnelEnable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if rejectCrossSiteCSRF(w, r) {
		return
	}
	if requireOperator(w, r) {
		return
	}
	if tunnelManager == nil {
		writeServerError(w, "tunnel manager not initialised")
		return
	}
	if err := tunnelManager.Enable(r.Context()); err != nil {
		// The error never carries the auth key (see internal/tunnel).
		log.Printf("tunnel: enable failed: %v", err)
		if err == tunnel.ErrNotConfigured {
			// Missing TS_AUTHKEY / MOSES_EDGE_URL is a configuration state,
			// not a server fault — 503 so the panel renders "not configured"
			// rather than a generic 500.
			writeTunnelError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if err == tunnel.ErrAuthIncomplete {
			// An interactive login is in flight but not finished — 409 so the
			// panel keeps the "Connect to Tailscale" step pending instead of
			// showing a hard error.
			writeTunnelError(w, http.StatusConflict, err.Error())
			return
		}
		writeServerError(w, err.Error())
		return
	}
	writeTunnelResult(w, http.StatusOK)
}

// handleTunnelDisable answers POST /api/v1/tunnel/disable. It stops the
// Funnel + reverse proxy. Mutating → tenant-checked. Idempotent.
func handleTunnelDisable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if rejectCrossSiteCSRF(w, r) {
		return
	}
	if requireOperator(w, r) {
		return
	}
	if tunnelManager == nil {
		writeServerError(w, "tunnel manager not initialised")
		return
	}
	if err := tunnelManager.Disable(r.Context()); err != nil {
		log.Printf("tunnel: disable failed: %v", err)
		writeServerError(w, err.Error())
		return
	}
	writeTunnelResult(w, http.StatusOK)
}

// tunnelConfigRequest is the JSON body of POST /api/v1/tunnel/config. Every
// field is a pointer so the merge can tell "field absent" (leave as-is) from
// "field set" — saving only updates the fields the caller supplied.
type tunnelConfigRequest struct {
	TSAuthKey     *string `json:"tsAuthKey,omitempty"`
	EdgeURL       *string `json:"edgeURL,omitempty"`
	Hostname      *string `json:"hostname,omitempty"`
	ExposureScope *string `json:"exposureScope,omitempty"`
	AppPathPrefix *string `json:"appPathPrefix,omitempty"`
	AccessMode    *string `json:"accessMode,omitempty"`
	// AppsNode switches the second node (an address for apps) on or off.
	AppsNode *bool `json:"appsNode,omitempty"`
	// AppsHostname optionally names the second node; "" restores the default.
	AppsHostname *string `json:"appsHostname,omitempty"`
}

// runtimeConfigView builds the secret-free runtime-config view from the
// Manager's current effective config. Tolerates a nil manager (only reachable
// in a unit test) by falling back to the resolved layered config.
func runtimeConfigView() tunnel.RuntimeConfigView {
	if tunnelManager == nil {
		cfg, _, err := tunnel.ResolveConfig()
		if err != nil {
			cfg = tunnel.EnvConfig()
		}
		return tunnel.BuildRuntimeConfigView(cfg)
	}
	return tunnel.BuildRuntimeConfigView(tunnelManager.EffectiveConfig())
}

// handleTunnelConfig answers GET and POST /api/v1/tunnel/config.
//
//   - GET reports the secret-free runtime-config view: booleans
//     authKeyConfigured / edgeURLConfigured, the edgeURL, and hostname. The
//     auth key is NEVER returned.
//   - POST persists a partial runtime config (merge — only supplied fields
//     are updated) and refreshes the Manager's effective config so a
//     subsequent enable sees the new wiring. Mutating → tenant-checked.
//
// This is what lets a deployed connector be reconfigured from its control
// panel without a Helm redeploy.
func handleTunnelConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if enforceTenantMatch(w, r) {
			return
		}
		writeConfigResult(w, http.StatusOK)
	case http.MethodPost:
		handleTunnelConfigSave(w, r)
	default:
		writeMethodNotAllowed(w)
	}
}

// handleTunnelConfigSave implements POST /api/v1/tunnel/config.
func handleTunnelConfigSave(w http.ResponseWriter, r *http.Request) {
	if rejectCrossSiteCSRF(w, r) {
		return
	}
	if requireOperator(w, r) {
		return
	}

	var req tunnelConfigRequest
	if r.Body != nil {
		// Cap the body — this is a tiny config payload.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
		if err := dec.Decode(&req); err != nil {
			writeTunnelError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}

	// Validate the edge URL if one was supplied — it must be absolute, or the
	// reverse proxy cannot route. An empty/whitespace string is treated as
	// "not supplied" so a stray "" does not clobber a working edge URL.
	if req.EdgeURL != nil {
		if v := strings.TrimSpace(*req.EdgeURL); v != "" {
			u, err := url.Parse(v)
			if err != nil || u.Scheme == "" || u.Host == "" {
				writeTunnelError(w, http.StatusBadRequest,
					"edgeURL must be an absolute URL including scheme and host, e.g. http://host:port")
				return
			}
			req.EdgeURL = &v
		} else {
			req.EdgeURL = nil
		}
	}
	// Normalise the auth key: trim, and treat empty as "not supplied" so a
	// blank field in the form does not wipe a working key.
	if req.TSAuthKey != nil {
		if v := strings.TrimSpace(*req.TSAuthKey); v != "" {
			req.TSAuthKey = &v
		} else {
			req.TSAuthKey = nil
		}
	}
	// Hostname is optional and MAY be cleared — an explicit "" is honoured.
	if req.Hostname != nil {
		v := strings.TrimSpace(*req.Hostname)
		req.Hostname = &v
	}
	// ExposureScope: normalise to a known scope. An unrecognised value is a
	// 400 rather than a silent coercion — a typo in the scope must not
	// quietly expose the whole platform.
	if req.ExposureScope != nil {
		v := strings.ToLower(strings.TrimSpace(*req.ExposureScope))
		if v != tunnel.ScopePlatform && v != tunnel.ScopeApp {
			writeTunnelError(w, http.StatusBadRequest,
				`exposureScope must be "platform" or "app"`)
			return
		}
		req.ExposureScope = &v
	}
	// AppPathPrefix: normalise; an explicit "" clears it. When the resolved
	// scope is "app" a prefix MUST be present and look like an /apps/ path.
	if req.AppPathPrefix != nil {
		v := tunnel.NormalizeAppPathPrefix(*req.AppPathPrefix)
		req.AppPathPrefix = &v
	}
	// AccessMode: normalise to a known mode. An unrecognised value is a 400
	// rather than a silent coercion — a typo in the access mode must not
	// quietly fall back to public-Funnel exposure when the user meant tailnet.
	if req.AccessMode != nil {
		v := strings.ToLower(strings.TrimSpace(*req.AccessMode))
		if v != tunnel.AccessFunnel && v != tunnel.AccessTailnet {
			writeTunnelError(w, http.StatusBadRequest,
				`accessMode must be "funnel" or "tailnet"`)
			return
		}
		req.AccessMode = &v
	}
	// AppsHostname: one DNS label or empty (restore the default name).
	if req.AppsHostname != nil {
		v := strings.ToLower(strings.TrimSpace(*req.AppsHostname))
		if v != "" && !tunnel.ValidAppsHostname(v) {
			writeTunnelError(w, http.StatusBadRequest,
				"appsHostname must be one name of lower-case letters, digits and hyphens (up to 63 characters)")
			return
		}
		req.AppsHostname = &v
	}

	if tunnelManager == nil {
		writeServerError(w, "tunnel manager not initialised")
		return
	}

	// Cross-field validation: the resolved scope (this patch overlaid on the
	// current effective config) must be enforceable. ScopeApp without a usable
	// app path prefix is rejected so a save can never leave the connector in a
	// state where "app" scope silently falls through to whole-platform.
	// The second node's name must differ from the primary's.
	{
		cur := currentEffectiveConfig()
		if req.Hostname != nil {
			cur.Hostname = *req.Hostname
		}
		apps := strings.ToLower(strings.TrimSpace(cur.AppsHostname))
		if req.AppsHostname != nil {
			apps = *req.AppsHostname
		}
		if apps != "" && apps == strings.ToLower(tunnel.EffectiveHostname(cur)) {
			writeTunnelError(w, http.StatusBadRequest,
				"appsHostname must differ from the first address's node name")
			return
		}
	}

	if err := validateScopeAfterMerge(req); err != "" {
		writeTunnelError(w, http.StatusBadRequest, err)
		return
	}

	// Persist (merge) into the runtime-config file. The state dir is the env
	// layer's — the file lives inside it.
	prevApps := currentEffectiveConfig()
	stateDir := tunnel.EnvConfig().StateDir
	patch := tunnel.RuntimeConfig{
		TSAuthKey:     req.TSAuthKey,
		EdgeURL:       req.EdgeURL,
		Hostname:      req.Hostname,
		ExposureScope: req.ExposureScope,
		AppPathPrefix: req.AppPathPrefix,
		AccessMode:    req.AccessMode,
		AppsNode:      req.AppsNode,
		AppsHostname:  req.AppsHostname,
	}
	merged, err := tunnel.SaveRuntimeConfig(stateDir, patch)
	if err != nil {
		// The error never carries the auth key (it is an os/json error).
		log.Printf("tunnel: config save failed: %v", err)
		writeServerError(w, "failed to persist runtime config")
		return
	}

	// Refresh the Manager's effective config so a subsequent Enable sees the
	// new wiring. Re-resolve through the layering so env still backstops any
	// field the user did not set.
	effective := tunnel.ApplyRuntimeConfig(tunnel.EnvConfig(), merged)
	if req.AppsNode != nil && *req.AppsNode != prevApps.AppsNode {
		log.Printf("tunnel: second address (apps) switched %s by operator %s", onOff(*req.AppsNode), operatorID(r))
	}
	if req.AppsHostname != nil && *req.AppsHostname != strings.ToLower(strings.TrimSpace(prevApps.AppsHostname)) {
		log.Printf("tunnel: second address (apps) node name changed by operator %s", operatorID(r))
	}
	tunnelManager.SetConfig(effective)
	if req.AppsNode != nil || req.AppsHostname != nil {
		// The second node follows the switch live (starts, stops or renames); it
		// never touches the primary.
		tunnelManager.ReconcileAppsNode()
	}

	writeConfigResult(w, http.StatusOK)
}

// validateScopeAfterMerge checks the scope/app-path pair the save would
// produce. It overlays the request's scope+prefix onto the connector's
// current effective config and rejects the combination if the resolved scope
// is "app" without a usable app path prefix — a misconfigured "app" scope must
// never fall through to exposing the whole platform. Returns "" when OK, or a
// human-readable 400 message.
func validateScopeAfterMerge(req tunnelConfigRequest) string {
	// Resolve the scope this save would yield: the request value if present,
	// else the connector's current effective scope.
	cur := tunnel.BuildRuntimeConfigView(currentEffectiveConfig())
	scope := cur.ExposureScope
	if req.ExposureScope != nil {
		scope = tunnel.NormalizeScope(*req.ExposureScope)
	}
	if scope != tunnel.ScopeApp {
		return ""
	}
	// Resolve the app path prefix the save would yield.
	prefix := cur.AppPathPrefix
	if req.AppPathPrefix != nil {
		prefix = *req.AppPathPrefix // already normalised by the caller
	}
	if prefix == "" || prefix == "/" {
		return `exposureScope is "app" but no app path prefix is set — set appPathPrefix to the app's /apps/<tenant>/<slug>/ path`
	}
	if !strings.HasPrefix(prefix, "/apps/") {
		return `appPathPrefix must be an app path of the form /apps/<tenant>/<slug>/`
	}
	return ""
}

// currentEffectiveConfig returns the connector's current effective Config,
// tolerating a nil manager (only reachable in a unit test).
func currentEffectiveConfig() tunnel.Config {
	if tunnelManager == nil {
		cfg, _, err := tunnel.ResolveConfig()
		if err != nil {
			return tunnel.EnvConfig()
		}
		return cfg
	}
	return tunnelManager.EffectiveConfig()
}

// writeConfigResult writes the secret-free runtime-config view as JSON.
func writeConfigResult(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"config": runtimeConfigView(),
		"tunnel": tunnelSnapshot(),
	})
}

// handleEdgeDetect answers GET /api/v1/tunnel/edge-detect. It auto-detects the
// in-cluster Moses edge URL so the guided config UX does not have to ask the
// user for it. Resolution order:
//  1. a platform-injected MOSES_EDGE_URL env value (deploy-time wiring) wins;
//  2. otherwise probe the well-known gateway / ingress service DNS names.
//
// The response is { detected: bool, source: "env"|"probe"|"", edgeURL, label }.
// When detected is false the panel falls back to the Advanced manual field.
func handleEdgeDetect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if requireOperator(w, r) {
		return
	}
	if v, ok := tunnel.EnvEdgeURLConfigured(); ok {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"detected": true,
			"source":   "env",
			"edgeURL":  v,
			"label":    "Platform-injected (MOSES_EDGE_URL)",
		})
		return
	}
	cand, ok := tunnel.DetectEdgeURL(r.Context())
	if !ok {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"detected": false,
			"source":   "",
			"edgeURL":  "",
			"label":    "",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"detected": true,
		"source":   "probe",
		"edgeURL":  cand.URL,
		"label":    cand.Label,
	})
}

// handleAuthStart answers POST /api/v1/tunnel/auth/start. It begins Tailscale's
// INTERACTIVE login: the connector starts a tsnet node with no pre-set auth
// key, and the user opens the returned login URL once to authorize the node in
// their Tailscale account. Mutating → tenant-checked.
func handleAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if rejectCrossSiteCSRF(w, r) {
		return
	}
	if requireOperator(w, r) {
		return
	}
	if tunnelManager == nil {
		writeServerError(w, "tunnel manager not initialised")
		return
	}
	if err := tunnelManager.BeginInteractiveAuth(r.Context()); err != nil {
		// The error never carries a secret (no auth key is used on this path).
		log.Printf("tunnel: interactive auth start failed: %v", err)
		if err == tunnel.ErrInteractiveAuthUnsupported {
			writeTunnelError(w, http.StatusNotImplemented, err.Error())
			return
		}
		writeServerError(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"auth": tunnelManager.AuthSnapshot(r.Context()),
	})
}

// handleAuthStatus answers GET /api/v1/tunnel/auth/status. It reports the
// in-progress interactive-login state — the login URL and whether the node is
// authenticated yet — so the panel can poll until the user finishes the
// browser authorization. The login URL is NOT a secret.
func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if requireOperator(w, r) {
		return
	}
	var auth tunnel.AuthState
	if tunnelManager != nil {
		auth = tunnelManager.AuthSnapshot(r.Context())
	}
	// The second node's login link lives ONLY here (operator-gated above), never
	// in /api/v1/status, which agents can read.
	apps := map[string]string{}
	if tunnelManager != nil {
		if u := tunnelManager.AppsAuthURL(); u != "" {
			apps["authURL"] = u
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"auth": auth,
		"apps": apps,
	})
}

// writeJSON is a tiny shared JSON-response helper.
func writeJSON(w http.ResponseWriter, code int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusMethodNotAllowed)
	_, _ = w.Write([]byte(`{"error":"method_not_allowed","code":"E_METHOD_NOT_ALLOWED"}`))
}

func writeServerError(w http.ResponseWriter, msg string) {
	writeTunnelError(w, http.StatusInternalServerError, msg)
}

// writeTunnelError writes a structured tunnel error with an explicit status.
func writeTunnelError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":  "tunnel_error",
		"code":   "E_TUNNEL_ERROR",
		"detail": msg,
	})
}

// viewerView tells the panel whether this viewer may operate the tunnel and why
// not, so it can show controls disabled with a plain reason (status stays readable).
func viewerView(r *http.Request) map[string]interface{} {
	_, _, msg, ok := operatorRefusal(r)
	v := map[string]interface{}{"canOperate": ok, "requiredRole": operatorRole()}
	if !ok {
		v["reason"] = msg
	}
	return v
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// operatorID is the gateway-delivered user id of the caller as far as the app
// knows it (a UUID, validated like the operator check does), else "unknown".
// It never returns any other header content.
func operatorID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get("X-Moses-User-ID")); uuidPattern.MatchString(id) {
		return id
	}
	return "unknown"
}
