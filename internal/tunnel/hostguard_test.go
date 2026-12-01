package tunnel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Funnel routes by SNI, but the Host header is client-chosen. Without a check
// an internet client can connect to the funnel hostname and send the
// platform's own Host (e.g. "localhost"), which the Moses edge happily routes:
// the "approved hostname" allowlist is then bypassed. The connector must only
// forward requests addressed to its OWN ts.net name.
func guardedRequest(t *testing.T, cfg Config, publicHost, requestHost string, hdr map[string]string) (code int, edgeHits int32, edgeSawForwardedHost string) {
	t.Helper()
	var hits int32
	var fwd string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		fwd = r.Header.Get("X-Forwarded-Host") + r.Header.Get("Forwarded")
		_, _ = io.WriteString(w, "edge-ok")
	}))
	t.Cleanup(edge.Close)
	cfg.EdgeURL = edge.URL
	fake := &fakeFunneler{publicURL: publicHost, tailnet: "tailfoo.ts.net"}
	cfg.StateDir = t.TempDir()
	m := NewManager(cfg).WithFunneler(func() Funneler { return fake })
	if err := m.Enable(context.Background()); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer m.Disable(context.Background())
	addr := waitForAddr(t, fake)

	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/status-banner", nil)
	req.Host = requestHost
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	return resp.StatusCode, atomic.LoadInt32(&hits), fwd
}

func TestHostGuard_RefusesForeignHostInBothScopes(t *testing.T) {
	for name, cfg := range map[string]Config{
		"platform": {AuthKey: "tskey-fake", ExposureScope: ScopePlatform},
		"app":      {AuthKey: "tskey-fake", ExposureScope: ScopeApp, AppPathPrefix: "/apps/t/x/"},
	} {
		for _, host := range []string{"localhost", "moses.local", "evil.example.com", "node.tailfoo.ts.net.evil.com", ""} {
			code, hits, _ := guardedRequest(t, cfg, "https://node.tailfoo.ts.net", host, nil)
			if code != http.StatusMisdirectedRequest {
				t.Errorf("%s scope, Host %q: status %d, want 421", name, host, code)
			}
			if hits != 0 {
				t.Errorf("%s scope, Host %q: edge was reached %d times; a refused host must never be forwarded", name, host, hits)
			}
		}
	}
}

func TestHostGuard_ForwardsOwnHost_CaseAndPortInsensitive(t *testing.T) {
	cfg := Config{AuthKey: "tskey-fake", ExposureScope: ScopePlatform}
	for _, host := range []string{"node.tailfoo.ts.net", "NODE.tailfoo.ts.net", "node.tailfoo.ts.net:443", "node.tailfoo.ts.net."} {
		code, hits, _ := guardedRequest(t, cfg, "https://node.tailfoo.ts.net", host, nil)
		if code != http.StatusOK || hits != 1 {
			t.Errorf("Host %q: status %d, edge hits %d, want 200/1", host, code, hits)
		}
	}
}

func TestHostGuard_StripsClientForwardedHost(t *testing.T) {
	cfg := Config{AuthKey: "tskey-fake", ExposureScope: ScopePlatform}
	_, _, fwd := guardedRequest(t, cfg, "https://node.tailfoo.ts.net", "node.tailfoo.ts.net",
		map[string]string{"X-Forwarded-Host": "localhost", "Forwarded": "host=localhost"})
	if fwd != "" {
		t.Errorf("client-supplied forwarding host reached the edge: %q", fwd)
	}
}

// If the node's own name is not known the guard fails closed.
func TestHostGuard_UnknownPublicNameFailsClosed(t *testing.T) {
	cfg := Config{AuthKey: "tskey-fake", ExposureScope: ScopePlatform}
	code, hits, _ := guardedRequest(t, cfg, "", "localhost", nil)
	if code != http.StatusMisdirectedRequest || hits != 0 {
		t.Errorf("unknown public name: status %d hits %d, want 421/0", code, hits)
	}
}
