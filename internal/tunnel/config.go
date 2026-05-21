// config.go — environment wiring, the persisted runtime-config file, and the
// pure URL-derivation helper.
//
// Split out from tsnet.go so these helpers carry no tsnet import and stay
// fully unit-testable (config_test.go).
//
// CONFIG LAYERING (CHAT-t5d1u.6 runtime-config). The connector resolves its
// effective Config from TWO layers:
//
//	env layer  — TS_AUTHKEY / MOSES_EDGE_URL / TS_HOSTNAME, wired once at
//	             deploy time via the Helm chart. This is the deploy-time
//	             default / fallback.
//	file layer — a small JSON file (runtime-config.json) inside the tsnet
//	             state directory, written by the control-panel UI at runtime.
//	             A deployed connector can therefore be (re)configured without
//	             a Helm redeploy.
//
// The file layer OVERRIDES the env layer field by field: a value present in
// the file wins; an absent file value falls back to env. The auth key in the
// file is a SECRET — the file is mode 0600 and the key is never logged.
package tunnel

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Environment variable names consumed by the connector. Kept as constants so
// the README, the Helm chart, and the tests stay in lock-step.
const (
	EnvAuthKey  = "TS_AUTHKEY"     // Tailscale auth key — SECRET
	EnvStateDir = "TS_STATE_DIR"   // tsnet state dir; persisted volume
	EnvHostname = "TS_HOSTNAME"    // desired tailnet node name (optional)
	EnvEdgeURL  = "MOSES_EDGE_URL" // in-cluster Moses edge URL
	// EnvAutoEnable lets the platform persist "last enabled" intent across
	// pod restarts without a database: when truthy AND the tunnel is
	// configured, the connector auto-starts the Funnel on boot.
	EnvAutoEnable = "MOSES_TUNNEL_AUTOSTART"
)

// runtimeConfigFile is the basename of the persisted runtime-config JSON file
// inside the tsnet state directory. That directory is a PVC-backed volume (the
// tsnet node keys already live there), so the connector's runtime config is
// its own private state on its own ReadWriteOnce volume.
const runtimeConfigFile = "runtime-config.json"

// runtimeConfigMode is the file mode for the persisted config. It holds the
// Tailscale auth key, so it MUST be owner-read/write only.
const runtimeConfigMode = 0o600

// RuntimeConfig is the persisted, user-supplied runtime configuration. It is
// the file layer of the config resolution (see the package doc). Every field
// is a pointer so a partial save can distinguish "field absent" (leave as-is)
// from "field set to empty" — saving MERGES, only fields present in a request
// are updated.
//
// SECURITY: TSAuthKey is a secret. The file is mode 0600 and the key is never
// logged, never returned by any endpoint. The non-secret view for responses
// is RuntimeConfigView.
type RuntimeConfig struct {
	// TSAuthKey is the Tailscale auth key. SECRET — never logged or echoed.
	TSAuthKey *string `json:"tsAuthKey,omitempty"`
	// EdgeURL is the in-cluster Moses edge URL.
	EdgeURL *string `json:"edgeURL,omitempty"`
	// Hostname is the desired tailnet node name (optional).
	Hostname *string `json:"hostname,omitempty"`
	// Enabled records the last user on/off intent so a pod restart can
	// resume the tunnel a human already consented to.
	Enabled *bool `json:"enabled,omitempty"`
}

// RuntimeConfigView is the secret-free projection of the persisted runtime
// config for GET responses. It MUST NOT carry the auth key — only a boolean
// reporting whether one is configured. This mirrors the State struct's
// secret-free discipline (there is a structural test for it).
type RuntimeConfigView struct {
	// AuthKeyConfigured is true when an auth key is resolvable from either
	// the file or the env layer. The key itself is never included.
	AuthKeyConfigured bool `json:"authKeyConfigured"`
	// EdgeURLConfigured is true when an edge URL is resolvable.
	EdgeURLConfigured bool `json:"edgeURLConfigured"`
	// EdgeURL is the resolved edge URL — not a secret, safe to echo so the
	// panel can show what it is pointed at.
	EdgeURL string `json:"edgeURL"`
	// Hostname is the resolved desired hostname (may be empty).
	Hostname string `json:"hostname"`
}

// runtimeConfigPath returns the absolute path of the persisted runtime-config
// file given a state directory. An empty stateDir falls back to the default.
func runtimeConfigPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		dir = DefaultStateDir
	}
	return filepath.Join(dir, runtimeConfigFile)
}

// LoadRuntimeConfig reads the persisted runtime config from the state
// directory. A missing file is NOT an error — it returns an empty
// RuntimeConfig (a fresh deploy has no persisted config yet). A malformed
// file IS an error so a corrupt write is surfaced rather than silently
// dropping the user's config.
func LoadRuntimeConfig(stateDir string) (RuntimeConfig, error) {
	path := runtimeConfigPath(stateDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RuntimeConfig{}, nil
		}
		return RuntimeConfig{}, err
	}
	var rc RuntimeConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return RuntimeConfig{}, err
	}
	return rc, nil
}

// SaveRuntimeConfig MERGES the supplied patch into the persisted runtime
// config and writes it back, mode 0600. Only the fields present (non-nil) in
// the patch are updated; absent fields keep their persisted value. The state
// directory is created if missing.
//
// It returns the merged config so the caller can apply it to the Manager
// without a second read.
func SaveRuntimeConfig(stateDir string, patch RuntimeConfig) (RuntimeConfig, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		dir = DefaultStateDir
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return RuntimeConfig{}, err
	}

	current, err := LoadRuntimeConfig(dir)
	if err != nil {
		return RuntimeConfig{}, err
	}

	merged := mergeRuntimeConfig(current, patch)

	data, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return RuntimeConfig{}, err
	}
	// Write atomically via a temp file + rename so a crash mid-write never
	// leaves a truncated config. The temp file is created 0600 so the secret
	// is never briefly world-readable.
	tmp := runtimeConfigPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, data, runtimeConfigMode); err != nil {
		return RuntimeConfig{}, err
	}
	if err := os.Rename(tmp, runtimeConfigPath(dir)); err != nil {
		_ = os.Remove(tmp)
		return RuntimeConfig{}, err
	}
	// Belt-and-braces: ensure the final file is 0600 even if it pre-existed
	// with a wider mode.
	if err := os.Chmod(runtimeConfigPath(dir), runtimeConfigMode); err != nil {
		return RuntimeConfig{}, err
	}
	return merged, nil
}

// mergeRuntimeConfig overlays patch onto base: a non-nil patch field wins, a
// nil patch field keeps the base value. Pure — no I/O — so it is trivially
// testable.
func mergeRuntimeConfig(base, patch RuntimeConfig) RuntimeConfig {
	merged := base
	if patch.TSAuthKey != nil {
		merged.TSAuthKey = patch.TSAuthKey
	}
	if patch.EdgeURL != nil {
		merged.EdgeURL = patch.EdgeURL
	}
	if patch.Hostname != nil {
		merged.Hostname = patch.Hostname
	}
	if patch.Enabled != nil {
		merged.Enabled = patch.Enabled
	}
	return merged
}

// EnvConfig resolves the env-layer Config from the process environment. The
// auth key is read but never logged. This is the deploy-time fallback layer;
// ResolveConfig overlays the persisted file on top of it.
func EnvConfig() Config {
	stateDir := strings.TrimSpace(os.Getenv(EnvStateDir))
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	return Config{
		AuthKey:  strings.TrimSpace(os.Getenv(EnvAuthKey)),
		StateDir: stateDir,
		Hostname: strings.TrimSpace(os.Getenv(EnvHostname)),
		EdgeURL:  strings.TrimSpace(os.Getenv(EnvEdgeURL)),
	}
}

// ConfigFromEnv resolves the env-layer Config. Retained as the historical
// name; EnvConfig is the same thing. The persisted file is layered on by
// ResolveConfig.
func ConfigFromEnv() Config {
	return EnvConfig()
}

// ApplyRuntimeConfig overlays a persisted RuntimeConfig onto an env-layer
// Config. A field present in rc OVERRIDES the env value; an absent field keeps
// the env value. The StateDir is never taken from the file (the file lives
// *inside* the state dir, so the dir must be resolved before the file is even
// read). Pure — no I/O.
func ApplyRuntimeConfig(env Config, rc RuntimeConfig) Config {
	out := env
	if rc.TSAuthKey != nil {
		if v := strings.TrimSpace(*rc.TSAuthKey); v != "" {
			out.AuthKey = v
		}
	}
	if rc.EdgeURL != nil {
		if v := strings.TrimSpace(*rc.EdgeURL); v != "" {
			out.EdgeURL = v
		}
	}
	if rc.Hostname != nil {
		// Hostname is optional — an explicit empty string in the file is a
		// legitimate "let tsnet pick" and is allowed to clear the env value.
		out.Hostname = strings.TrimSpace(*rc.Hostname)
	}
	return out
}

// ResolveConfig builds the effective Config by reading the env layer and then
// overlaying the persisted runtime-config file. It also returns the loaded
// RuntimeConfig so the caller can read the persisted Enabled intent. A missing
// file is not an error; a malformed file is.
func ResolveConfig() (Config, RuntimeConfig, error) {
	env := EnvConfig()
	rc, err := LoadRuntimeConfig(env.StateDir)
	if err != nil {
		return env, RuntimeConfig{}, err
	}
	return ApplyRuntimeConfig(env, rc), rc, nil
}

// BuildRuntimeConfigView projects an effective Config into the secret-free
// view used by GET responses. It reports whether the auth key + edge URL are
// resolvable (from either layer) without ever exposing the key itself.
func BuildRuntimeConfigView(effective Config) RuntimeConfigView {
	return RuntimeConfigView{
		AuthKeyConfigured: strings.TrimSpace(effective.AuthKey) != "",
		EdgeURLConfigured: strings.TrimSpace(effective.EdgeURL) != "",
		EdgeURL:           strings.TrimSpace(effective.EdgeURL),
		Hostname:          strings.TrimSpace(effective.Hostname),
	}
}

// AutoStartRequested reports whether MOSES_TUNNEL_AUTOSTART is truthy. The
// connector auto-starts the Funnel on boot when this is set AND the tunnel is
// configured (see Manager.Configured), OR when the persisted runtime config
// records enabled=true (see PersistedEnableIntent). Default false: a fresh
// deploy with no persisted config does not expose the platform until a human
// opts in.
func AutoStartRequested() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvAutoEnable))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// PersistedEnableIntent reports whether the persisted runtime config records
// enabled=true — i.e. a human previously turned the tunnel on. A pod restart
// uses this to resume the tunnel without re-prompting. An absent file or an
// absent/false enabled flag returns false (opt-in preserved).
func PersistedEnableIntent(rc RuntimeConfig) bool {
	return rc.Enabled != nil && *rc.Enabled
}

// buildPublicURL derives the stable https public URL from a node's MagicDNS
// name. dnsName is the FQDN tsnet reports (it carries a trailing dot, e.g.
// "moses-tunnel.tailfoo.ts.net."); the trailing dot and any scheme are
// stripped. Returns "" when dnsName is empty so callers can detect a node
// that has not finished coming up.
func buildPublicURL(dnsName string) string {
	host := strings.TrimSpace(dnsName)
	host = strings.TrimSuffix(host, ".")
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimSuffix(host, "/")
	if host == "" {
		return ""
	}
	return "https://" + host
}
