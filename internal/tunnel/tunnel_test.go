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

	mu      sync.Mutex
	ln      net.Listener
	closed  bool
	started bool
}

func (f *fakeFunneler) Start(_ context.Context, _ Config) (string, string, net.Listener, error) {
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
	f.mu.Unlock()
	return f.publicURL, f.tailnet, ln, nil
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

// TestManager_EnableNotConfigured: without an auth key (or edge URL) Enable
// fails fast with ErrNotConfigured and never touches the funneler.
func TestManager_EnableNotConfigured(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"no auth key", Config{EdgeURL: "http://edge.local"}},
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
		})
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
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/x")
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
