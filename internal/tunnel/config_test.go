package tunnel

import "testing"

// TestConfigFromEnv_ReadsAllVars verifies every env var maps to its Config
// field, with whitespace trimmed.
func TestConfigFromEnv_ReadsAllVars(t *testing.T) {
	t.Setenv(EnvAuthKey, "  tskey-abc  ")
	t.Setenv(EnvStateDir, " /data/tsnet ")
	t.Setenv(EnvHostname, " desk-1 ")
	t.Setenv(EnvEdgeURL, " http://edge.local ")

	cfg := ConfigFromEnv()
	if cfg.AuthKey != "tskey-abc" {
		t.Errorf("AuthKey: got %q", cfg.AuthKey)
	}
	if cfg.StateDir != "/data/tsnet" {
		t.Errorf("StateDir: got %q", cfg.StateDir)
	}
	if cfg.Hostname != "desk-1" {
		t.Errorf("Hostname: got %q", cfg.Hostname)
	}
	if cfg.EdgeURL != "http://edge.local" {
		t.Errorf("EdgeURL: got %q", cfg.EdgeURL)
	}
}

// TestConfigFromEnv_StateDirDefault: an unset TS_STATE_DIR falls back to the
// persisted-volume default.
func TestConfigFromEnv_StateDirDefault(t *testing.T) {
	t.Setenv(EnvStateDir, "")
	if cfg := ConfigFromEnv(); cfg.StateDir != DefaultStateDir {
		t.Errorf("StateDir default: got %q want %q", cfg.StateDir, DefaultStateDir)
	}
}

// TestAutoStartRequested covers the truthy/falsey matrix for the boot
// auto-start opt-in.
func TestAutoStartRequested(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"1", true}, {"true", true}, {"TRUE", true}, {"yes", true}, {"on", true},
		{"", false}, {"0", false}, {"false", false}, {"no", false}, {"nonsense", false},
	}
	for _, tc := range cases {
		t.Run(tc.val, func(t *testing.T) {
			t.Setenv(EnvAutoEnable, tc.val)
			if got := AutoStartRequested(); got != tc.want {
				t.Errorf("AutoStartRequested(%q): got %v want %v", tc.val, got, tc.want)
			}
		})
	}
}

// TestBuildPublicURL covers MagicDNS-name normalisation: trailing dot, scheme
// prefixes, and the empty case.
func TestBuildPublicURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"moses-tunnel.tailfoo.ts.net.", "https://moses-tunnel.tailfoo.ts.net"},
		{"moses-tunnel.tailfoo.ts.net", "https://moses-tunnel.tailfoo.ts.net"},
		{"https://moses-tunnel.tailfoo.ts.net/", "https://moses-tunnel.tailfoo.ts.net"},
		{"  moses-tunnel.tailfoo.ts.net.  ", "https://moses-tunnel.tailfoo.ts.net"},
		{"", ""},
		{"   ", ""},
		{".", ""},
	}
	for _, tc := range cases {
		if got := buildPublicURL(tc.in); got != tc.want {
			t.Errorf("buildPublicURL(%q): got %q want %q", tc.in, got, tc.want)
		}
	}
}
