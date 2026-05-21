// moses-tunnel — a Moses-deployed connector app that exposes a desktop Moses
// install to the public internet via a Tailscale Funnel reverse tunnel.
//
// ONE BINARY, THREE JOBS (CHAT-t5d1u.6):
//
//	(a) HTTP control server  — the control-panel UI + /health +
//	    /api/openapi.json + /api/v1/* control endpoints. This is the
//	    fullstack-unified template pattern, unchanged: MOSES_BASE_PATH
//	    routing, withMosesHeaders / withEmbeddingHeaders middleware, the
//	    BLF-J index template, the internal/config tenant contract.
//	(b) Tunnel client        — a Tailscale Funnel node embedded via
//	    tailscale.com/tsnet (package internal/tunnel). Joins a tailnet with
//	    TS_AUTHKEY, persists node state under TS_STATE_DIR (a mounted
//	    volume → stable public hostname), enables Funnel.
//	(c) Reverse proxy        — inbound Funnel traffic is reverse-proxied to
//	    MOSES_EDGE_URL (the in-cluster Gateway / ingress controller). The
//	    inbound Host header is preserved untouched so the platform's CSRF
//	    Origin==Host check holds; WebSockets (/api/v1/ai/ws) carry through.
//
// The control server (a) and the reverse proxy (c) are TWO separate HTTP
// servers on TWO separate listeners: the control server on :PORT (the
// Kubernetes Service / Moses app proxy), the reverse proxy on the tsnet
// Funnel listener (:443, public internet). They never share a mux.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log"
	"net/http"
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

	// Build the tunnel manager from the environment. The TS_AUTHKEY value is
	// read into the Config here and never logged.
	tunnelManager = tunnel.NewManager(tunnel.ConfigFromEnv())

	// Auto-start the Funnel on boot when the operator opted in
	// (MOSES_TUNNEL_AUTOSTART) AND the tunnel is configured. A fresh deploy
	// with autostart off does NOT expose the platform until a human enables
	// it from the control panel — exposing the whole platform is opt-in.
	if tunnel.AutoStartRequested() && tunnelManager.Configured() {
		go func() {
			log.Printf("tunnel: MOSES_TUNNEL_AUTOSTART set — bringing the Funnel up")
			if err := tunnelManager.Enable(context.Background()); err != nil {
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
		// CHAT-pbup: WithEmbeddingHeaders emits Content-Security-Policy:
		// frame-ancestors per the MOSES_EMBEDDING_FRAMING env var on every
		// HTML response. JSON / OpenAPI responses skip the header.
		Handler:      withMosesHeaders(withEmbeddingHeaders(mux)),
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
	// public surface closes first.
	if err := tunnelManager.Disable(ctx); err != nil {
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
	//   GET  /api/v1/status         — secret-free tunnel snapshot.
	//   POST /api/v1/tunnel/enable  — start the Funnel + reverse proxy.
	//   POST /api/v1/tunnel/disable — stop them (in-memory state).
	mux.HandleFunc(baseURL+"/api/v1/status", handleStatus)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/enable", handleTunnelEnable)
	mux.HandleFunc(baseURL+"/api/v1/tunnel/disable", handleTunnelDisable)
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

// withMosesHeaders adds CORS headers for development convenience.
//
// SECURITY WARNING: This template uses permissive CORS (Allow-Origin: "*") for
// development convenience. For production deployments, restrict this to your
// actual domain(s).
func withMosesHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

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
// tunnel — { enabled, running, publicURL, provider, tailnet }. The TS_AUTHKEY
// is NEVER included (the tunnel.State struct carries no secret field).
func handleStatus(w http.ResponseWriter, r *http.Request) {
	if enforceTenantMatch(w, r) {
		return
	}
	mc := getMosesContext(r)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"app":     "moses-tunnel",
		"version": "1.0.0",
		"uptime":  time.Since(startTime).Round(time.Second).String(),
		"tunnel":  tunnelSnapshot(),
		"moses":   mc,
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
	if enforceTenantMatch(w, r) {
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
	if enforceTenantMatch(w, r) {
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
