// Package tunnel embeds a Tailscale Funnel node (via tailscale.com/tsnet) in
// the same process as the connector's HTTP control server and reverse-proxies
// inbound public traffic to the in-cluster Moses edge.
//
// One process, three jobs (see README.md):
//   - the HTTP control server + control-panel UI lives in package main;
//   - this package owns the tsnet node + Funnel listener (the public side);
//   - this package also owns the reverse proxy that carries Funnel traffic
//     back to MOSES_EDGE_URL.
//
// CHAT-t5d1u.6. The tsnet node identity (and therefore the public
// https://<node>.<tailnet>.ts.net hostname) is persisted in the state
// directory — that directory MUST be a mounted volume so the hostname is
// stable across pod restarts. See helm/templates/pvc.yaml.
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
	"strings"
	"sync"
)

// Provider names the tunnel backend. Today only Tailscale Funnel ships; the
// constant keeps the status payload self-describing and leaves room for a
// future second provider without a breaking JSON change.
const Provider = "tailscale-funnel"

// DefaultStateDir is the on-disk location for the tsnet node state when
// TS_STATE_DIR is unset. It MUST be backed by a persistent volume in a
// deployed pod so the public hostname survives restarts.
const DefaultStateDir = "/var/lib/moses-tunnel/tsnet"

// FunnelPort is the public Funnel port. Tailscale Funnel only accepts 443,
// 8443 or 10000; 443 is the conventional choice and what the public URL
// renders without an explicit port suffix.
const FunnelPort = ":443"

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
}

// Funneler abstracts the tsnet node so the Manager can be unit-tested
// without joining a real tailnet. The production implementation
// (tsnetFunneler) wraps *tsnet.Server; tests substitute a fake.
type Funneler interface {
	// Start joins the tailnet, enables Funnel, and returns the stable
	// public URL (https://<node>.<tailnet>.ts.net), the tailnet name, and
	// a listener for inbound Funnel connections. It must block until the
	// node is Running.
	Start(ctx context.Context, cfg Config) (publicURL, tailnet string, ln net.Listener, err error)
	// Close tears the node down.
	Close() error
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

	mu       sync.Mutex
	cfg      Config // effective config; refreshed at runtime via SetConfig
	enabled  bool   // user intent: should the tunnel be up?
	running  bool   // actual: is the Funnel listener accepting?
	public   string // resolved public URL while running
	tailnet  string // resolved tailnet name while running
	funneler Funneler
	srv      *http.Server

	// persistEnabled, when non-nil, is invoked with the user's on/off intent
	// whenever Enable/Disable changes it. main.go wires this to the
	// persisted runtime-config file so a pod restart can resume a tunnel a
	// human already consented to. Kept as a hook so the tunnel package stays
	// I/O-free and unit-testable. Invoked OUTSIDE m.mu.
	persistEnabled func(bool)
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

// Configured reports whether the manager has the minimum wiring to come up:
// an auth key and an edge URL. Used by the boot auto-start probe.
func (m *Manager) Configured() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.TrimSpace(m.cfg.AuthKey) != "" && strings.TrimSpace(m.cfg.EdgeURL) != ""
}

// Status returns a secret-free snapshot for the /api/v1/status endpoint.
func (m *Manager) Status() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return State{
		Enabled:   m.enabled,
		Running:   m.running,
		PublicURL: m.public,
		Provider:  Provider,
		Tailnet:   m.tailnet,
	}
}

// ErrNotConfigured is returned by Enable when TS_AUTHKEY or MOSES_EDGE_URL is
// missing — the tunnel cannot come up without both.
var ErrNotConfigured = errors.New("tunnel not configured: TS_AUTHKEY and MOSES_EDGE_URL are both required")

// Enable starts the Funnel listener and the reverse proxy. Idempotent: a
// second call while already running is a no-op. The auth key is handed to
// tsnet and never surfaces in the returned error or anywhere else.
//
// opMu is held for the whole operation so a concurrent Disable (or a second
// Enable) cannot interleave with the slow f.Start() below — a Disable issued
// mid-bring-up waits, then tears the finished tunnel cleanly back down.
func (m *Manager) Enable(ctx context.Context) error {
	if !m.Configured() {
		return ErrNotConfigured
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	f := m.newFunc()
	cfg := m.cfg
	persist := m.persistEnabled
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

	proxy, err := newEdgeProxy(cfg.EdgeURL)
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

	srv := &http.Server{Handler: proxy}
	m.mu.Lock()
	m.running = true
	m.public = publicURL
	m.tailnet = tailnet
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
		log.Printf("tunnel: reverse proxy serving Funnel traffic -> %s (public %s)", cfg.EdgeURL, publicURL)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("tunnel: reverse proxy stopped: %v", err)
		}
	}()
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

	m.mu.Lock()
	m.enabled = false
	srv := m.srv
	f := m.funneler
	persist := m.persistEnabled
	m.srv = nil
	m.funneler = nil
	m.running = false
	m.public = ""
	m.tailnet = ""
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
	if f != nil {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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
		return nil, errors.New("MOSES_EDGE_URL must be an absolute URL, e.g. http://moses-gateway.moses.svc.cluster.local")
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
