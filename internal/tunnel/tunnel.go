// Package tunnel embeds a Tailscale node (via tailscale.com/tsnet) in the same
// process as the connector's HTTP control server and reverse-proxies inbound
// traffic to the in-cluster Moses edge.
//
// One process, three jobs (see README.md):
//   - the HTTP control server + control-panel UI lives in package main;
//   - this package owns the tsnet node + its listener (the remote-access side);
//   - this package also owns the reverse proxy that carries that traffic
//     back to MOSES_EDGE_URL.
//
// ACCESS MODE (two axes, orthogonal to exposure scope). The connector serves
// remote access in one of two modes:
//   - AccessFunnel ("funnel", the default — unchanged behaviour): the node
//     enables Tailscale Funnel and is reachable from the PUBLIC internet on a
//     stable https://<node>.<tailnet>.ts.net URL. Tailscale terminates TLS
//     upstream; the in-process listener yields plain HTTP connections.
//   - AccessTailnet ("tailnet", NEW): the node listens on the TAILNET ONLY —
//     reachable solely by the user's own Tailscale devices, governed by
//     Tailscale ACLs, with ZERO public-internet exposure. The connector
//     terminates HTTPS itself using the node's <node>.<tailnet>.ts.net
//     certificate so Moses's Secure / SameSite=None cookies hold.
//
// OPTIONAL SECOND NODE (1.2.0, appsnode.go): a second tsnet node serving only
// the host-guarded proxy, off unless switched on, started only after the primary
// is up and approved in Moses, and never able to take the primary down.
//
// The access mode and the exposure scope (ScopePlatform vs ScopeApp) are
// INDEPENDENT axes: any of the four combinations is valid and the scoped
// reverse proxy is applied identically in both modes.
//
// CHAT-t5d1u.6. The tsnet node identity (and therefore the stable
// https://<node>.<tailnet>.ts.net hostname / MagicDNS name) is persisted in
// the state directory — that directory MUST be a mounted volume so the
// hostname is stable across pod restarts. See helm/templates/pvc.yaml.
//
// SECURITY: the Tailscale auth key (TS_AUTHKEY) is consumed by tsnet and is
// NEVER logged, never returned in any status payload, and never echoed back
// to a caller. The Manager.Status() snapshot is deliberately secret-free.
package tunnel

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// Provider names the tunnel backend. The connector always rides a Tailscale
// node; the constant keeps the status payload self-describing. The access mode
// (AccessFunnel vs AccessTailnet) is reported separately in State.
const Provider = "tailscale"

// DefaultStateDir is the on-disk location for the tsnet node state when
// TS_STATE_DIR is unset. It MUST be backed by a persistent volume in a
// deployed pod so the public hostname survives restarts.
const DefaultStateDir = "/var/lib/moses-tunnel/tsnet"

// ListenPort is the port the connector's tsnet listener binds. Tailscale
// Funnel only accepts 443, 8443 or 10000; 443 is the conventional choice and
// what the URL renders without an explicit port suffix. The tailnet-only
// (AccessTailnet) listener uses the same port for a consistent URL.
const ListenPort = ":443"

// FunnelPort is the historical name for ListenPort, retained so any external
// reference keeps compiling. Prefer ListenPort.
const FunnelPort = ListenPort

// Config is the immutable wiring for a Manager, resolved once from the
// environment at startup (see ConfigFromEnv).
type Config struct {
	// AuthKey is the Tailscale auth key (TS_AUTHKEY). SECRET — never logged.
	AuthKey string
	// StateDir is the tsnet state directory (TS_STATE_DIR). Persisted volume.
	StateDir string
	// Hostname is the desired tailnet node name; it forms the left-most
	// label of the public URL. Empty lets tsnet pick from the auth key.
	Hostname string
	// EdgeURL is the in-cluster Moses edge (MOSES_EDGE_URL) — the Gateway /
	// ingress-controller service URL that owns the /apps route. Inbound
	// Funnel traffic is reverse-proxied here.
	EdgeURL string
	// ExposureScope selects how much of the platform the tunnel exposes:
	// ScopePlatform (default — the whole platform) or ScopeApp (one app).
	ExposureScope string
	// AppPathPrefix is the /apps/<tenant>/<slug>/ prefix of the single app
	// to expose under ScopeApp. Ignored for ScopePlatform.
	AppPathPrefix string
	// AccessMode selects WHERE the connector is reachable: AccessFunnel
	// (default — the public internet, via Tailscale Funnel) or AccessTailnet
	// (the tailnet only — private, reachable solely by the user's own
	// Tailscale devices). It is orthogonal to ExposureScope.
	AccessMode string
	// AppsNode switches the optional SECOND node (an address for apps) on. Off
	// by default; persisted by the panel in the runtime config (no env var).
	// See appsnode.go.
	AppsNode bool
	// AppsHostname overrides the second node's name; empty means
	// "<primary>-apps".
	AppsHostname string
}

// Funneler abstracts the tsnet node so the Manager can be unit-tested
// without joining a real tailnet. The production implementation
// (tsnetFunneler) wraps *tsnet.Server; tests substitute a fake.
//
// Despite the historical name, Funneler covers BOTH access modes — the
// listener it returns is a Funnel listener for AccessFunnel and a
// tailnet-only TLS listener for AccessTailnet (selected by cfg.AccessMode).
type Funneler interface {
	// Start joins the tailnet, opens the listener for the configured access
	// mode, and returns the stable URL (https://<node>.<tailnet>.ts.net),
	// the tailnet name, and a listener for inbound connections. It must
	// block until the node is Running.
	//
	// cfg.AccessMode picks the listener: AccessFunnel enables Tailscale
	// Funnel (public internet); AccessTailnet listens on the tailnet only.
	//
	// When cfg.AuthKey is empty Start expects the node to already be
	// authenticated from persisted state (the interactive-auth path runs
	// BeginAuth first). A still-unauthenticated node makes Start return an
	// error rather than block forever.
	Start(ctx context.Context, cfg Config) (publicURL, tailnet string, ln net.Listener, err error)
	// Close tears the node down.
	Close() error
}

// InteractiveAuthenticator is an optional Funneler capability: a tsnet node
// brought up WITHOUT a pre-set auth key surfaces a login URL the user opens in
// a browser to authorize the node once. The production tsnetFunneler
// implements this; fakes that do not implement it disable the interactive
// path (the auth-key path still works).
type InteractiveAuthenticator interface {
	// BeginAuth starts the node non-blocking (no pre-set auth key) and kicks
	// off interactive login. It returns once the node is started; the caller
	// polls AuthSnapshot for the login URL and completion.
	BeginAuth(ctx context.Context, cfg Config) error
	// AuthSnapshot reports the current interactive-login state — the login
	// URL, the backend state, and whether the node is authenticated yet.
	AuthSnapshot(ctx context.Context) AuthState
}

// State is an immutable, secret-free snapshot of the tunnel for the
// GET /api/v1/status endpoint and the control panel. It MUST NOT carry the
// auth key or any other secret.
type State struct {
	Enabled   bool   `json:"enabled"`
	Running   bool   `json:"running"`
	PublicURL string `json:"publicURL"`
	Provider  string `json:"provider"`
	Tailnet   string `json:"tailnet"`
	// ExposureScope reflects the scope the running tunnel was started with
	// (ScopePlatform or ScopeApp). Empty before the first Enable.
	ExposureScope string `json:"exposureScope,omitempty"`
	// AppPathPrefix is the app subtree the running tunnel forwards when
	// ExposureScope is ScopeApp. Empty otherwise.
	AppPathPrefix string `json:"appPathPrefix,omitempty"`
	// AccessMode reflects WHERE the running tunnel is reachable: AccessFunnel
	// (public internet) or AccessTailnet (the tailnet only). Empty before the
	// first Enable.
	AccessMode string `json:"accessMode,omitempty"`
	// Apps is the secret-free state of the optional second node (an address
	// for apps). Its phase is "off" unless the operator switched it on.
	Apps AppsState `json:"apps"`
}

// AuthState is a secret-free snapshot of an in-progress interactive Tailscale
// login. It carries the login URL the user must visit — that URL is NOT a
// secret (it is a one-time, account-scoped authorization link), so it is safe
// to surface in the control panel. The auth key is never part of this struct.
type AuthState struct {
	// InProgress is true while an interactive login has been started and the
	// node is not yet authenticated.
	InProgress bool `json:"inProgress"`
	// AuthURL is the https://login.tailscale.com/... URL the user opens to
	// authorize this node in their Tailscale account. Empty until tsnet has
	// produced one.
	AuthURL string `json:"authURL"`
	// BackendState mirrors tsnet's ipn backend state string ("NeedsLogin",
	// "Starting", "Running", …) so the panel can show progress.
	BackendState string `json:"backendState"`
	// Authenticated is true once the node has a node key and is past login —
	// the user has completed the browser authorization.
	Authenticated bool `json:"authenticated"`
}

// Manager owns the lifecycle of the tunnel: enable/disable, the tsnet node,
// and the reverse-proxy HTTP server bound to the Funnel listener. All
// exported methods are safe for concurrent use.
type Manager struct {
	newFunc func() Funneler // injectable for tests; defaults to tsnet impl

	// opMu serializes Enable/Disable end to end so a bring-up and a
	// tear-down can never interleave. Status() never takes opMu, so a
	// status snapshot stays non-blocking even during a slow Enable.
	opMu sync.Mutex

	mu        sync.Mutex
	cfg       Config // effective config; refreshed at runtime via SetConfig
	enabled   bool   // user intent: should the tunnel be up?
	running   bool   // actual: is the Funnel listener accepting?
	public    string // resolved public URL while running
	tailnet   string // resolved tailnet name while running
	runScope  string // exposure scope the running tunnel was started with
	runPrefix string // app path prefix the running tunnel forwards (ScopeApp)
	runMode   string // access mode the running tunnel was started with
	funneler  Funneler
	srv       *http.Server

	// authFunneler holds a funneler created for an in-progress interactive
	// login (BeginInteractiveAuth). It is promoted to funneler once the user
	// finishes the browser authorization and the tunnel is enabled.
	authFunneler Funneler

	// persistEnabled, when non-nil, is invoked with the user's on/off intent
	// whenever Enable/Disable changes it. main.go wires this to the
	// persisted runtime-config file so a pod restart can resume a tunnel a
	// human already consented to. Kept as a hook so the tunnel package stays
	// I/O-free and unit-testable. Invoked OUTSIDE m.mu.
	persistEnabled func(bool)

	// The optional second node (appsnode.go). apps/appsSup are guarded by mu;
	// the supervision loop is started and stopped only under opMu.
	apps        AppsState
	appsSup     *appsSupervisor
	appsNewFunc func() Funneler // nil → newFunc
	probe       ApprovalProbe   // nil → edgeApprovalProbe
	appsPoll    time.Duration   // 0 → 15s
	appsBackoff time.Duration   // 0 → 30s
	appsReprobe time.Duration   // 0 → 2m
	// appsAuthURL is the second node's login link (guarded by mu). It is NOT in
	// State: see AppsAuthURL.
	appsAuthURL string
}

// newPublicServer is the http.Server for each public listener (primary and
// apps). ReadHeaderTimeout and IdleTimeout bound slow-header and idle
// keep-alive connections; there is deliberately NO overall ReadTimeout or
// WriteTimeout, which would cut WebSockets and long streams.
func newPublicServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// NewManager builds a Manager from cfg. The tsnet-backed Funneler is created
// lazily on the first Enable so construction stays cheap and side-effect-free
// (important for the auto-start probe and for tests).
func NewManager(cfg Config) *Manager {
	return &Manager{
		cfg:     cfg,
		newFunc: func() Funneler { return newTSNetFunneler() },
	}
}

// WithFunneler swaps the Funneler factory. Test seam — keeps tsnet out of
// unit tests. The production path uses the default from NewManager.
func (m *Manager) WithFunneler(f func() Funneler) *Manager {
	m.newFunc = f
	return m
}

// WithEnablePersister registers a callback invoked with the user's on/off
// intent every time Enable/Disable changes it. main.go wires this to the
// persisted runtime-config file. The callback runs outside the Manager's
// mutex; it must be safe for concurrent use.
func (m *Manager) WithEnablePersister(fn func(bool)) *Manager {
	m.mu.Lock()
	m.persistEnabled = fn
	m.mu.Unlock()
	return m
}

// SetConfig replaces the Manager's effective Config at runtime. It is
// mutex-guarded so a subsequent Enable observes the new wiring — this is what
// lets a deployed connector be reconfigured from its control panel without a
// Helm redeploy.
//
// SetConfig does NOT tear down a running tunnel: a live tunnel keeps the
// config it was started with until the next Disable/Enable cycle. The caller
// (the control panel) is expected to surface that to the user.
func (m *Manager) SetConfig(cfg Config) {
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
}

// EffectiveConfig returns a copy of the Manager's current effective Config.
// The copy carries the auth key — callers MUST NOT log or echo it.
func (m *Manager) EffectiveConfig() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// Configured reports whether the manager has the minimum auth-key wiring to
// come up: a pre-set auth key AND an edge URL. This is the strict historical
// contract — the boot auto-start probe uses it so a fresh deploy with neither
// an auth key nor a prior interactive authorization never exposes anything.
//
// The interactive-auth path does NOT satisfy Configured() (there is no auth
// key); it is gated by AuthSnapshot().Authenticated instead — see EnableReady.
func (m *Manager) Configured() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.TrimSpace(m.cfg.AuthKey) != "" && strings.TrimSpace(m.cfg.EdgeURL) != ""
}

// EdgeConfigured reports whether an edge URL is wired (from either layer).
// The interactive-auth flow needs the edge URL before it can enable, even
// though it has no auth key.
func (m *Manager) EdgeConfigured() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.TrimSpace(m.cfg.EdgeURL) != ""
}

// Status returns a secret-free snapshot for the /api/v1/status endpoint.
func (m *Manager) Status() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return State{
		Enabled:       m.enabled,
		Running:       m.running,
		PublicURL:     m.public,
		Provider:      Provider,
		Tailnet:       m.tailnet,
		ExposureScope: m.runScope,
		AppPathPrefix: m.runPrefix,
		AccessMode:    m.runMode,
		Apps:          m.appsSnapshotLocked(),
	}
}

// ErrNotConfigured is returned by Enable when neither an auth key nor a
// completed interactive authorization is available, or when MOSES_EDGE_URL is
// missing — the tunnel cannot come up without an edge URL and a way to
// authenticate the node.
var ErrNotConfigured = errors.New("tunnel not configured: an edge URL plus either a Tailscale auth key or a completed interactive login is required")

// ErrAuthIncomplete is returned by Enable when an interactive login was begun
// but the user has not yet finished authorizing the node in their browser.
// Enabling now would block on tsnet's Up(); the caller should instead poll
// AuthSnapshot and retry once the node is authenticated.
var ErrAuthIncomplete = errors.New("interactive Tailscale login not finished: open the login URL and authorize the node, then enable again")

// Enable starts the Funnel listener and the reverse proxy. Idempotent: a
// second call while already running is a no-op. The auth key is handed to
// tsnet and never surfaces in the returned error or anywhere else.
//
// Enable accepts EITHER of two authentication paths:
//   - an auth key is configured (the historical path) — a fresh funneler is
//     built and tsnet joins the tailnet with the key; OR
//   - an interactive login was completed (BeginInteractiveAuth) — the funneler
//     that already holds the authenticated node is promoted and reused.
//
// opMu is held for the whole operation so a concurrent Disable (or a second
// Enable) cannot interleave with the slow f.Start() below — a Disable issued
// mid-bring-up waits, then tears the finished tunnel cleanly back down.
func (m *Manager) Enable(ctx context.Context) error {
	if !m.EdgeConfigured() {
		return ErrNotConfigured
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	cfg := m.cfg
	persist := m.persistEnabled
	// Reuse the funneler from a completed interactive login when present,
	// otherwise build a fresh one for the auth-key path.
	var f Funneler
	if m.authFunneler != nil {
		// An interactive login is in flight — promote it ONLY if the user has
		// finished authorizing the node. Promoting an unauthenticated node
		// would make f.Start()'s Up() block indefinitely.
		af := m.authFunneler
		if auth, ok := af.(InteractiveAuthenticator); ok {
			if !auth.AuthSnapshot(ctx).Authenticated {
				m.enabled = false
				m.mu.Unlock()
				return ErrAuthIncomplete
			}
		}
		f = af
		m.authFunneler = nil
	} else {
		// No interactive funneler. Build a fresh one: with an auth key tsnet
		// joins the tailnet with it; with no auth key tsnet reuses a node
		// already authenticated from persisted state (the interactive flow
		// stores the node creds in the PVC, so a pod restart resumes with no
		// key). A genuinely unauthenticated, key-less node would make Up()
		// block — callers on the boot-resume path pass a context deadline.
		f = m.newFunc()
	}
	m.funneler = f
	m.enabled = true
	m.mu.Unlock()

	publicURL, tailnet, ln, err := f.Start(ctx, cfg)
	if err != nil {
		// Bring-up failed: clear enabled too, so Status() does not strand
		// the UI in a permanent {enabled:true, running:false} "starting".
		m.mu.Lock()
		m.funneler = nil
		m.running = false
		m.enabled = false
		m.mu.Unlock()
		// err originates from tsnet; it does not contain the auth key.
		return err
	}

	proxy, err := newScopedEdgeProxy(cfg)
	if err != nil {
		_ = ln.Close()
		_ = f.Close()
		m.mu.Lock()
		m.funneler = nil
		m.running = false
		m.enabled = false
		m.mu.Unlock()
		return err
	}

	// The Host guard is outermost for BOTH scopes: see withHostGuard.
	srv := newPublicServer(withHostGuard(proxy, publicURL))
	m.mu.Lock()
	m.running = true
	m.public = publicURL
	m.tailnet = tailnet
	m.runScope = NormalizeScope(cfg.ExposureScope)
	if m.runScope == ScopeApp {
		m.runPrefix = NormalizeAppPathPrefix(cfg.AppPathPrefix)
	} else {
		m.runPrefix = ""
	}
	m.runMode = NormalizeAccessMode(cfg.AccessMode)
	m.srv = srv
	m.mu.Unlock()

	// Persist the on intent OUTSIDE m.mu so a pod restart resumes a tunnel
	// the user already consented to. Only after a successful bring-up — a
	// failed Enable above never reaches here, so a broken config is not
	// recorded as "should be on".
	if persist != nil {
		persist(true)
	}

	go func() {
		log.Printf("tunnel: reverse proxy serving %s traffic -> %s (url %s)",
			NormalizeAccessMode(cfg.AccessMode), cfg.EdgeURL, publicURL)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("tunnel: reverse proxy stopped: %v", err)
		}
	}()
	// The optional second node starts only now that the primary is serving.
	m.reconcileAppsLocked()
	return nil
}

// Disable stops the reverse proxy and tears the tsnet node down. Idempotent.
// It records the user's OFF intent via the persist hook so a pod restart does
// NOT resume the tunnel.
//
// opMu (see Enable) means a Disable issued while an Enable is still inside
// f.Start() waits for that Enable to complete, then tears the fully-formed
// tunnel down — so a "disable" is never silently lost to a racing bring-up.
func (m *Manager) Disable(ctx context.Context) error {
	return m.teardown(ctx, true)
}

// Shutdown tears the tunnel down for process shutdown WITHOUT recording an
// OFF intent. The persisted enabled flag is left untouched so a pod restart
// resumes a tunnel the user had on. main.go calls this on SIGTERM/SIGINT.
func (m *Manager) Shutdown(ctx context.Context) error {
	return m.teardown(ctx, false)
}

// teardown is the shared tear-down path for Disable (user intent) and
// Shutdown (process exit). persistOff selects whether the OFF intent is
// recorded.
func (m *Manager) teardown(ctx context.Context, persistOff bool) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	// The second node goes first: it only exists while the primary does.
	m.stopAppsLocked()

	m.mu.Lock()
	m.enabled = false
	srv := m.srv
	f := m.funneler
	// An interactive login that never reached Enable also has a live tsnet
	// node — tear it down too so a Disable cleans up an abandoned auth.
	authF := m.authFunneler
	persist := m.persistEnabled
	m.srv = nil
	m.funneler = nil
	m.authFunneler = nil
	m.running = false
	m.public = ""
	m.tailnet = ""
	m.runScope = ""
	m.runPrefix = ""
	m.runMode = ""
	m.apps = AppsState{Enabled: m.cfg.AppsNode, Phase: AppsOff, Hostname: AppsHostname(m.cfg)}
	m.appsAuthURL = ""
	m.mu.Unlock()

	if persistOff && persist != nil {
		persist(false)
	}

	var firstErr error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			firstErr = err
		}
	}
	// srv.Shutdown above already closed the Funnel listener. A Funneler.Close
	// that then closes the same listener legitimately reports net.ErrClosed
	// ("use of closed network connection") — that is the expected outcome of
	// an orderly teardown, not a failure, so it is filtered out.
	if f != nil {
		if err := f.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	if authF != nil {
		if err := authF.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ErrInteractiveAuthUnsupported is returned by BeginInteractiveAuth when the
// active Funneler does not implement InteractiveAuthenticator (only happens
// with a test fake that opts out — the production tsnetFunneler supports it).
var ErrInteractiveAuthUnsupported = errors.New("interactive Tailscale auth is not supported by this funneler")

// BeginInteractiveAuth starts a tsnet node WITHOUT a pre-set auth key and
// kicks off Tailscale's interactive login. The connector then surfaces the
// login URL (https://login.tailscale.com/...) which the user opens in a
// browser to authorize the node ONCE — tsnet persists the node creds in the
// state directory so a later Enable (and pod restarts) need no key.
//
// It is a no-op when the tunnel is already running or an interactive login is
// already in progress. The created funneler is parked in m.authFunneler and
// promoted by the next Enable.
func (m *Manager) BeginInteractiveAuth(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil // already up — nothing to authorize
	}
	if m.authFunneler != nil {
		m.mu.Unlock()
		return nil // a login is already in progress
	}
	cfg := m.cfg
	cfg.AuthKey = "" // interactive login must NOT use a pre-set key
	f := m.newFunc()
	m.mu.Unlock()

	auth, ok := f.(InteractiveAuthenticator)
	if !ok {
		_ = f.Close()
		return ErrInteractiveAuthUnsupported
	}
	if err := auth.BeginAuth(ctx, cfg); err != nil {
		_ = f.Close()
		return err
	}

	m.mu.Lock()
	m.authFunneler = f
	m.mu.Unlock()
	return nil
}

// AuthSnapshot reports the current interactive-login state — the login URL,
// the backend state, and whether the node is authenticated. It returns a
// zero AuthState (InProgress=false) when no interactive login is active.
func (m *Manager) AuthSnapshot(ctx context.Context) AuthState {
	m.mu.Lock()
	f := m.authFunneler
	running := m.running
	m.mu.Unlock()

	// Once the tunnel is running the node is, by definition, authenticated.
	if running {
		return AuthState{Authenticated: true, BackendState: "Running"}
	}
	if f == nil {
		return AuthState{}
	}
	auth, ok := f.(InteractiveAuthenticator)
	if !ok {
		return AuthState{}
	}
	return auth.AuthSnapshot(ctx)
}

// newEdgeProxy builds a reverse proxy to the Moses edge.
//
// HOST PRESERVATION (CHAT-t5d1u.6). The default httputil.ReverseProxy
// Director rewrites the outbound Host to the target. We MUST NOT do that:
// the Moses platform's CSRF defence checks Origin == Host, and the inbound
// request from a browser over the Funnel carries the public ts.net hostname
// in both. Rewriting Host to the in-cluster service name would make every
// mutating request fail the CSRF check. So the Director sets only the
// URL scheme/host for routing and leaves req.Host (and the Host header)
// exactly as the public client sent them.
//
// WebSockets: httputil.ReverseProxy transparently carries Connection:
// Upgrade / 101 responses, so /api/v1/ai/ws tunnels through unchanged.
func newEdgeProxy(edgeURL string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(strings.TrimSpace(edgeURL))
	if err != nil {
		return nil, err
	}
	if target.Scheme == "" || target.Host == "" {
		return nil, errors.New("MOSES_EDGE_URL must be an absolute URL including scheme and host")
	}
	return &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			// Route to the in-cluster edge…
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			// …but DO NOT touch req.Host — leave the public ts.net
			// hostname untouched so Origin==Host holds for CSRF.
			if _, ok := req.Header["User-Agent"]; !ok {
				// Match net/http's default: an explicit empty UA
				// rather than Go's auto-injected one.
				req.Header.Set("User-Agent", "")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("tunnel: edge proxy error: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"edge_unreachable","code":"E_EDGE_UNREACHABLE"}`))
		},
	}, nil
}

// platformAPIAllowPrefixes is the minimal Moses platform-API subset a deployed
// app legitimately needs at runtime. Under ScopeApp the connector forwards
// these in addition to the app's own /apps/<tenant>/<slug>/ subtree:
//   - /api/v1/apps/...    — the per-app data/state API the app calls;
//   - /api/v1/browser-logs — the browser-logger sink (BLF-J).
//
// Everything else (the login UI at /, /auth, admin APIs, other tenants'
// /apps subtrees) is 404'd at the connector and never reaches the edge.
var platformAPIAllowPrefixes = []string{
	"/api/v1/apps/",
	"/api/v1/browser-logs",
}

// newScopedEdgeProxy builds the inbound handler for the Funnel listener. For
// ScopePlatform it returns the plain edge reverse proxy (the whole platform is
// reachable — the historical behaviour). For ScopeApp it wraps that proxy in a
// path filter that forwards ONLY the designated app's subtree plus the minimal
// platform-API subset; every other path is answered with a 404 AT THE
// CONNECTOR, so the edge never sees it.
//
// SECURITY: scoped or not, traffic still goes through the Moses edge — the
// gateway ForwardAuth and per-app access-mode checks stay enforced. The scope
// filter NARROWS what is reachable; it never bypasses platform auth.
func newScopedEdgeProxy(cfg Config) (http.Handler, error) {
	proxy, err := newEdgeProxy(cfg.EdgeURL)
	if err != nil {
		return nil, err
	}
	if NormalizeScope(cfg.ExposureScope) != ScopeApp {
		return proxy, nil
	}

	prefix := NormalizeAppPathPrefix(cfg.AppPathPrefix)
	if prefix == "" || prefix == "/" {
		// ScopeApp with no app designated cannot be enforced — refuse rather
		// than silently exposing the whole platform.
		return nil, errors.New("exposureScope is \"app\" but no app path prefix is set — designate an app's /apps/<tenant>/<slug>/ path")
	}

	log.Printf("tunnel: reverse proxy SCOPED to app %s (+ %v); all other paths are 404 at the connector", prefix, platformAPIAllowPrefixes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Judge (and forward) the path the edge will act on: refuse anything
		// that would normalise differently (dot segments, encoded slashes...).
		if clean, ok := cleanScopedPath(r); ok && pathAllowedForApp(clean, prefix) {
			r.URL.Path, r.URL.RawPath = clean, ""
			proxy.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_in_app_scope","code":"E_NOT_IN_APP_SCOPE"}`))
	}), nil
}

// pathAllowedForApp decides whether an inbound request path is forwarded to
// the edge under ScopeApp. The designated app's prefix is matched both with
// and without its trailing slash (so the bare /apps/<tenant>/<slug> redirect
// target is reachable). Pure — no I/O — so it is trivially testable.
func pathAllowedForApp(reqPath, appPrefix string) bool {
	// The app's own subtree on a path-segment boundary: /apps/acme/notes and
	// /apps/acme/notes/... but never /apps/acme/notes2.
	bare := strings.TrimSuffix(appPrefix, "/")
	if reqPath == bare || strings.HasPrefix(reqPath, bare+"/") {
		return true
	}
	// The minimal platform-API subset a deployed app needs.
	for _, p := range platformAPIAllowPrefixes {
		pb := strings.TrimSuffix(p, "/")
		if reqPath == pb || strings.HasPrefix(reqPath, pb+"/") {
			return true
		}
	}
	return false
}

// cleanScopedPath returns the request path in the one form it may be forwarded
// in, or false when the path is ambiguous. The edge normalises paths (dot
// segments, //, encoded separators), so a raw prefix test can be escaped with
// /apps/T/S/../../../ or %2e%2e. We refuse, rather than interpret, anything
// that is not already in canonical form:
//   - any percent-encoded dot, slash, backslash, percent or control octet
//     (covers %2e %2f %5c %25 and double encoding) in the escaped path;
//   - after decoding once: backslash, NUL/control characters, ';' parameters,
//     empty segments ("//"), and segments that are dots only or end in '.'/' '
//     ("." ".." "..." "foo.");
//   - a path that differs from path.Clean of itself (ignoring a trailing "/").
func cleanScopedPath(r *http.Request) (string, bool) {
	if r.URL.IsAbs() || r.URL.Opaque != "" {
		return "", false
	}
	esc := r.URL.EscapedPath()
	for i := 0; i < len(esc); i++ {
		if esc[i] != '%' {
			continue
		}
		if i+2 >= len(esc) {
			return "", false
		}
		oct := strings.ToLower(esc[i+1 : i+3])
		switch oct {
		case "2e", "2f", "5c", "25", "3b":
			return "", false
		}
		if len(oct) == 2 && (oct[0] == '0' || oct[0] == '1' || oct == "7f") {
			return "", false
		}
		i += 2
	}
	p := r.URL.Path
	if p == "" || p[0] != '/' || strings.ContainsAny(p, "\\;") {
		return "", false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return "", false
		}
	}
	segs := strings.Split(p[1:], "/")
	for i, seg := range segs {
		if seg == "" {
			if i == len(segs)-1 { // trailing slash
				continue
			}
			return "", false
		}
		if strings.Trim(seg, ".") == "" || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", false
		}
	}
	if c := path.Clean(p); c != strings.TrimSuffix(p, "/") && c != p {
		return "", false
	}
	return p, true
}
