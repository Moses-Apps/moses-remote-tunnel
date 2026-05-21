package tunnel

import (
	"os"
	"path/filepath"
	"testing"
)

func strptr(s string) *string { return &s }
func boolptr(b bool) *bool    { return &b }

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

// TestRuntimeConfig_LoadMissingFileIsEmpty: a state dir with no persisted
// config file is NOT an error — a fresh deploy returns an empty config.
func TestRuntimeConfig_LoadMissingFileIsEmpty(t *testing.T) {
	dir := t.TempDir()
	rc, err := LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig on empty dir: unexpected error %v", err)
	}
	if rc.TSAuthKey != nil || rc.EdgeURL != nil || rc.Hostname != nil || rc.Enabled != nil {
		t.Errorf("missing file should yield an all-nil RuntimeConfig, got %+v", rc)
	}
}

// TestRuntimeConfig_SaveLoadRoundTrip: a full save then load returns the same
// values, and the file is mode 0600.
func TestRuntimeConfig_SaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := RuntimeConfig{
		TSAuthKey: strptr("tskey-roundtrip"),
		EdgeURL:   strptr("http://edge.local"),
		Hostname:  strptr("desk-1"),
		Enabled:   boolptr(true),
	}
	if _, err := SaveRuntimeConfig(dir, in); err != nil {
		t.Fatalf("SaveRuntimeConfig: %v", err)
	}

	got, err := LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if got.TSAuthKey == nil || *got.TSAuthKey != "tskey-roundtrip" {
		t.Errorf("TSAuthKey round-trip: got %v", got.TSAuthKey)
	}
	if got.EdgeURL == nil || *got.EdgeURL != "http://edge.local" {
		t.Errorf("EdgeURL round-trip: got %v", got.EdgeURL)
	}
	if got.Hostname == nil || *got.Hostname != "desk-1" {
		t.Errorf("Hostname round-trip: got %v", got.Hostname)
	}
	if got.Enabled == nil || *got.Enabled != true {
		t.Errorf("Enabled round-trip: got %v", got.Enabled)
	}

	// The file holds the auth key — it MUST be mode 0600.
	info, err := os.Stat(filepath.Join(dir, runtimeConfigFile))
	if err != nil {
		t.Fatalf("stat persisted file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != runtimeConfigMode {
		t.Errorf("persisted config mode: got %o want %o", perm, runtimeConfigMode)
	}
}

// TestRuntimeConfig_SaveMerges: a partial save only updates the supplied
// fields; absent fields keep their persisted value.
func TestRuntimeConfig_SaveMerges(t *testing.T) {
	dir := t.TempDir()

	// Seed a full config.
	if _, err := SaveRuntimeConfig(dir, RuntimeConfig{
		TSAuthKey: strptr("tskey-original"),
		EdgeURL:   strptr("http://edge-original"),
		Hostname:  strptr("host-original"),
		Enabled:   boolptr(false),
	}); err != nil {
		t.Fatalf("seed save: %v", err)
	}

	// Patch ONLY the edge URL.
	merged, err := SaveRuntimeConfig(dir, RuntimeConfig{EdgeURL: strptr("http://edge-new")})
	if err != nil {
		t.Fatalf("patch save: %v", err)
	}
	if merged.EdgeURL == nil || *merged.EdgeURL != "http://edge-new" {
		t.Errorf("merge: EdgeURL not updated, got %v", merged.EdgeURL)
	}
	if merged.TSAuthKey == nil || *merged.TSAuthKey != "tskey-original" {
		t.Errorf("merge: TSAuthKey should be preserved, got %v", merged.TSAuthKey)
	}
	if merged.Hostname == nil || *merged.Hostname != "host-original" {
		t.Errorf("merge: Hostname should be preserved, got %v", merged.Hostname)
	}
	if merged.Enabled == nil || *merged.Enabled != false {
		t.Errorf("merge: Enabled should be preserved, got %v", merged.Enabled)
	}

	// Confirm the merge actually hit disk.
	reloaded, err := LoadRuntimeConfig(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.TSAuthKey == nil || *reloaded.TSAuthKey != "tskey-original" {
		t.Errorf("reloaded: TSAuthKey should be preserved after merge, got %v", reloaded.TSAuthKey)
	}
}

// TestRuntimeConfig_LoadMalformedIsError: a corrupt file surfaces an error
// rather than silently dropping the user's config.
func TestRuntimeConfig_LoadMalformedIsError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, runtimeConfigFile), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write malformed file: %v", err)
	}
	if _, err := LoadRuntimeConfig(dir); err == nil {
		t.Error("LoadRuntimeConfig on a malformed file: expected an error")
	}
}

// TestApplyRuntimeConfig_FileOverridesEnv: the file layer wins over the env
// layer field by field; an absent file field falls back to env.
func TestApplyRuntimeConfig_FileOverridesEnv(t *testing.T) {
	env := Config{
		AuthKey:  "env-key",
		StateDir: "/env/state",
		Hostname: "env-host",
		EdgeURL:  "http://env-edge",
	}

	// File overrides authkey + edgeURL; leaves hostname absent → env wins.
	rc := RuntimeConfig{
		TSAuthKey: strptr("file-key"),
		EdgeURL:   strptr("http://file-edge"),
	}
	got := ApplyRuntimeConfig(env, rc)
	if got.AuthKey != "file-key" {
		t.Errorf("AuthKey: file should override env, got %q", got.AuthKey)
	}
	if got.EdgeURL != "http://file-edge" {
		t.Errorf("EdgeURL: file should override env, got %q", got.EdgeURL)
	}
	if got.Hostname != "env-host" {
		t.Errorf("Hostname: env should backstop an absent file value, got %q", got.Hostname)
	}
	if got.StateDir != "/env/state" {
		t.Errorf("StateDir: must never come from the file, got %q", got.StateDir)
	}
}

// TestApplyRuntimeConfig_EmptyFileValuesDoNotClobber: an empty (or
// whitespace-only) auth key / edge URL in the file does NOT wipe a working
// env value — only a non-empty file value overrides.
func TestApplyRuntimeConfig_EmptyFileValuesDoNotClobber(t *testing.T) {
	env := Config{AuthKey: "env-key", EdgeURL: "http://env-edge"}
	rc := RuntimeConfig{TSAuthKey: strptr("   "), EdgeURL: strptr("")}
	got := ApplyRuntimeConfig(env, rc)
	if got.AuthKey != "env-key" {
		t.Errorf("blank file auth key must not clobber env, got %q", got.AuthKey)
	}
	if got.EdgeURL != "http://env-edge" {
		t.Errorf("blank file edge URL must not clobber env, got %q", got.EdgeURL)
	}
}

// TestApplyRuntimeConfig_HostnameMayBeCleared: hostname is optional, so an
// explicit empty string in the file is honoured (let tsnet pick).
func TestApplyRuntimeConfig_HostnameMayBeCleared(t *testing.T) {
	env := Config{Hostname: "env-host"}
	got := ApplyRuntimeConfig(env, RuntimeConfig{Hostname: strptr("")})
	if got.Hostname != "" {
		t.Errorf("an explicit empty hostname should clear the env value, got %q", got.Hostname)
	}
}

// TestResolveConfig_LayersFileOnEnv exercises the full resolver: env via
// TS_STATE_DIR + the persisted file inside it.
func TestResolveConfig_LayersFileOnEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvStateDir, dir)
	t.Setenv(EnvAuthKey, "env-key")
	t.Setenv(EnvEdgeURL, "http://env-edge")
	t.Setenv(EnvHostname, "")

	// No file yet → effective == env.
	cfg, rc, err := ResolveConfig()
	if err != nil {
		t.Fatalf("ResolveConfig (no file): %v", err)
	}
	if cfg.AuthKey != "env-key" || cfg.EdgeURL != "http://env-edge" {
		t.Errorf("no file: effective should equal env, got %+v", cfg)
	}
	if PersistedEnableIntent(rc) {
		t.Error("no file: PersistedEnableIntent should be false")
	}

	// Persist a file that overrides the edge URL and records enabled=true.
	if _, err := SaveRuntimeConfig(dir, RuntimeConfig{
		EdgeURL: strptr("http://file-edge"),
		Enabled: boolptr(true),
	}); err != nil {
		t.Fatalf("SaveRuntimeConfig: %v", err)
	}

	cfg, rc, err = ResolveConfig()
	if err != nil {
		t.Fatalf("ResolveConfig (with file): %v", err)
	}
	if cfg.EdgeURL != "http://file-edge" {
		t.Errorf("with file: edge URL should be the file's, got %q", cfg.EdgeURL)
	}
	if cfg.AuthKey != "env-key" {
		t.Errorf("with file: auth key should fall back to env, got %q", cfg.AuthKey)
	}
	if !PersistedEnableIntent(rc) {
		t.Error("with file enabled=true: PersistedEnableIntent should be true")
	}
}

// TestBuildRuntimeConfigView_SecretFree: the view reports configured booleans
// and the non-secret values but NEVER the auth key.
func TestBuildRuntimeConfigView_SecretFree(t *testing.T) {
	view := BuildRuntimeConfigView(Config{
		AuthKey:  "tskey-SECRET-canary",
		EdgeURL:  "http://edge.local",
		Hostname: "desk-1",
	})
	if !view.AuthKeyConfigured {
		t.Error("AuthKeyConfigured should be true when an auth key is present")
	}
	if !view.EdgeURLConfigured {
		t.Error("EdgeURLConfigured should be true when an edge URL is present")
	}
	if view.EdgeURL != "http://edge.local" || view.Hostname != "desk-1" {
		t.Errorf("non-secret values not surfaced: %+v", view)
	}
	js := mustJSON(t, view)
	if containsAny(js, "tskey-SECRET-canary", "tsAuthKey", "TS_AUTHKEY") {
		t.Errorf("SECURITY: RuntimeConfigView JSON leaked a secret: %s", js)
	}
}

// TestPersistedEnableIntent covers the absent / false / true matrix.
func TestPersistedEnableIntent(t *testing.T) {
	if PersistedEnableIntent(RuntimeConfig{}) {
		t.Error("absent Enabled → false")
	}
	if PersistedEnableIntent(RuntimeConfig{Enabled: boolptr(false)}) {
		t.Error("Enabled=false → false")
	}
	if !PersistedEnableIntent(RuntimeConfig{Enabled: boolptr(true)}) {
		t.Error("Enabled=true → true")
	}
}

// containsAny is a tiny test helper.
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
	}
	return false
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
