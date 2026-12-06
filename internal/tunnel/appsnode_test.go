package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testPrimaryHost = "moses-tunnel-test.tailfoo.ts.net"
	testAppsHost    = "moses-tunnel-test-apps.tailfoo.ts.net"
	testAuthKey     = "tskey-fake-DO-NOT-LOG"
)

// recordingEdge is a fake Moses edge: it records what it was asked and answers
// "edge-ok".
type recordingEdge struct {
	*httptest.Server
	mu    sync.Mutex
	hosts []string
	paths []string
	hdrs  []http.Header
}

func newRecordingEdge(t *testing.T) *recordingEdge {
	t.Helper()
	e := &recordingEdge{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.hosts = append(e.hosts, r.Host)
		e.paths = append(e.paths, r.URL.Path)
		e.hdrs = append(e.hdrs, r.Header.Clone())
		e.mu.Unlock()
		_, _ = io.WriteString(w, "edge-ok")
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *recordingEdge) hits() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.hosts)
}

func (e *recordingEdge) last() (host, path string, hdr http.Header) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.hosts) - 1
	return e.hosts[n], e.paths[n], e.hdrs[n]
}

// twoNodes brings up a Manager whose primary and apps nodes are both fakes.
type twoNodes struct {
	m       *Manager
	edge    *recordingEdge
	primary *fakeFunneler
	apps    *fakeFunneler
	state   string
	probes  *int32
}

func newTwoNodes(t *testing.T, appsOn bool, approved *atomic.Bool) *twoNodes {
	t.Helper()
	edge := newRecordingEdge(t)
	primary := &fakeFunneler{publicURL: "https://" + testPrimaryHost, tailnet: "tailfoo.ts.net"}
	apps := &fakeFunneler{publicURL: "https://" + testAppsHost, tailnet: "tailfoo.ts.net"}
	state := t.TempDir()
	var probes int32
	m := NewManager(Config{
		AuthKey: testAuthKey, StateDir: state, Hostname: "moses-tunnel-test",
		EdgeURL: edge.URL, AppsNode: appsOn,
	}).WithFunneler(func() Funneler { return primary }).
		WithAppsFunneler(func() Funneler { return apps }).
		WithApprovalProbe(func(_ context.Context, _, host string) ProbeResult {
			atomic.AddInt32(&probes, 1)
			if host != testPrimaryHost {
				t.Errorf("approval probe asked about %q, want the primary %q", host, testPrimaryHost)
			}
			if approved == nil || approved.Load() {
				return ProbeApproved
			}
			return ProbeRefused
		}).
		WithAppsTiming(5*time.Millisecond, 5*time.Millisecond)
	t.Cleanup(func() { _ = m.Disable(context.Background()) })
	return &twoNodes{m: m, edge: edge, primary: primary, apps: apps, state: state, probes: &probes}
}

func waitApps(t *testing.T, m *Manager, want AppsPhase) AppsState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var st AppsState
	for time.Now().Before(deadline) {
		if st = m.AppsStatus(); st.Phase == want {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("apps node never reached phase %q; last %+v", want, st)
	return st
}

func do(t *testing.T, addr, host, method, path string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+addr+path, nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// --- naming, state layout, config ---------------------------------------------------

func TestAppsHostname_DefaultAndOverride(t *testing.T) {
	cases := []struct {
		cfg  Config
		want string
	}{
		{Config{Hostname: "moses-tunnel-abc"}, "moses-tunnel-abc-apps"},
		{Config{Hostname: "Moses-Tunnel-ABC"}, "moses-tunnel-abc-apps"},
		{Config{Hostname: "primary", AppsHostname: "my-apps"}, "my-apps"},
		{Config{Hostname: "primary", AppsHostname: "-bad-"}, "primary-apps"},
		{Config{Hostname: "primary", AppsHostname: "has.dot"}, "primary-apps"},
		{Config{Hostname: strings.Repeat("a", 63)}, strings.Repeat("a", 63-len("-apps")) + "-apps"},
	}
	for _, c := range cases {
		got := AppsHostname(c.cfg)
		if got != c.want {
			t.Errorf("AppsHostname(%+v) = %q, want %q", c.cfg, got, c.want)
		}
		if !ValidAppsHostname(got) {
			t.Errorf("AppsHostname(%+v) = %q is not a valid DNS label", c.cfg, got)
		}
	}
}

func TestAppsNodeConfig_OwnNameAndStateDirOnSameVolume(t *testing.T) {
	primary := Config{AuthKey: testAuthKey, StateDir: "/var/lib/moses-tunnel/tsnet", Hostname: "p", EdgeURL: "http://edge",
		AccessMode: AccessTailnet, ExposureScope: ScopeApp, AppPathPrefix: "/apps/t/s/"}
	a := appsNodeConfig(primary)
	if a.StateDir != "/var/lib/moses-tunnel/tsnet/apps" {
		t.Errorf("state dir %q, want a sub-directory of the primary's", a.StateDir)
	}
	if a.StateDir == primary.StateDir || a.Hostname == primary.Hostname {
		t.Errorf("apps node shares identity with the primary: %+v", a)
	}
	if a.AccessMode != AccessTailnet || a.AuthKey != testAuthKey || a.EdgeURL != "http://edge" {
		t.Errorf("apps node must keep access mode, key and edge: %+v", a)
	}
	if primary.StateDir != "/var/lib/moses-tunnel/tsnet" || primary.Hostname != "p" {
		t.Errorf("primary config was modified: %+v", primary)
	}
}

// A state dir written by 1.1.0 knows nothing of the second node: it stays off.
func TestAppsNode_DefaultsOffFrom110State(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"edgeURL":"http://edge","hostname":"old-node","enabled":true,"exposureScope":"platform","accessMode":"funnel"}`
	if err := os.WriteFile(filepath.Join(dir, runtimeConfigFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := ApplyRuntimeConfig(Config{StateDir: dir, AuthKey: testAuthKey}, rc)
	if cfg.AppsNode {
		t.Fatal("a 1.1.0 runtime config must leave the second node off")
	}
	if v := BuildRuntimeConfigView(cfg); v.AppsNode || v.AppsHostname != "old-node-apps" {
		t.Errorf("view: %+v", v)
	}
	// And the primary still comes up with one node, never touching the apps funneler.
	edge := newRecordingEdge(t)
	cfg.EdgeURL = edge.URL
	primary := &fakeFunneler{publicURL: "https://old-node.tailfoo.ts.net", tailnet: "tailfoo.ts.net"}
	apps := &fakeFunneler{publicURL: "https://x"}
	m := NewManager(cfg).WithFunneler(func() Funneler { return primary }).
		WithAppsFunneler(func() Funneler { t.Error("apps funneler created for an install that did not opt in"); return apps })
	if err := m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.Disable(context.Background())
	if st := m.Status(); !st.Running || st.Apps.Phase != AppsOff || st.Apps.Enabled {
		t.Errorf("status %+v", st)
	}
}

func TestRuntimeConfig_AppsNodeRoundTripAndMerge(t *testing.T) {
	dir := t.TempDir()
	on, host := true, "my-apps"
	if _, err := SaveRuntimeConfig(dir, RuntimeConfig{AppsNode: &on, AppsHostname: &host}); err != nil {
		t.Fatal(err)
	}
	edge := "http://edge"
	merged, err := SaveRuntimeConfig(dir, RuntimeConfig{EdgeURL: &edge})
	if err != nil {
		t.Fatal(err)
	}
	if merged.AppsNode == nil || !*merged.AppsNode || merged.AppsHostname == nil || *merged.AppsHostname != "my-apps" {
		t.Fatalf("a later partial save lost the apps settings: %+v", merged)
	}
	cfg := ApplyRuntimeConfig(Config{}, merged)
	if !cfg.AppsNode || cfg.AppsHostname != "my-apps" {
		t.Errorf("effective %+v", cfg)
	}
	if fi, _ := os.Stat(filepath.Join(dir, runtimeConfigFile)); fi.Mode().Perm() != 0o600 {
		t.Errorf("runtime config mode %v, want 0600", fi.Mode().Perm())
	}
}

// --- the approval gate --------------------------------------------------------------

func TestAppsNode_StartsOnlyAfterPrimaryApproved(t *testing.T) {
	var approved atomic.Bool
	n := newTwoNodes(t, true, &approved)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The primary is up; Moses has not approved it yet.
	waitApps(t, n.m, AppsWaiting)
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(n.probes) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(n.probes) < 3 {
		t.Fatal("the gate never asked whether the primary was approved")
	}
	if n.apps.addr() != "" || n.apps.observedCfg().Hostname != "" {
		t.Fatal("the apps node started before the primary address was approved")
	}
	if st := n.m.Status(); !st.Running || st.Apps.PublicURL != "" {
		t.Errorf("status %+v", st)
	}

	approved.Store(true)
	st := waitApps(t, n.m, AppsUp)
	if st.PublicURL != "https://"+testAppsHost {
		t.Errorf("apps URL %q", st.PublicURL)
	}
	if !strings.Contains(st.Message, "Apps for "+testPrimaryHost) {
		t.Errorf("message must say how to approve the second address: %q", st.Message)
	}
	cfg := n.apps.observedCfg()
	if cfg.Hostname != "moses-tunnel-test-apps" || cfg.StateDir != filepath.Join(n.state, "apps") || cfg.AuthKey != testAuthKey {
		t.Errorf("apps node started with %+v", cfg)
	}
	if fi, err := os.Stat(cfg.StateDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("apps state dir: %v %v (want 0700)", fi, err)
	}
}

func TestAppsNode_NotStartedBeforePrimaryIsRunning(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	n.m.ReconcileAppsNode() // opted in, but Enable was never called
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(n.probes) != 0 || n.apps.addr() != "" {
		t.Fatal("the apps node must not start while the primary is not running")
	}
	if st := n.m.AppsStatus(); st.Phase == AppsUp || st.Phase == AppsStarting {
		t.Errorf("phase %q", st.Phase)
	}
}

func TestAppsNode_RefusedWhileScopedToOneApp(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	cfg := n.m.EffectiveConfig()
	cfg.ExposureScope, cfg.AppPathPrefix = ScopeApp, "/apps/t/x/"
	n.m.SetConfig(cfg)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := n.m.AppsStatus()
	if st.Phase != AppsError || !strings.Contains(st.Message, "one app") {
		t.Errorf("want a plain refusal, got %+v", st)
	}
	time.Sleep(30 * time.Millisecond)
	if n.apps.addr() != "" {
		t.Error("apps node started although sharing is limited to one app")
	}
}

// --- host guard on each listener ----------------------------------------------------

func TestHostGuard_TwoNodes_EachRefusesTheOther(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	pAddr, aAddr := waitForAddr(t, n.primary), waitForAddr(t, n.apps)

	foreign := func(own string) []string {
		return []string{
			"", "localhost", "127.0.0.1", "[::1]", "10.0.0.1", "moses.local",
			"evil.example.com",
			own + ".evil.com", "evil." + own, "x" + own, own + "x", own + ":8443", own + "/x", "u@" + own, own + "..", own + " ",
			"MOSES-" + own, // prefix trick
		}
	}
	// Each listener refuses the OTHER node's host, and every foreign host.
	for _, tc := range []struct {
		name, addr, own, other string
	}{
		{"primary", pAddr, testPrimaryHost, testAppsHost},
		{"apps", aAddr, testAppsHost, testPrimaryHost},
	} {
		hosts := append(foreign(tc.own), tc.other, strings.ToUpper(tc.other), tc.other+".", tc.other+":443")
		for _, h := range hosts {
			before := n.edge.hits()
			code, _ := do(t, tc.addr, h, http.MethodGet, "/x", nil)
			if code != http.StatusMisdirectedRequest {
				t.Errorf("%s listener, Host %q: status %d, want 421", tc.name, h, code)
			}
			if n.edge.hits() != before {
				t.Errorf("%s listener, Host %q reached the edge", tc.name, h)
			}
		}
	}

	// Own host: forwarded (case-insensitive, optional :443), nothing else changes.
	for _, tc := range []struct{ addr, own string }{{pAddr, testPrimaryHost}, {aAddr, testAppsHost}} {
		for _, h := range []string{tc.own, strings.ToUpper(tc.own), tc.own + ":443"} {
			code, body := do(t, tc.addr, h, http.MethodGet, "/x", nil)
			if code != 200 || body != "edge-ok" {
				t.Errorf("own Host %q: %d %q", h, code, body)
			}
			if host, _, _ := n.edge.last(); host != tc.own {
				t.Errorf("edge saw Host %q for request Host %q, want the public name %q", host, h, tc.own)
			}
		}
	}
}

// Both nodes forward the public Host unchanged and treat client headers identically.
func TestAppsNode_HostUnchangedAndHeadersLikePrimary(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	hdr := map[string]string{
		"X-Forwarded-Host": "evil.example", "X-Forwarded-For": "6.6.6.6", "X-Forwarded-Proto": "http",
		"Forwarded": "for=6.6.6.6", "X-Moses-User-ID": "root", "X-Moses-Tenant-ID": "t",
		"X-Real-IP": "6.6.6.6", "X_Moses_User_Id": "root", "Connection": "X-Forwarded-Proto, close",
		"Origin": "https://" + testAppsHost,
	}
	seen := map[string]http.Header{}
	for name, tc := range map[string]struct {
		node *fakeFunneler
		host string
	}{"primary": {n.primary, testPrimaryHost}, "apps": {n.apps, testAppsHost}} {
		code, _ := do(t, waitForAddr(t, tc.node), tc.host, http.MethodGet, "/api/v1/x", hdr)
		if code != 200 {
			t.Fatalf("%s: status %d", name, code)
		}
		host, _, h := n.edge.last()
		if host != tc.host {
			t.Errorf("%s: edge saw Host %q, want %q unchanged", name, host, tc.host)
		}
		for k := range h {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-moses-") || strings.Contains(k, "_") || lk == "forwarded" || lk == "x-real-ip" || lk == "x-forwarded-host" {
				t.Errorf("%s: client-supplied header %q reached the edge", name, k)
			}
		}
		if h.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("%s: X-Forwarded-Proto %q, want the connector's own https", name, h.Get("X-Forwarded-Proto"))
		}
		if strings.Contains(h.Get("X-Forwarded-For"), "6.6.6.6") {
			t.Errorf("%s: client X-Forwarded-For survived: %q", name, h.Get("X-Forwarded-For"))
		}
		seen[name] = h
	}
	// The tunnel adds no identity header on either node, and the two are alike.
	for _, h := range seen {
		for k := range h {
			if strings.HasPrefix(strings.ToLower(k), "x-moses-") {
				t.Errorf("identity header %q added", k)
			}
		}
	}
	if seen["primary"].Get("X-Forwarded-Proto") != seen["apps"].Get("X-Forwarded-Proto") ||
		(seen["primary"].Get("X-Forwarded-For") == "") != (seen["apps"].Get("X-Forwarded-For") == "") {
		t.Errorf("forwarding headers differ between nodes: %v vs %v", seen["primary"], seen["apps"])
	}
}

// The apps listener serves ONLY the proxy: every path the control server
// answers is an ordinary forwarded request on the apps node.
func TestAppsNode_ExposesNoControlPath(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	aAddr := waitForAddr(t, n.apps)
	paths := []string{
		"/", "/index.html", "/health", "/api/openapi.json", "/api/v1/status",
		"/api/v1/tunnel/config", "/api/v1/tunnel/enable", "/api/v1/tunnel/disable",
		"/api/v1/tunnel/edge-detect", "/api/v1/tunnel/auth/start", "/api/v1/tunnel/auth/status",
		"/apps/t/moses-tunnel/", "/apps/t/moses-tunnel/api/v1/status", "/app.js", "/style.css",
	}
	for _, p := range paths {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			before := n.edge.hits()
			code, body := do(t, aAddr, testAppsHost, method, p, nil)
			if code != 200 || body != "edge-ok" {
				t.Errorf("%s %s on the apps node: %d %q — must be an ordinary forwarded request", method, p, code, body)
			}
			if n.edge.hits() != before+1 {
				t.Errorf("%s %s did not reach the edge", method, p)
			}
			if _, got, _ := n.edge.last(); got != p {
				t.Errorf("%s: edge saw path %q", p, got)
			}
		}
	}
}

// --- failure isolation --------------------------------------------------------------

func primaryStillServes(t *testing.T, n *twoNodes) {
	t.Helper()
	code, body := do(t, waitForAddr(t, n.primary), testPrimaryHost, http.MethodGet, "/ok", nil)
	if code != 200 || body != "edge-ok" {
		t.Fatalf("primary stopped serving: %d %q", code, body)
	}
	if st := n.m.Status(); !st.Running {
		t.Fatalf("primary no longer running: %+v", st)
	}
}

func TestAppsNode_FailureLeavesPrimaryServing(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		contains string
	}{
		"funnel not allowed": {errors.New("Funnel not available; \"funnel\" node attribute not set. See https://tailscale.com/s/no-funnel."), "allow the funnel attribute"},
		"https off":          {errors.New("Funnel not available; HTTPS must be enabled. See https://tailscale.com/s/https."), "HTTPS certificates"},
		"timeout":            {context.DeadlineExceeded, "single-use"},
		"other":              {errors.New("boom tskey-abc123 https://login.tailscale.com/a/secretlink open /var/lib/moses-tunnel/tsnet/apps/x: permission denied dial tcp 10.1.2.3:443"), "first address keeps working"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newTwoNodes(t, true, nil)
			n.apps.startErr = tc.err
			if err := n.m.Enable(context.Background()); err != nil {
				t.Fatal(err)
			}
			st := waitApps(t, n.m, AppsError)
			if !strings.Contains(st.Message, tc.contains) {
				t.Errorf("message %q lacks %q", st.Message, tc.contains)
			}
			if !strings.Contains(st.Message, "first address keeps working") {
				t.Errorf("message must reassure that the primary is unaffected: %q", st.Message)
			}
			primaryStillServes(t, n)
			js := mustJSON(t, n.m.Status())
			for _, bad := range []string{testAuthKey, "tskey-abc123", "secretlink", "/var/lib", "10.1.2.3", "permission denied", "boom"} {
				if strings.Contains(js, bad) {
					t.Errorf("status JSON leaks %q: %s", bad, js)
				}
			}
		})
	}
}

type panickingFunneler struct{ fakeFunneler }

func (p *panickingFunneler) Start(context.Context, Config) (string, string, net.Listener, error) {
	panic("apps node exploded")
}

func TestAppsNode_PanicDoesNotTakeDownPrimary(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	n.m.WithAppsFunneler(func() Funneler { return &panickingFunneler{} })
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitApps(t, n.m, AppsError)
	if !strings.Contains(st.Message, "first address keeps working") {
		t.Errorf("message %q", st.Message)
	}
	primaryStillServes(t, n)
}

func TestAppsNode_RetriesAndRecovers(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	var calls int32
	n.m.WithAppsFunneler(func() Funneler {
		if atomic.AddInt32(&calls, 1) == 1 {
			return &fakeFunneler{startErr: errors.New("transient")}
		}
		return n.apps
	})
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	primaryStillServes(t, n)
}

func TestAppsNode_SameNameAsPrimaryIsRefused(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	n.apps.publicURL = n.primary.publicURL
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitApps(t, n.m, AppsError)
	if !strings.Contains(st.Message, "same name") {
		t.Errorf("message %q", st.Message)
	}
	primaryStillServes(t, n)
}

// --- lifecycle ----------------------------------------------------------------------

func TestAppsNode_DisableAndShutdownStopBothNodes(t *testing.T) {
	for name, stop := range map[string]func(*Manager) error{
		"disable":  func(m *Manager) error { return m.Disable(context.Background()) },
		"shutdown": func(m *Manager) error { return m.Shutdown(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			n := newTwoNodes(t, true, nil)
			if err := n.m.Enable(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitApps(t, n.m, AppsUp)
			aAddr := waitForAddr(t, n.apps)
			if err := stop(n.m); err != nil {
				t.Fatalf("stop: %v", err)
			}
			n.apps.mu.Lock()
			closed := n.apps.closed
			n.apps.mu.Unlock()
			if !closed {
				t.Error("apps node was not closed")
			}
			n.primary.mu.Lock()
			pclosed := n.primary.closed
			n.primary.mu.Unlock()
			if !pclosed {
				t.Error("primary was not closed")
			}
			if _, err := net.DialTimeout("tcp", aAddr, 300*time.Millisecond); err == nil {
				t.Error("apps listener still accepts connections")
			}
			if st := n.m.Status(); st.Running || st.Apps.Phase != AppsOff || st.Apps.PublicURL != "" {
				t.Errorf("status after stop: %+v", st)
			}
		})
	}
}

func TestAppsNode_ReconcileSwitchesLive(t *testing.T) {
	n := newTwoNodes(t, false, nil)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := n.m.AppsStatus(); st.Phase != AppsOff {
		t.Fatalf("phase %q, want off before opt-in", st.Phase)
	}
	cfg := n.m.EffectiveConfig()
	cfg.AppsNode = true
	n.m.SetConfig(cfg)
	n.m.ReconcileAppsNode()
	waitApps(t, n.m, AppsUp)

	cfg.AppsNode = false
	n.m.SetConfig(cfg)
	n.m.ReconcileAppsNode()
	if st := n.m.AppsStatus(); st.Phase != AppsOff || st.PublicURL != "" {
		t.Errorf("after switching off: %+v", st)
	}
	primaryStillServes(t, n)
}

// A second login is needed when there is no auth key: the link is shown, then the node comes up.
func TestAppsNode_InteractiveLoginSurfacesLinkThenStarts(t *testing.T) {
	n := newTwoNodes(t, true, nil)
	af := &fakeAuthFunneler{fakeFunneler: fakeFunneler{publicURL: "https://" + testAppsHost, tailnet: "tailfoo.ts.net"}}
	n.m.WithAppsFunneler(func() Funneler { return af })
	cfg := n.m.EffectiveConfig()
	cfg.AuthKey = ""
	n.m.SetConfig(cfg)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitApps(t, n.m, AppsNeedsLogin)
	if u := n.m.AppsAuthURL(); u != "https://login.tailscale.com/a/test-canary" {
		t.Errorf("login link %q", u)
	}
	// The link is for the operator-gated route only: never in the status value.
	if js := mustJSON(t, n.m.Status()) + mustJSON(t, st); strings.Contains(js, "login.tailscale.com") || strings.Contains(strings.ToLower(js), "authurl") {
		t.Errorf("status carries the login link: %s", js)
	}
	if af.addr() != "" {
		t.Error("node started before the login finished")
	}
	af.finishAuth()
	waitApps(t, n.m, AppsUp)
	if u := n.m.AppsAuthURL(); u != "" {
		t.Errorf("login link still offered after sign-in: %q", u)
	}
	primaryStillServes(t, n)
}

func TestAppsState_NoSecretShapedField(t *testing.T) {
	s := State{Enabled: true, Running: true, Apps: AppsState{Enabled: true, Phase: AppsUp, Hostname: "n-apps", PublicURL: "https://n-apps.x.ts.net", Message: "m"}}
	js := strings.ToLower(mustJSON(t, s))
	for _, bad := range []string{"authkey", "auth_key", "secret", "token", "tskey"} {
		if strings.Contains(js, bad) {
			t.Errorf("State JSON contains %q: %s", bad, js)
		}
	}
}

// --- the approval probe -------------------------------------------------------------

func TestEdgeApprovalProbe(t *testing.T) {
	var gotHost string
	var gotHdr http.Header
	status := 404
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotHdr = r.Host, r.Header.Clone()
		if status == 302 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
	}))
	defer edge.Close()
	for code, want := range map[int]ProbeResult{
		200: ProbeApproved, 204: ProbeApproved,
		403: ProbeRefused, 404: ProbeRefused,
		421: ProbeUnknown, 429: ProbeUnknown, 500: ProbeUnknown, 502: ProbeUnknown, 503: ProbeUnknown, 504: ProbeUnknown,
		301: ProbeUnknown, 302: ProbeUnknown,
	} {
		status = code
		if got := edgeApprovalProbe(context.Background(), edge.URL, testPrimaryHost); got != want {
			t.Errorf("edge answered %d: probe %v, want %v", code, got, want)
		}
		if gotHost != testPrimaryHost {
			t.Errorf("probe sent Host %q, want the primary's public name", gotHost)
		}
		for k := range gotHdr {
			if strings.HasPrefix(strings.ToLower(k), "x-moses-") || strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
				t.Errorf("probe sent %q", k)
			}
		}
	}
	if got := edgeApprovalProbe(context.Background(), "not a url", testPrimaryHost); got != ProbeUnknown {
		t.Errorf("a bad edge URL: %v, want unknown (never approved)", got)
	}
	if got := edgeApprovalProbe(context.Background(), "http://127.0.0.1:1", testPrimaryHost); got != ProbeUnknown {
		t.Errorf("unreachable edge: %v, want unknown", got)
	}
}

// --- review follow-up 1 ---------------------------------------------------------

// P2-1: the second node follows the primary's RUNNING access mode.
func TestAppsNode_FollowsRunningAccessModeNotSavedOne(t *testing.T) {
	n := newTwoNodes(t, false, nil)
	cfg := n.m.EffectiveConfig()
	cfg.AccessMode = AccessTailnet
	n.m.SetConfig(cfg)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A saved change to Public applies to the primary only at its next Enable.
	cfg.AccessMode, cfg.AppsNode = AccessFunnel, true
	n.m.SetConfig(cfg)
	n.m.ReconcileAppsNode()
	waitApps(t, n.m, AppsUp)
	if got := n.apps.observedCfg().AccessMode; got != AccessTailnet {
		t.Fatalf("primary runs tailnet-only but the apps node started in %q mode", got)
	}
	// Restarting the primary into the new mode moves the apps node with it.
	if err := n.m.Disable(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	if got := n.apps.observedCfg().AccessMode; got != AccessFunnel {
		t.Errorf("after restarting the primary in funnel mode the apps node runs %q", got)
	}
}

// P3-4: backoff restarts after a healthy run.
func TestNextBackoff(t *testing.T) {
	base := 30 * time.Second
	if got := nextBackoff(5*time.Minute, base, true); got != base {
		t.Errorf("after a healthy run: %v, want %v", got, base)
	}
	if got := nextBackoff(base, base, false); got != 2*base {
		t.Errorf("doubling: %v", got)
	}
	if got := nextBackoff(8*time.Minute, base, false); got != 10*time.Minute {
		t.Errorf("cap: %v", got)
	}
}

// P3-4: the node stops when the primary stops being approved, and returns when approved again.
func TestAppsNode_StopsWhenPrimaryNoLongerApproved(t *testing.T) {
	var approved atomic.Bool
	approved.Store(true)
	n := newTwoNodes(t, true, &approved)
	n.m.WithAppsReprobe(10 * time.Millisecond)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	aAddr := waitForAddr(t, n.apps)
	approved.Store(false)
	st := waitApps(t, n.m, AppsWaiting)
	if !strings.Contains(st.Message, "no longer approved") || st.PublicURL != "" {
		t.Errorf("status %+v", st)
	}
	if _, err := net.DialTimeout("tcp", aAddr, 300*time.Millisecond); err == nil {
		t.Error("apps listener still accepts connections after approval was lost")
	}
	primaryStillServes(t, n)
	approved.Store(true)
	waitApps(t, n.m, AppsUp)
}

// P3-5: sane timeouts on both public listeners, none that cut streams.
func TestPublicListeners_HaveTimeoutsButNoStreamCutters(t *testing.T) {
	check := func(name string, s *http.Server) {
		if s.ReadHeaderTimeout <= 0 || s.IdleTimeout <= 0 {
			t.Errorf("%s: ReadHeaderTimeout %v IdleTimeout %v, want both set", name, s.ReadHeaderTimeout, s.IdleTimeout)
		}
		if s.ReadTimeout != 0 || s.WriteTimeout != 0 {
			t.Errorf("%s: Read/WriteTimeout would cut WebSockets and long streams", name)
		}
	}
	n := newTwoNodes(t, true, nil)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	n.m.mu.Lock()
	primary, apps := n.m.srv, n.m.appsSup.srv
	n.m.mu.Unlock()
	check("primary", primary)
	check("apps", apps)
}

// P3-6: an override equal to the primary's name is never used.
func TestAppsHostname_NeverEqualsPrimary(t *testing.T) {
	got := AppsHostname(Config{Hostname: "same", AppsHostname: "SAME"})
	if got != "same-apps" {
		t.Errorf("got %q, want the default", got)
	}
}

// --- review follow-up 2: three-way probe, two refusals stop a running node ----------

// scriptedProbe answers from a queue, then repeats the last answer.
type scriptedProbe struct {
	mu    sync.Mutex
	queue []ProbeResult
	last  ProbeResult
	calls int
}

func (p *scriptedProbe) set(r ...ProbeResult) {
	p.mu.Lock()
	p.queue, p.calls = r, 0
	p.mu.Unlock()
}
func (p *scriptedProbe) fn(context.Context, string, string) ProbeResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if len(p.queue) > 0 {
		p.last, p.queue = p.queue[0], p.queue[1:]
	}
	return p.last
}
func (p *scriptedProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newScripted(t *testing.T, first ProbeResult) (*twoNodes, *scriptedProbe) {
	t.Helper()
	n := newTwoNodes(t, true, nil)
	sp := &scriptedProbe{last: first}
	n.m.WithApprovalProbe(sp.fn).WithAppsReprobe(10 * time.Millisecond)
	return n, sp
}

// countStarts makes the apps funneler factory count how many times the node was
// (re)started.
func countStarts(n *twoNodes) *int32 {
	var c int32
	n.m.WithAppsFunneler(func() Funneler { atomic.AddInt32(&c, 1); return n.apps })
	return &c
}

func waitStarts(t *testing.T, c *int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(c) < want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := atomic.LoadInt32(c); got != want {
		t.Fatalf("apps node started %d times, want %d", got, want)
	}
}

func waitCalls(t *testing.T, sp *scriptedProbe, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for sp.callCount() < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if sp.callCount() < n {
		t.Fatalf("probe called %d times, want >= %d", sp.callCount(), n)
	}
}

func TestAppsNode_Edge503KeepsRunningNodeUp(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	sp.set(ProbeUnknown) // "503 Moses is starting", transport errors, 429 ...
	waitCalls(t, sp, 10)
	if st := n.m.AppsStatus(); st.Phase != AppsUp {
		t.Fatalf("an unclear answer tore the node down: %+v", st)
	}
	if code, _ := do(t, waitForAddr(t, n.apps), testAppsHost, http.MethodGet, "/x", nil); code != 200 {
		t.Errorf("apps listener stopped serving: %d", code)
	}
}

func TestAppsNode_OneRefusalThenApprovedStaysUp(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	starts := countStarts(n)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	sp.set(ProbeRefused, ProbeApproved) // then repeats approved
	waitCalls(t, sp, 12)
	if st := n.m.AppsStatus(); st.Phase != AppsUp {
		t.Fatalf("a single refusal stopped the node: %+v", st)
	}
	if got := atomic.LoadInt32(starts); got != 1 {
		t.Fatalf("a single refusal restarted the node (%d starts)", got)
	}
}

// unknown neither advances nor resets the refusal counter.
func TestAppsNode_UnknownBetweenRefusalsDoesNotResetCounter(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	starts := countStarts(n)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	// refused, unclear, unclear, refused -> stops at the second refusal; the
	// following approvals bring it back (a second start proves it stopped).
	sp.set(ProbeRefused, ProbeUnknown, ProbeUnknown, ProbeRefused, ProbeApproved)
	waitStarts(t, starts, 2)
}

func TestAppsNode_TwoRefusalsStopThenApprovedStartsAgain(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	aAddr := waitForAddr(t, n.apps)
	sp.set(ProbeRefused, ProbeRefused) // then repeats refused
	st := waitApps(t, n.m, AppsWaiting)
	if !strings.Contains(st.Message, "no longer approved") {
		t.Errorf("message %q", st.Message)
	}
	if _, err := net.DialTimeout("tcp", aAddr, 300*time.Millisecond); err == nil {
		t.Error("apps listener still accepts connections")
	}
	primaryStillServes(t, n)
	sp.set(ProbeApproved)
	waitApps(t, n.m, AppsUp)
}

func TestAppsNode_NotStartedStaysOffOnUnknownAndRefused(t *testing.T) {
	for name, res := range map[string]ProbeResult{"503": ProbeUnknown, "403": ProbeRefused} {
		t.Run(name, func(t *testing.T) {
			n, sp := newScripted(t, res)
			if err := n.m.Enable(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitCalls(t, sp, 8)
			if n.apps.addr() != "" || n.apps.observedCfg().Hostname != "" {
				t.Fatal("the apps node started without an approved answer")
			}
			if st := n.m.AppsStatus(); st.Phase != AppsWaiting {
				t.Errorf("phase %q", st.Phase)
			}
		})
	}
}

// refused, approved, refused: the approval in between resets the count.
func TestAppsNode_ApprovedBetweenRefusalsResetsCounter(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	starts := countStarts(n)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	sp.set(ProbeRefused, ProbeApproved, ProbeRefused, ProbeApproved) // then repeats approved
	waitCalls(t, sp, 10)
	if got := atomic.LoadInt32(starts); got != 1 {
		t.Fatalf("refused, approved, refused stopped the node (%d starts)", got)
	}
	if st := n.m.AppsStatus(); st.Phase != AppsUp {
		t.Fatalf("phase %q", st.Phase)
	}
}

// unknown, refused: an unclear answer does not advance the count.
func TestAppsNode_UnknownThenRefusedDoesNotStop(t *testing.T) {
	n, sp := newScripted(t, ProbeApproved)
	starts := countStarts(n)
	if err := n.m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitApps(t, n.m, AppsUp)
	sp.set(ProbeUnknown, ProbeRefused, ProbeApproved)
	waitCalls(t, sp, 10)
	if got := atomic.LoadInt32(starts); got != 1 {
		t.Fatalf("unknown then one refusal stopped the node (%d starts)", got)
	}
	if st := n.m.AppsStatus(); st.Phase != AppsUp {
		t.Fatalf("phase %q", st.Phase)
	}
}
