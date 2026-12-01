package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFunneler is a tailnet-free Funneler for unit tests. Start opens a real
// loopback TCP listener (so the reverse-proxy HTTP server has something to
// Serve) and reports a canned public URL + tailnet name.
type fakeFunneler struct {
	publicURL string
	tailnet   string
	startErr  error

	// startGate, when non-nil, blocks Start until the channel is closed.
	// startReached, when non-nil, is closed by Start once it has parked —
	// lets a test deterministically catch "Enable is mid-Start()".
	startGate    chan struct{}
	startReached chan struct{}

	mu       sync.Mutex
	ln       net.Listener
	closed   bool
	started  bool
	startCfg Config // the Config the last Start() observed
}

func (f *fakeFunneler) Start(_ context.Context, cfg Config) (string, string, net.Listener, error) {
	if f.startReached != nil {
		close(f.startReached)
	}
	if f.startGate != nil {
		<-f.startGate
	}
	if f.startErr != nil {
		return "", "", nil, f.startErr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	f.mu.Lock()
	f.ln = ln
	f.started = true
	f.startCfg = cfg
	f.mu.Unlock()
	return f.publicURL, f.tailnet, ln, nil
}

// observedCfg returns the Config the last Start() saw.
func (f *fakeFunneler) observedCfg() Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCfg
}

func (f *fakeFunneler) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.ln != nil {
		return f.ln.Close()
	}
	return nil
}

func (f *fakeFunneler) addr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln == nil {
		return ""
	}
	return f.ln.Addr().String()
}

// newTestManager builds a Manager wired to a fake Funneler instead of tsnet.
func newTestManager(t *testing.T, edgeURL string, fake *fakeFunneler) *Manager {
	t.Helper()
	m := NewManager(Config{
		AuthKey:  "tskey-fake-DO-NOT-LOG",
		StateDir: t.TempDir(),
		Hostname: "moses-tunnel-test",
		EdgeURL:  edgeURL,
	})
	return m.WithFunneler(func() Funneler { return fake })
}

// TestManager_StatusBeforeEnable: a fresh manager is not enabled / not running
// and the snapshot carries no secret.
func TestManager_StatusBeforeEnable(t *testing.T) {
	m := newTestManager(t, "http://edge.local", &fakeFunneler{})
	st := m.Status()
	if st.Enabled || st.Running {
		t.Errorf("fresh manager: want enabled=false running=false, got %+v", st)
	}
	if st.Provider != Provider {
		t.Errorf("provider: got %q want %q", st.Provider, Provider)
	}
}

// TestManager_EnableDisableLifecycle: Enable brings the tunnel up and exposes
// the public URL + tailnet; Disable tears it back down.
func TestManager_EnableDisableLifecycle(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://moses-tunnel-test.tailfoo.ts.net", tailnet: "tailfoo.ts.net"}
	m := newTestManager(t, "http://edge.local", fake)

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: unexpected error %v", err)
	}
	st := m.Status()
	if !st.Enabled || !st.Running {
		t.Fatalf("after Enable: want enabled+running, got %+v", st)
	}
	if st.PublicURL != fake.publicURL {
		t.Errorf("publicURL: got %q want %q", st.PublicURL, fake.publicURL)
	}
	if st.Tailnet != fake.tailnet {
		t.Errorf("tailnet: got %q want %q", st.Tailnet, fake.tailnet)
	}

	if err := m.Disable(context.Background()); err != nil {
		t.Fatalf("Disable: unexpected error %v", err)
	}
	st = m.Status()
	if st.Enabled || st.Running {
		t.Errorf("after Disable: want enabled=false running=false, got %+v", st)
	}
	if st.PublicURL != "" || st.Tailnet != "" {
		t.Errorf("after Disable: public/tailnet must be cleared, got %+v", st)
	}
	if !fake.closed {
		t.Errorf("Disable must Close the funneler")
	}
}

// TestManager_EnableIdempotent: a second Enable while running is a no-op and
// does not construct a second funneler.
func TestManager_EnableIdempotent(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	calls := 0
	m := NewManager(Config{AuthKey: "k", EdgeURL: "http://edge.local"}).
		WithFunneler(func() Funneler { calls++; return fake })

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("first Enable: %v", err)
	}
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("second Enable: %v", err)
	}
	if calls != 1 {
		t.Errorf("funneler constructed %d times, want 1 (Enable must be idempotent)", calls)
	}
	_ = m.Disable(context.Background())
}

// TestManager_EnableNotConfigured: without an edge URL Enable fails fast with
// ErrNotConfigured. A missing auth key alone is NOT "not configured" — the
// node may be authenticated from persisted state or via interactive login —
// so that case is covered by TestManager_EnableNoAuthKeyNoEdgeStillFails and
// the interactive-auth tests, not here.
func TestManager_EnableNotConfigured(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"no edge url", Config{AuthKey: "k"}},
		{"neither", Config{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(tc.cfg)
			if err := m.Enable(context.Background()); err != ErrNotConfigured {
				t.Errorf("Enable: got %v, want ErrNotConfigured", err)
			}
			if m.Configured() {
				t.Errorf("Configured() should be false for %+v", tc.cfg)
			}
			if m.EdgeConfigured() {
				t.Errorf("EdgeConfigured() should be false for %+v", tc.cfg)
			}
		})
	}
}

// TestManager_ConfiguredRequiresAuthKey: Configured() stays the strict
// auth-key contract — an edge URL with no auth key is NOT Configured() (the
// boot probe must not auto-expose on the interactive path). EdgeConfigured()
// is the looser check the interactive flow uses.
func TestManager_ConfiguredRequiresAuthKey(t *testing.T) {
	m := NewManager(Config{EdgeURL: "http://edge.local"})
	if m.Configured() {
		t.Error("Configured(): edge URL without an auth key must be false")
	}
	if !m.EdgeConfigured() {
		t.Error("EdgeConfigured(): an edge URL alone should be true")
	}
}

// TestManager_DisableIdempotent: Disable on a never-enabled manager is safe.
func TestManager_DisableIdempotent(t *testing.T) {
	m := newTestManager(t, "http://edge.local", &fakeFunneler{})
	if err := m.Disable(context.Background()); err != nil {
		t.Errorf("Disable on idle manager: %v", err)
	}
}

// TestManager_DisableDuringEnable: a Disable issued while Enable is parked
// inside the slow f.Start() must not be silently overridden. opMu serializes
// the two — the Disable waits for Enable to finish, then tears the
// fully-formed tunnel down. The end state must be consistent — never the
// HIGH-severity {enabled:false, running:true}.
func TestManager_DisableDuringEnable(t *testing.T) {
	gate := make(chan struct{})
	reached := make(chan struct{})
	fake := &fakeFunneler{
		publicURL:    "https://x.ts.net",
		tailnet:      "x.ts.net",
		startGate:    gate,
		startReached: reached,
	}
	m := newTestManager(t, "http://edge.local", fake)

	enableErr := make(chan error, 1)
	go func() { enableErr <- m.Enable(context.Background()) }()
	<-reached // Enable is now parked inside f.Start(), holding opMu

	disableErr := make(chan error, 1)
	go func() { disableErr <- m.Disable(context.Background()) }()

	close(gate) // let Start() return → Enable completes → Disable proceeds

	if err := <-enableErr; err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if err := <-disableErr; err != nil {
		t.Fatalf("Disable: %v", err)
	}
	st := m.Status()
	if st.Enabled || st.Running {
		t.Fatalf("after Enable+Disable: want fully down, got %+v", st)
	}
	if !fake.closed {
		t.Errorf("funneler must be Closed after Disable")
	}
}

// TestManager_EnableFailureClearsEnabled: when f.Start() fails, Enable must
// leave enabled=false — not strand the UI in a permanent {enabled:true,
// running:false} "starting" state.
func TestManager_EnableFailureClearsEnabled(t *testing.T) {
	fake := &fakeFunneler{startErr: errors.New("tailnet unreachable")}
	m := newTestManager(t, "http://edge.local", fake)

	if err := m.Enable(context.Background()); err == nil {
		t.Fatal("Enable: expected an error from a failing Start()")
	}
	st := m.Status()
	if st.Enabled || st.Running {
		t.Fatalf("after a failed Enable: want enabled=false running=false, got %+v", st)
	}
}

// TestManager_SetConfigRefreshesWiring: a Manager built unconfigured can be
// reconfigured at runtime via SetConfig so a subsequent Enable succeeds —
// this is the no-redeploy reconfiguration path.
func TestManager_SetConfigRefreshesWiring(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{}). // unconfigured at construction
					WithFunneler(func() Funneler { return fake })

	if m.Configured() {
		t.Fatal("fresh Manager built with empty Config should not be Configured()")
	}
	if err := m.Enable(context.Background()); err != ErrNotConfigured {
		t.Fatalf("Enable before SetConfig: got %v want ErrNotConfigured", err)
	}

	// Reconfigure at runtime.
	m.SetConfig(Config{AuthKey: "runtime-key", EdgeURL: "http://edge.local"})
	if !m.Configured() {
		t.Fatal("after SetConfig the Manager should be Configured()")
	}
	if got := m.EffectiveConfig(); got.AuthKey != "runtime-key" || got.EdgeURL != "http://edge.local" {
		t.Errorf("EffectiveConfig after SetConfig: got %+v", got)
	}

	// The subsequent Enable must now see the new wiring and succeed.
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable after SetConfig: unexpected error %v", err)
	}
	if st := m.Status(); !st.Running {
		t.Errorf("after Enable: want running, got %+v", st)
	}
	_ = m.Disable(context.Background())
}

// TestManager_EnablePersistsIntent: a successful Enable invokes the persist
// hook with true; a Disable invokes it with false. This is what lets a pod
// restart resume a tunnel the user had on.
func TestManager_EnablePersistsIntent(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}

	var mu sync.Mutex
	var intents []bool
	m := newTestManager(t, "http://edge.local", fake).
		WithEnablePersister(func(enabled bool) {
			mu.Lock()
			intents = append(intents, enabled)
			mu.Unlock()
		})

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if err := m.Disable(context.Background()); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(intents) != 2 || intents[0] != true || intents[1] != false {
		t.Errorf("persist hook calls: got %v want [true false]", intents)
	}
}

// TestManager_EnableFailureDoesNotPersistIntent: when Enable fails, the
// persist hook MUST NOT be told the tunnel is on — a broken config must not
// be recorded as "should resume".
func TestManager_EnableFailureDoesNotPersistIntent(t *testing.T) {
	fake := &fakeFunneler{startErr: errors.New("tailnet unreachable")}

	var mu sync.Mutex
	var calls int
	m := newTestManager(t, "http://edge.local", fake).
		WithEnablePersister(func(bool) {
			mu.Lock()
			calls++
			mu.Unlock()
		})

	if err := m.Enable(context.Background()); err == nil {
		t.Fatal("Enable: expected an error from a failing Start()")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Errorf("a failed Enable must not invoke the persist hook, got %d calls", calls)
	}
}

// TestManager_ShutdownDoesNotPersistOff: Shutdown (process exit) tears the
// tunnel down WITHOUT recording an OFF intent — so a pod restart resumes a
// tunnel the user had on. Disable (user intent) does record OFF.
func TestManager_ShutdownDoesNotPersistOff(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}

	var mu sync.Mutex
	var intents []bool
	m := newTestManager(t, "http://edge.local", fake).
		WithEnablePersister(func(enabled bool) {
			mu.Lock()
			intents = append(intents, enabled)
			mu.Unlock()
		})

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	st := m.Status()
	if st.Enabled || st.Running {
		t.Errorf("after Shutdown: want fully down, got %+v", st)
	}

	mu.Lock()
	defer mu.Unlock()
	// Only the Enable's true should have been persisted — Shutdown is silent.
	if len(intents) != 1 || intents[0] != true {
		t.Errorf("persist hook calls: got %v want [true] (Shutdown must not persist OFF)", intents)
	}
}

// TestReverseProxy_PreservesHostHeader is the CHAT-t5d1u.6 acceptance check:
// inbound traffic over the Funnel MUST reach the Moses edge with the ORIGINAL
// public Host header intact — the platform's CSRF defence checks Origin==Host,
// and rewriting Host to the in-cluster service name would break every
// mutating request.
//
// It stands up a fake "edge" httptest server that records the Host it sees,
// brings the tunnel up against a fake Funneler (which yields a real loopback
// listener), then sends a request whose Host is the public ts.net name.
func TestReverseProxy_PreservesHostHeader(t *testing.T) {
	const publicHost = "moses-tunnel-test.tailfoo.ts.net"

	var gotHost string
	var gotHostHeader string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotHostHeader = r.Header.Get("Host") // Go folds Host into r.Host, header may be empty
		_, _ = io.WriteString(w, "edge-ok")
	}))
	defer edge.Close()

	fake := &fakeFunneler{publicURL: "https://" + publicHost, tailnet: "tailfoo.ts.net"}
	m := newTestManager(t, edge.URL, fake)
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())

	// Wait for the reverse-proxy server's goroutine to bind to the fake
	// listener before dialing it.
	addr := waitForAddr(t, fake)

	// Dial the reverse proxy directly and send a request whose Host header
	// is the PUBLIC ts.net hostname, exactly as a browser over the Funnel
	// would. The proxy must forward that Host to the edge unchanged.
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/something", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = publicHost // <- the load-bearing line

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request through reverse proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if string(body) != "edge-ok" {
		t.Errorf("edge body: got %q want %q", string(body), "edge-ok")
	}
	if gotHost != publicHost {
		t.Errorf("HOST PRESERVATION FAILED: edge saw Host=%q, want the public %q (CSRF Origin==Host would break)", gotHost, publicHost)
	}
	if gotHostHeader != "" && gotHostHeader != publicHost {
		t.Errorf("explicit Host header mangled: got %q", gotHostHeader)
	}
}

// TestReverseProxy_EdgeUnreachable: when the edge is down the proxy answers
// 502 with a structured error rather than leaking a Go transport error.
func TestReverseProxy_EdgeUnreachable(t *testing.T) {
	// Point at a closed port on loopback.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadEdge := "http://" + closed.Addr().String()
	closed.Close() // free the port → connections refused

	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := newTestManager(t, deadEdge, fake)
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())

	addr := waitForAddr(t, fake)
	resp, err := getWithHost(&http.Client{Timeout: 5 * time.Second}, "http://"+addr+"/x", "x.ts.net")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status: got %d want 502", resp.StatusCode)
	}
	if !strings.Contains(string(body), "edge_unreachable") {
		t.Errorf("body: got %q want an edge_unreachable error", string(body))
	}
}

// TestNewEdgeProxy_RejectsBadURL: a non-absolute MOSES_EDGE_URL is rejected.
func TestNewEdgeProxy_RejectsBadURL(t *testing.T) {
	for _, bad := range []string{"", "not-a-url", "moses-gateway", "/just/a/path"} {
		if _, err := newEdgeProxy(bad); err == nil {
			t.Errorf("newEdgeProxy(%q): expected error for non-absolute URL", bad)
		}
	}
}

// TestNewEdgeProxy_DirectorRoutesToEdge: the Director rewrites scheme+host to
// the edge but leaves req.Host untouched.
func TestNewEdgeProxy_DirectorRoutesToEdge(t *testing.T) {
	proxy, err := newEdgeProxy("https://moses-gateway.moses.svc:8443")
	if err != nil {
		t.Fatalf("newEdgeProxy: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://public.ts.net/api/v1/x", nil)
	req.Host = "public.ts.net"
	beforeHost := req.Host
	proxy.Director(req)
	if req.URL.Scheme != "https" || req.URL.Host != "moses-gateway.moses.svc:8443" {
		t.Errorf("Director: url=%s://%s, want https://moses-gateway.moses.svc:8443", req.URL.Scheme, req.URL.Host)
	}
	if req.Host != beforeHost {
		t.Errorf("Director MUST NOT touch req.Host: got %q want %q", req.Host, beforeHost)
	}
}

// TestState_NoSecretFields is a structural guard: the State struct (the only
// thing /api/v1/status exposes) must never gain an auth-key-shaped field. We
// assert there is no exported field whose name hints at a secret.
func TestState_HasNoSecretShapedField(t *testing.T) {
	// Construct a fully-populated State and ensure its JSON form carries no
	// "authkey"/"secret"/"token" key. This catches an accidental future
	// field add at test time.
	s := State{Enabled: true, Running: true, PublicURL: "https://x.ts.net", Provider: Provider, Tailnet: "x.ts.net"}
	js := mustJSON(t, s)
	for _, forbidden := range []string{"authkey", "auth_key", "secret", "token", "tskey"} {
		if strings.Contains(strings.ToLower(js), forbidden) {
			t.Errorf("State JSON %q contains forbidden token %q", js, forbidden)
		}
	}
}

// ─── Feature A: scoped reverse proxy ─────────────────────────────────────

// TestPathAllowedForApp covers the ScopeApp path filter: the designated app's
// subtree (with and without the trailing slash) and the minimal platform-API
// subset are allowed; everything else is denied.
func TestPathAllowedForApp(t *testing.T) {
	const prefix = "/apps/acme/notes/"
	cases := []struct {
		path string
		want bool
	}{
		// The app's own subtree.
		{"/apps/acme/notes/", true},
		{"/apps/acme/notes", true}, // bare prefix — edge issues the redirect
		{"/apps/acme/notes/index.html", true},
		{"/apps/acme/notes/api/v1/data", true},
		// The minimal platform-API subset a deployed app needs.
		{"/api/v1/apps/notes/data", true},
		{"/api/v1/browser-logs", true},
		{"/api/v1/browser-logs/batch", true},
		// Everything else is denied.
		{"/", false},
		{"/auth", false},
		{"/auth/login", false},
		{"/api/v1/admin/users", false},
		{"/apps/acme/other-app/", false},     // a different app
		{"/apps/other-tenant/notes/", false}, // another tenant's app
		{"/api/v1/tickets", false},
	}
	for _, tc := range cases {
		if got := pathAllowedForApp(tc.path, prefix); got != tc.want {
			t.Errorf("pathAllowedForApp(%q): got %v want %v", tc.path, got, tc.want)
		}
	}
}

// TestNewScopedEdgeProxy_PlatformScopeForwardsEverything: ScopePlatform yields
// the plain edge proxy — no path filtering, the historical behaviour.
func TestNewScopedEdgeProxy_PlatformScopeForwardsEverything(t *testing.T) {
	var seen []string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = io.WriteString(w, "edge-ok")
	}))
	defer edge.Close()

	h, err := newScopedEdgeProxy(Config{EdgeURL: edge.URL, ExposureScope: ScopePlatform})
	if err != nil {
		t.Fatalf("newScopedEdgeProxy: %v", err)
	}
	for _, p := range []string{"/", "/auth/login", "/api/v1/admin/users"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("platform scope %s: got %d want 200", p, rec.Code)
		}
	}
	if len(seen) != 3 {
		t.Errorf("platform scope should forward every path, edge saw %v", seen)
	}
}

// TestNewScopedEdgeProxy_AppScopeFiltersPaths: ScopeApp forwards ONLY the
// designated app subtree + platform-API subset; everything else is 404 at the
// connector and the edge never sees it.
func TestNewScopedEdgeProxy_AppScopeFiltersPaths(t *testing.T) {
	var seen []string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = io.WriteString(w, "edge-ok")
	}))
	defer edge.Close()

	h, err := newScopedEdgeProxy(Config{
		EdgeURL:       edge.URL,
		ExposureScope: ScopeApp,
		AppPathPrefix: "/apps/acme/notes/",
	})
	if err != nil {
		t.Fatalf("newScopedEdgeProxy: %v", err)
	}

	// In-scope paths reach the edge.
	for _, p := range []string{"/apps/acme/notes/", "/apps/acme/notes/x.js", "/api/v1/apps/notes/data", "/api/v1/browser-logs"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("in-scope %s: got %d want 200 (body=%q)", p, rec.Code, rec.Body.String())
		}
	}
	// Out-of-scope paths are 404'd AT THE CONNECTOR.
	for _, p := range []string{"/", "/auth/login", "/api/v1/admin/users", "/apps/other/app/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("out-of-scope %s: got %d want 404", p, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "not_in_app_scope") {
			t.Errorf("out-of-scope %s: body should be E_NOT_IN_APP_SCOPE, got %q", p, rec.Body.String())
		}
	}
	// The edge must NEVER have seen an out-of-scope path.
	for _, p := range seen {
		if !pathAllowedForApp(p, "/apps/acme/notes/") {
			t.Errorf("SCOPE LEAK: edge saw out-of-scope path %q", p)
		}
	}
}

// TestNewScopedEdgeProxy_AppScopeWithoutPrefixIsRejected: ScopeApp with no app
// designated must FAIL rather than silently fall through to whole-platform.
func TestNewScopedEdgeProxy_AppScopeWithoutPrefixIsRejected(t *testing.T) {
	for _, prefix := range []string{"", "/"} {
		_, err := newScopedEdgeProxy(Config{
			EdgeURL:       "http://edge.local",
			ExposureScope: ScopeApp,
			AppPathPrefix: prefix,
		})
		if err == nil {
			t.Errorf("newScopedEdgeProxy(app scope, prefix=%q): expected an error", prefix)
		}
	}
}

// TestManager_EnableScopedRecordsScope: a Manager enabled with ScopeApp
// reports the scope + app path in its Status snapshot.
func TestManager_EnableScopedRecordsScope(t *testing.T) {
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer edge.Close()

	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{
		AuthKey:       "k",
		EdgeURL:       edge.URL,
		ExposureScope: ScopeApp,
		AppPathPrefix: "/apps/acme/notes/",
	}).WithFunneler(func() Funneler { return fake })

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())

	st := m.Status()
	if st.ExposureScope != ScopeApp {
		t.Errorf("Status scope: got %q want app", st.ExposureScope)
	}
	if st.AppPathPrefix != "/apps/acme/notes/" {
		t.Errorf("Status app path: got %q", st.AppPathPrefix)
	}
}

// TestManager_EnableAppScopeNoPrefixFails: enabling with ScopeApp and no app
// designated fails — the misconfiguration must not expose the whole platform.
func TestManager_EnableAppScopeNoPrefixFails(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{AuthKey: "k", EdgeURL: "http://edge.local", ExposureScope: ScopeApp}).
		WithFunneler(func() Funneler { return fake })
	if err := m.Enable(context.Background()); err == nil {
		t.Error("Enable with app scope and no prefix: expected an error")
	}
	if st := m.Status(); st.Running || st.Enabled {
		t.Errorf("after a failed scoped Enable: want fully down, got %+v", st)
	}
}

// ─── Feature C: interactive auth ─────────────────────────────────────────

// fakeAuthFunneler is a fake that implements both Funneler and
// InteractiveAuthenticator for testing the interactive-auth path.
type fakeAuthFunneler struct {
	fakeFunneler
	mu            sync.Mutex
	beganAuth     bool
	authURL       string
	authenticated bool
}

func (f *fakeAuthFunneler) BeginAuth(_ context.Context, _ Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beganAuth = true
	f.authURL = "https://login.tailscale.com/a/test-canary"
	return nil
}

func (f *fakeAuthFunneler) AuthSnapshot(_ context.Context) AuthState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authenticated {
		return AuthState{Authenticated: true, BackendState: "Running"}
	}
	return AuthState{InProgress: true, AuthURL: f.authURL, BackendState: "NeedsLogin"}
}

func (f *fakeAuthFunneler) finishAuth() {
	f.mu.Lock()
	f.authenticated = true
	f.mu.Unlock()
}

// TestManager_InteractiveAuthFlow: BeginInteractiveAuth surfaces a login URL;
// AuthSnapshot reports in-progress then authenticated; Enable then promotes
// the authenticated funneler.
func TestManager_InteractiveAuthFlow(t *testing.T) {
	fake := &fakeAuthFunneler{
		fakeFunneler: fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"},
	}
	m := NewManager(Config{EdgeURL: "http://edge.local"}).
		WithFunneler(func() Funneler { return fake })

	// Begin the interactive login.
	if err := m.BeginInteractiveAuth(context.Background()); err != nil {
		t.Fatalf("BeginInteractiveAuth: %v", err)
	}
	auth := m.AuthSnapshot(context.Background())
	if !auth.InProgress || auth.Authenticated {
		t.Errorf("before browser auth: want in-progress, got %+v", auth)
	}
	if auth.AuthURL != "https://login.tailscale.com/a/test-canary" {
		t.Errorf("auth URL not surfaced, got %q", auth.AuthURL)
	}

	// Enabling before the user finishes must fail with ErrAuthIncomplete.
	if err := m.Enable(context.Background()); err != ErrAuthIncomplete {
		t.Errorf("Enable before auth done: got %v want ErrAuthIncomplete", err)
	}

	// The user completes the browser authorization.
	fake.finishAuth()
	auth = m.AuthSnapshot(context.Background())
	if auth.InProgress || !auth.Authenticated {
		t.Errorf("after browser auth: want authenticated, got %+v", auth)
	}

	// Enable now promotes the authenticated funneler.
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable after auth done: %v", err)
	}
	defer m.Disable(context.Background())
	if st := m.Status(); !st.Running {
		t.Errorf("after Enable: want running, got %+v", st)
	}
}

// TestManager_BeginInteractiveAuthUnsupported: a Funneler that does not
// implement InteractiveAuthenticator yields ErrInteractiveAuthUnsupported.
func TestManager_BeginInteractiveAuthUnsupported(t *testing.T) {
	m := NewManager(Config{EdgeURL: "http://edge.local"}).
		WithFunneler(func() Funneler { return &fakeFunneler{} })
	if err := m.BeginInteractiveAuth(context.Background()); err != ErrInteractiveAuthUnsupported {
		t.Errorf("BeginInteractiveAuth: got %v want ErrInteractiveAuthUnsupported", err)
	}
}

// TestManager_AuthSnapshotNoLoginInProgress: AuthSnapshot with no interactive
// login active returns a zero AuthState.
func TestManager_AuthSnapshotNoLoginInProgress(t *testing.T) {
	m := NewManager(Config{EdgeURL: "http://edge.local"})
	auth := m.AuthSnapshot(context.Background())
	if auth.InProgress || auth.Authenticated || auth.AuthURL != "" {
		t.Errorf("no login in progress: want zero AuthState, got %+v", auth)
	}
}

// TestAuthState_NoSecretFields: AuthState carries a login URL but never an
// auth key — structural guard mirroring TestState_HasNoSecretShapedField.
func TestAuthState_NoSecretFields(t *testing.T) {
	s := AuthState{
		InProgress:   true,
		AuthURL:      "https://login.tailscale.com/a/x",
		BackendState: "NeedsLogin",
	}
	js := mustJSON(t, s)
	for _, forbidden := range []string{"authkey", "auth_key", "tskey", "tsAuthKey", "secret"} {
		if strings.Contains(strings.ToLower(js), strings.ToLower(forbidden)) {
			t.Errorf("AuthState JSON %q contains forbidden token %q", js, forbidden)
		}
	}
}

// ─── Access mode: funnel (public) vs tailnet (private) ───────────────────

// TestManager_EnableFunnelModeDefault: a Manager enabled with no access mode
// set defaults to AccessFunnel and reports it — zero behaviour change.
func TestManager_EnableFunnelModeDefault(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := newTestManager(t, "http://edge.local", fake) // Config has no AccessMode

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())

	if st := m.Status(); st.AccessMode != AccessFunnel {
		t.Errorf("default access mode: Status got %q want funnel", st.AccessMode)
	}
	if got := fake.observedCfg().AccessMode; NormalizeAccessMode(got) != AccessFunnel {
		t.Errorf("funneler observed access mode %q, want funnel", got)
	}
}

// TestManager_EnableTailnetModeRecordsMode: a Manager enabled with
// AccessTailnet reports it in Status and passes it to the funneler so the
// tsnet layer can pick ListenTLS instead of ListenFunnel.
func TestManager_EnableTailnetModeRecordsMode(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{
		AuthKey:    "k",
		EdgeURL:    "http://edge.local",
		AccessMode: AccessTailnet,
	}).WithFunneler(func() Funneler { return fake })

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())

	if st := m.Status(); st.AccessMode != AccessTailnet {
		t.Errorf("Status access mode: got %q want tailnet", st.AccessMode)
	}
	if got := fake.observedCfg().AccessMode; got != AccessTailnet {
		t.Errorf("funneler observed access mode %q, want tailnet", got)
	}
}

// TestManager_AccessModeClearedOnDisable: Disable clears the running access
// mode so Status() does not strand a stale value.
func TestManager_AccessModeClearedOnDisable(t *testing.T) {
	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{AuthKey: "k", EdgeURL: "http://edge.local", AccessMode: AccessTailnet}).
		WithFunneler(func() Funneler { return fake })

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if err := m.Disable(context.Background()); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if st := m.Status(); st.AccessMode != "" {
		t.Errorf("after Disable: access mode should be cleared, got %q", st.AccessMode)
	}
}

// TestManager_AccessModeComposesWithExposureScope: the access mode and the
// exposure scope are INDEPENDENT axes — tailnet access + app scope must both
// hold at once, and the scoped reverse proxy must still filter paths.
func TestManager_AccessModeComposesWithExposureScope(t *testing.T) {
	var seen []string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = io.WriteString(w, "edge-ok")
	}))
	defer edge.Close()

	fake := &fakeFunneler{publicURL: "https://x.ts.net", tailnet: "x.ts.net"}
	m := NewManager(Config{
		AuthKey:       "k",
		EdgeURL:       edge.URL,
		AccessMode:    AccessTailnet,
		ExposureScope: ScopeApp,
		AppPathPrefix: "/apps/acme/notes/",
	}).WithFunneler(func() Funneler { return fake })

	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable (tailnet + app scope): %v", err)
	}
	defer m.Disable(context.Background())

	st := m.Status()
	if st.AccessMode != AccessTailnet {
		t.Errorf("access mode: got %q want tailnet", st.AccessMode)
	}
	if st.ExposureScope != ScopeApp {
		t.Errorf("exposure scope: got %q want app", st.ExposureScope)
	}
	if st.AppPathPrefix != "/apps/acme/notes/" {
		t.Errorf("app path prefix: got %q", st.AppPathPrefix)
	}

	// The scoped reverse proxy must still filter paths in tailnet mode: an
	// in-scope path reaches the edge, an out-of-scope one is 404'd.
	addr := waitForAddr(t, fake)
	cl := &http.Client{Timeout: 5 * time.Second}

	resp, err := getWithHost(cl, "http://"+addr+"/apps/acme/notes/index.html", fake.publicHostForTest())
	if err != nil {
		t.Fatalf("in-scope request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("in-scope path: got %d want 200", resp.StatusCode)
	}

	resp, err = getWithHost(cl, "http://"+addr+"/auth/login", fake.publicHostForTest())
	if err != nil {
		t.Fatalf("out-of-scope request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("out-of-scope path: got %d want 404", resp.StatusCode)
	}
	if !strings.Contains(string(body), "not_in_app_scope") {
		t.Errorf("out-of-scope body: got %q want E_NOT_IN_APP_SCOPE", string(body))
	}
	for _, p := range seen {
		if !pathAllowedForApp(p, "/apps/acme/notes/") {
			t.Errorf("SCOPE LEAK in tailnet mode: edge saw out-of-scope path %q", p)
		}
	}
}

// TestState_AccessModeNoSecretShapedField: the access-mode addition must not
// give State a secret-shaped field.
func TestState_AccessModeNoSecretShapedField(t *testing.T) {
	s := State{
		Enabled: true, Running: true, PublicURL: "https://x.ts.net",
		Provider: Provider, Tailnet: "x.ts.net", AccessMode: AccessTailnet,
	}
	js := mustJSON(t, s)
	for _, forbidden := range []string{"authkey", "auth_key", "secret", "token", "tskey"} {
		if strings.Contains(strings.ToLower(js), forbidden) {
			t.Errorf("State JSON %q contains forbidden token %q", js, forbidden)
		}
	}
}

// waitForAddr polls the fake funneler until its listener has an address,
// then returns it. The reverse-proxy server binds in a goroutine.
func waitForAddr(t *testing.T, f *fakeFunneler) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a := f.addr(); a != "" {
			return a
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("fake funneler listener never bound")
	return ""
}

// mustJSON marshals v or fails the test. Local helper.
func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// getWithHost issues a GET whose Host header is the node's public name, as a
// request arriving over the Funnel would (the Host guard refuses any other).
func getWithHost(cl *http.Client, rawURL, host string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	return cl.Do(req)
}

func (f *fakeFunneler) publicHostForTest() string { return hostOf(f.publicURL) }
