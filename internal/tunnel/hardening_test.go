package tunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tsnet names a node after the executable when Hostname is empty ("server"),
// so every Moses tunnel on a tailnet collides and gets "-N" suffixes.
func TestDefaultHostname(t *testing.T) {
	t.Setenv("MOSES_APP_SLUG", "Moses-Tunnel")
	t.Setenv("MOSES_TENANT_ID", "12345678-aaaa-bbbb-cccc-1234567890ab")
	if got, want := DefaultHostname(), "moses-tunnel-12345678"; got != want {
		t.Errorf("DefaultHostname = %q, want %q", got, want)
	}
	t.Setenv("MOSES_APP_SLUG", "")
	t.Setenv("MOSES_TENANT_ID", "")
	if got := DefaultHostname(); got != "moses-tunnel" {
		t.Errorf("fallback DefaultHostname = %q, want moses-tunnel", got)
	}
	t.Setenv("MOSES_APP_SLUG", strings.Repeat("a", 80))
	if got := DefaultHostname(); len(got) > 63 {
		t.Errorf("hostname label longer than 63: %d", len(got))
	}
	t.Setenv("MOSES_APP_SLUG", "My_App!!")
	if got := DefaultHostname(); got != "my-app" {
		t.Errorf("sanitised hostname = %q, want my-app", got)
	}
}

func TestNewServer_NeverUsesBinaryNameAsHostname(t *testing.T) {
	t.Setenv("MOSES_APP_SLUG", "moses-tunnel")
	t.Setenv("MOSES_TENANT_ID", "")
	srv := newServer(Config{StateDir: t.TempDir()}, "")
	if srv.Hostname == "" {
		t.Fatalf("tsnet.Server.Hostname is empty: tsnet would name the node after the binary (\"server\")")
	}
	srv = newServer(Config{StateDir: t.TempDir(), Hostname: "desk-1"}, "")
	if srv.Hostname != "desk-1" {
		t.Errorf("explicit hostname overridden: %q", srv.Hostname)
	}
}

// The tsnet login URL authorises a node into whoever opens it. It must reach
// the person through the panel only, never a log stream.
func TestRedactLoginURLs(t *testing.T) {
	in := "To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/abc123def456"
	out := RedactLoginURLs(in)
	if strings.Contains(out, "abc123def456") || strings.Contains(out, "login.tailscale.com") {
		t.Errorf("login URL leaked: %q", out)
	}
	if !strings.Contains(out, "To start this tsnet server") {
		t.Errorf("message body should survive: %q", out)
	}
	if got := RedactLoginURLs("tsnet running state path /x"); got != "tsnet running state path /x" {
		t.Errorf("non-URL line altered: %q", got)
	}
	key := RedactLoginURLs("auth key tskey-auth-kAbC123-xyz was used")
	if strings.Contains(key, "tskey-auth-kAbC123-xyz") {
		t.Errorf("auth key leaked: %q", key)
	}
}

func TestDescribeState(t *testing.T) {
	dir := t.TempDir()
	if got := DescribeState(dir); !strings.Contains(got, "no node state") {
		t.Errorf("empty dir: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "tailscaled.state"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DescribeState(dir); !strings.Contains(got, "existing node state") {
		t.Errorf("with state: %q", got)
	}
	if got := DescribeState(filepath.Join(dir, "missing")); !strings.Contains(got, "not accessible") {
		t.Errorf("missing dir: %q", got)
	}
}
