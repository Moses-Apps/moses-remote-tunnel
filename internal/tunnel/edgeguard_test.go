package tunnel

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const guardNode = "node.tailfoo.ts.net"

// edgeRecorder is a stub Moses edge that records what reached it.
type edgeRecorder struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (e *edgeRecorder) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.reqs = append(e.reqs, r.Clone(context.Background()))
		e.mu.Unlock()
		_, _ = io.WriteString(w, "edge-ok")
	})
}
func (e *edgeRecorder) hits() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.reqs) }
func (e *edgeRecorder) last() *http.Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.reqs) == 0 {
		return nil
	}
	return e.reqs[len(e.reqs)-1]
}

// startGuarded enables a tunnel (real Manager + guard + proxy) in front of a
// recording edge and returns the listener address.
func startGuarded(t *testing.T, cfg Config) (string, *edgeRecorder) {
	t.Helper()
	rec := &edgeRecorder{}
	edge := newLocalServer(t, rec.handler())
	cfg.EdgeURL = edge
	cfg.AuthKey = "tskey-fake"
	cfg.StateDir = t.TempDir()
	fake := &fakeFunneler{publicURL: "https://" + guardNode, tailnet: "tailfoo.ts.net"}
	m := NewManager(cfg).WithFunneler(func() Funneler { return fake })
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	t.Cleanup(func() { _ = m.Disable(context.Background()) })
	return waitForAddr(t, fake), rec
}

// rawStatus sends a hand-written HTTP/1.1 request (so odd request targets and
// Host values reach the server exactly as written) and returns the status.
func rawStatus(t *testing.T, addr, target, extraHeaders string, host string) int {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\n%sConnection: close\r\n\r\n", target, host, extraHeaders)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 400 // server dropped it: counts as refused
	}
	resp.Body.Close()
	return resp.StatusCode
}

// M1: the scope filter must judge the path the edge will act on.
func TestScopeFilter_PathEscapesAndBoundaries(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopeApp, AppPathPrefix: "/apps/T/S/"})
	allowed := map[string]string{
		"/apps/T/S/":             "/apps/T/S/",
		"/apps/T/S":              "/apps/T/S",
		"/apps/T/S/index.html":   "/apps/T/S/index.html",
		"/apps/T/S/a%20b":        "/apps/T/S/a b",
		"/api/v1/apps/x/data":    "/api/v1/apps/x/data",
		"/api/v1/browser-logs":   "/api/v1/browser-logs",
		"/api/v1/browser-logs/b": "/api/v1/browser-logs/b",
	}
	for target, wantPath := range allowed {
		before := rec.hits()
		if code := rawStatus(t, addr, target, "", guardNode); code != 200 {
			t.Errorf("%s: status %d, want 200", target, code)
			continue
		}
		if rec.hits() != before+1 || rec.last().URL.Path != wantPath {
			t.Errorf("%s: edge saw %q, want %q", target, rec.last().URL.Path, wantPath)
		}
	}
	blocked := []string{
		"/apps/T/S/../../../", "/apps/T/S/..", "/apps/T/S/%2e%2e/%2e%2e/", "/apps/T/S/%2E%2e/", "/apps/T/S/.%2E/",
		"/apps/T/S/..%2f", "/apps/T/S/..%2F..%2F", "/apps/T/S%2F..%2F", "/apps/T/S/%2fx", "/apps/T/S/a%2Fb",
		"/apps/T/S//x", "//apps/T/S/", "/apps/T/S/..;/", "/apps/T/S/..;x/", "/apps/T/S/x;a=b/",
		"/apps/T/S/%252e%252e/", "/apps/T/S/%252f", "/apps/T/S/..%5c", "/apps/T/S/%5C", "/apps/T/S/x%00", "/apps/T/S/x%0a",
		"/apps/T/S/./x", "/apps/T/S/x/..", "/apps/T/S/.../x", "/apps/T/S/foo./", "/apps/T/S/%2e/x",
		"/apps/T/S2/", "/apps/T/S2", "/apps/T/Sx", "/apps/T/",
		"/api/v1/browser-logs-evil", "/api/v1/apps/../../auth", "/api/v1/apps/%2e%2e/auth", "/auth/login", "/",
	}
	for _, target := range blocked {
		before := rec.hits()
		code := rawStatus(t, addr, target, "", guardNode)
		if code == 200 || rec.hits() != before {
			t.Errorf("%s: status %d, edge hits +%d; must be refused at the connector", target, code, rec.hits()-before)
		}
	}
}

// M2: exact Host match, deterministic upstream Host.
func TestHostGuard_ExactMatchOnly(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopePlatform})
	bad := []string{
		guardNode + "/evil", guardNode + ":evil", guardNode + "?x", guardNode + "#a", "u@" + guardNode,
		guardNode + ":8443", guardNode + ":443:443", "x." + guardNode, " " + guardNode + " x", "localhost", "[::1]",
	}
	for _, h := range bad {
		before := rec.hits()
		code := rawStatus(t, addr, "/", "", h)
		if code == 200 || rec.hits() != before {
			t.Errorf("Host %q: status %d, edge hits +%d; want refused (421)", h, code, rec.hits()-before)
		}
	}
	for _, h := range []string{guardNode, strings.ToUpper(guardNode), guardNode + ":443", guardNode + "."} {
		if code := rawStatus(t, addr, "/", "", h); code != 200 {
			t.Errorf("Host %q: status %d, want 200", h, code)
			continue
		}
		if got := rec.last().Host; got != guardNode {
			t.Errorf("Host %q: edge saw Host %q, want the bare public name %q", h, got, guardNode)
		}
	}
}

func TestHostGuard_RejectsAbsoluteFormTargets(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopePlatform})
	for _, target := range []string{"http://localhost/", "http://" + guardNode + "/", "https://" + guardNode + "/x"} {
		before := rec.hits()
		code := rawStatus(t, addr, target, "", guardNode)
		if code == 200 || rec.hits() != before {
			t.Errorf("absolute-form %q: status %d, edge hits +%d; want refused", target, code, rec.hits()-before)
		}
	}
}

// An internet client must never supply forwarding or platform identity headers.
func TestHostGuard_StripsClientSuppliedForwardingAndIdentityHeaders(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopePlatform})
	hdrs := "X-Forwarded-Host: localhost\r\nX-Forwarded-For: 6.6.6.6\r\nForwarded: for=6.6.6.6;host=localhost\r\n" +
		"X-Forwarded-Proto: http\r\nX-Forwarded-Port: 80\r\nX-Original-Host: localhost\r\nX-Original-Forwarded-For: 6.6.6.6\r\n" +
		"X-Envoy-Original-Path: /x\r\nX-Envoy-Internal: true\r\nX-Moses-User-ID: 11111111-1111-4111-8111-111111111111\r\n" +
		"X-Moses-Tenant-ID: t\r\nX-Moses-App-Role: operator\r\nX-Moses-Gateway-Auth: s\r\nX-User-ID: u\r\n"
	if code := rawStatus(t, addr, "/", hdrs, guardNode); code != 200 {
		t.Fatalf("status %d", code)
	}
	got := rec.last().Header
	for k, v := range got {
		lk := strings.ToLower(k)
		for _, p := range []string{"x-moses-", "x-original-", "x-envoy-", "forwarded", "x-user-id"} {
			if strings.HasPrefix(lk, p) {
				t.Errorf("client header reached the edge: %s=%v", k, v)
			}
		}
		if (lk == "x-forwarded-host" || lk == "x-forwarded-port") || (lk == "x-forwarded-for" && strings.Contains(strings.Join(v, ","), "6.6.6.6")) {
			t.Errorf("client forwarding header reached the edge: %s=%v", k, v)
		}
	}
	if got.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want https (set by the connector)", got.Get("X-Forwarded-Proto"))
	}
}

func newLocalServer(t *testing.T, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

// Header names containing '_' are a classic identity-header smuggling route
// (many backends fold "X_Moses_User_ID" into "X-Moses-User-ID").
func TestHostGuard_DropsUnderscoreHeaders(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopePlatform})
	if code := rawStatus(t, addr, "/", "X_Moses_User_ID: 1\r\nX_Forwarded_Host: localhost\r\nFoo_Bar: x\r\n", guardNode); code != 200 {
		t.Fatalf("status %d", code)
	}
	for k := range rec.last().Header {
		if strings.Contains(k, "_") {
			t.Errorf("underscore header reached the edge: %s", k)
		}
	}
}

// A client must not be able to make the reverse proxy drop the connector's own
// X-Forwarded-Proto by naming it in Connection.
func TestHostGuard_ClientConnectionTokensCannotDropConnectorHeaders(t *testing.T) {
	addr, rec := startGuarded(t, Config{ExposureScope: ScopePlatform})
	if code := rawStatus(t, addr, "/", "Connection: X-Forwarded-Proto, X-Forwarded-For, Host\r\n", guardNode); code != 200 {
		t.Fatalf("status %d", code)
	}
	if got := rec.last().Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want https", got)
	}
	if rec.last().Header.Get("X-Forwarded-For") == "" {
		t.Errorf("X-Forwarded-For was dropped via Connection")
	}
}

// WebSocket upgrades (the Moses chat socket) must keep working.
func TestHostGuard_WebSocketUpgradeStillWorks(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	edge := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "no upgrade", 400)
			return
		}
		c, _, _ := w.(http.Hijacker).Hijack()
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		c.Close()
	})}
	go edge.Serve(ln)
	t.Cleanup(func() { _ = edge.Close() })
	fake := &fakeFunneler{publicURL: "https://" + guardNode, tailnet: "tailfoo.ts.net"}
	m := NewManager(Config{AuthKey: "tskey-fake", StateDir: t.TempDir(), EdgeURL: "http://" + ln.Addr().String()}).WithFunneler(func() Funneler { return fake })
	if err := m.Enable(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Disable(context.Background()) })
	addr := waitForAddr(t, fake)
	code := rawStatus(t, addr, "/api/v1/ai/ws", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n", guardNode)
	if code != http.StatusSwitchingProtocols {
		t.Errorf("websocket upgrade status %d, want 101", code)
	}
}

// Overlong / invalid UTF-8 after one percent-decode is refused in every scope.
func TestPaths_InvalidUTF8Refused(t *testing.T) {
	for name, cfg := range map[string]Config{
		"platform": {ExposureScope: ScopePlatform},
		"app":      {ExposureScope: ScopeApp, AppPathPrefix: "/apps/T/S/"},
	} {
		addr, rec := startGuarded(t, cfg)
		for _, target := range []string{"/apps/T/S/%c0%ae%c0%ae/", "/apps/T/S/%e0%80%ae", "/apps/T/S/%ff", "/api/v1/apps/%c0%af"} {
			before := rec.hits()
			if code := rawStatus(t, addr, target, "", guardNode); code == 200 || rec.hits() != before {
				t.Errorf("%s scope %s: status %d, hits +%d; want refused", name, target, code, rec.hits()-before)
			}
		}
	}
}
