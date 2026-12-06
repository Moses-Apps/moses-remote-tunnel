// config.go — environment wiring, the persisted runtime-config file, and the
// pure URL-derivation helper.
//
// Split out from tsnet.go so these helpers carry no tsnet import and stay
// fully unit-testable (config_test.go).
//
// CONFIG LAYERING (CHAT-t5d1u.6 runtime-config). The connector resolves its
// effective Config from TWO layers:
//
//	env layer  — TS_AUTHKEY / MOSES_EDGE_URL / TS_HOSTNAME /
//	             MOSES_TUNNEL_SCOPE / MOSES_TUNNEL_APP_PATH /
//	             MOSES_TUNNEL_ACCESS_MODE, wired once at deploy time via the
//	             Helm chart. This is the deploy-time default / fallback.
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
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	// EnvScope is the deploy-time default exposure scope ("platform" or
	// "app"). Empty / unrecognised falls back to ScopePlatform.
	EnvScope = "MOSES_TUNNEL_SCOPE"
	// EnvAppPath is the deploy-time default app path prefix for "app" scope,
	// e.g. /apps/<tenant>/<slug>/.
	EnvAppPath = "MOSES_TUNNEL_APP_PATH"
	// EnvAccessMode is the deploy-time default access mode ("funnel" or
	// "tailnet"). Empty / unrecognised falls back to AccessFunnel.
	EnvAccessMode = "MOSES_TUNNEL_ACCESS_MODE"
)

// Access modes. AccessFunnel exposes the connector on the PUBLIC internet via
// Tailscale Funnel (the historical behaviour). AccessTailnet listens on the
// TAILNET ONLY — the connector is reachable solely by the user's own Tailscale
// devices, governed by Tailscale ACLs, with zero public-internet exposure.
const (
	AccessFunnel  = "funnel"
	AccessTailnet = "tailnet"
)

// NormalizeAccessMode coerces an arbitrary string to a known access mode. An
// empty or unrecognised value defaults to AccessFunnel — the safe historical
// behaviour (and zero behaviour change for existing deploys / unset config).
func NormalizeAccessMode(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case AccessTailnet:
		return AccessTailnet
	default:
		return AccessFunnel
	}
}

// Exposure scopes. ScopePlatform forwards ALL inbound Funnel traffic to the
// edge (the historical behaviour — the whole platform is reachable).
// ScopeApp forwards ONLY one designated deployed app's /apps/<tenant>/<slug>/
// path subtree plus the minimal platform-API subset a deployed app needs.
const (
	ScopePlatform = "platform"
	ScopeApp      = "app"
)

// NormalizeScope coerces an arbitrary string to a known exposure scope. An
// empty or unrecognised value defaults to ScopePlatform — the safe historical
// behaviour where the connector simply forwards everything.
func NormalizeScope(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ScopeApp:
		return ScopeApp
	default:
		return ScopePlatform
	}
}

// NormalizeAppPathPrefix canonicalises an app path prefix to the form the
// scoped reverse proxy matches against: a single leading slash and exactly
// one trailing slash, e.g. "/apps/acme/notes/". An empty input returns "".
// It is pure — no I/O — so it is trivially testable.
func NormalizeAppPathPrefix(p string) string {
	v := strings.TrimSpace(p)
	if v == "" {
		return ""
	}
	// Drop an accidental absolute URL prefix — the user may paste the whole
	// public URL; we only want the path.
	if i := strings.Index(v, "://"); i >= 0 {
		if slash := strings.IndexByte(v[i+3:], '/'); slash >= 0 {
			v = v[i+3+slash:]
		} else {
			v = "/"
		}
	}
	v = "/" + strings.Trim(v, "/")
	if v != "/" {
		v += "/"
	}
	return v
}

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
	// ExposureScope selects how much of the platform the tunnel exposes:
	// "platform" (default — the whole platform) or "app" (one deployed app).
	ExposureScope *string `json:"exposureScope,omitempty"`
	// AppPathPrefix is the /apps/<tenant>/<slug>/ prefix of the single app
	// to expose when ExposureScope is "app". Ignored for "platform" scope.
	AppPathPrefix *string `json:"appPathPrefix,omitempty"`
	// AccessMode selects WHERE the connector is reachable: "funnel" (default —
	// the public internet) or "tailnet" (the tailnet only — private). It is
	// orthogonal to ExposureScope.
	AccessMode *string `json:"accessMode,omitempty"`
	// AppsNode records the operator's opt-in to the second node (an address
	// for apps). Absent (every 1.1.0 file) means off.
	AppsNode *bool `json:"appsNode,omitempty"`
	// AppsHostname optionally overrides the second node's name.
	AppsHostname *string `json:"appsHostname,omitempty"`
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
	// ExposureScope is the resolved exposure scope ("platform" or "app").
	ExposureScope string `json:"exposureScope"`
	// AppPathPrefix is the resolved app path prefix (only meaningful for
	// "app" scope; empty otherwise).
	AppPathPrefix string `json:"appPathPrefix"`
	// AccessMode is the resolved access mode ("funnel" or "tailnet").
	AccessMode string `json:"accessMode"`
	// AppsNode is the opt-in to the second node (an address for apps).
	AppsNode bool `json:"appsNode"`
	// AppsHostname is the node name the second address will use (the default
	// "<primary>-apps" when not overridden).
	AppsHostname string `json:"appsHostname"`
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
	if patch.ExposureScope != nil {
		merged.ExposureScope = patch.ExposureScope
	}
	if patch.AppPathPrefix != nil {
		merged.AppPathPrefix = patch.AppPathPrefix
	}
	if patch.AccessMode != nil {
		merged.AccessMode = patch.AccessMode
	}
	if patch.AppsNode != nil {
		merged.AppsNode = patch.AppsNode
	}
	if patch.AppsHostname != nil {
		merged.AppsHostname = patch.AppsHostname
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
		AuthKey:       strings.TrimSpace(os.Getenv(EnvAuthKey)),
		StateDir:      stateDir,
		Hostname:      strings.TrimSpace(os.Getenv(EnvHostname)),
		EdgeURL:       strings.TrimSpace(os.Getenv(EnvEdgeURL)),
		ExposureScope: NormalizeScope(os.Getenv(EnvScope)),
		AppPathPrefix: NormalizeAppPathPrefix(os.Getenv(EnvAppPath)),
		AccessMode:    NormalizeAccessMode(os.Getenv(EnvAccessMode)),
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
	if rc.ExposureScope != nil {
		// NormalizeScope coerces any value (including "") to a known scope,
		// so the file layer always yields a valid scope.
		out.ExposureScope = NormalizeScope(*rc.ExposureScope)
	}
	if rc.AppPathPrefix != nil {
		// The app path prefix is optional and MAY be cleared — an explicit
		// empty string in the file is honoured.
		out.AppPathPrefix = NormalizeAppPathPrefix(*rc.AppPathPrefix)
	}
	if rc.AccessMode != nil {
		// NormalizeAccessMode coerces any value (including "") to a known
		// mode, so the file layer always yields a valid access mode.
		out.AccessMode = NormalizeAccessMode(*rc.AccessMode)
	}
	if rc.AppsNode != nil {
		out.AppsNode = *rc.AppsNode
	}
	if rc.AppsHostname != nil {
		out.AppsHostname = strings.ToLower(strings.TrimSpace(*rc.AppsHostname))
	}
	// Defence in depth: an env layer that never set a scope still resolves
	// to a valid one.
	if out.ExposureScope == "" {
		out.ExposureScope = ScopePlatform
	}
	// Likewise for the access mode — an unset env layer resolves to the safe
	// public-Funnel default.
	if out.AccessMode == "" {
		out.AccessMode = AccessFunnel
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
		ExposureScope:     NormalizeScope(effective.ExposureScope),
		AppPathPrefix:     NormalizeAppPathPrefix(effective.AppPathPrefix),
		AccessMode:        NormalizeAccessMode(effective.AccessMode),
		AppsNode:          effective.AppsNode,
		AppsHostname:      AppsHostname(effective),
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

// EdgeCandidate is one well-known in-cluster Moses edge service the connector
// probes when auto-detecting MOSES_EDGE_URL. Probed in order; the first that
// resolves AND accepts a TCP connection wins.
type EdgeCandidate struct {
	// Label is a short human-readable name for the control panel.
	Label string
	// URL is the absolute edge URL the reverse proxy would target.
	URL string
	// host:port actually probed (kept separate so URL can carry a path-free
	// scheme//host form while the probe targets the right port).
	host string
}

// edgeCandidates is the ordered list of well-known in-cluster gateway /
// ingress service URLs the connector probes. The Moses operator installs an
// Envoy Gateway; a stock cluster may instead run ingress-nginx. The Moses
// gateway Service inside the platform namespace is tried first because that is
// what a Moses install actually fronts the /apps route with.
//
// LIMITATION — Envoy Gateway data-plane Services are NOT probeable by static
// name. Envoy Gateway names each Gateway's data-plane Service
// "envoy-<gwNs>-<gwName>-<hash>" (e.g. envoy-moses-moses-0cea4b3d in namespace
// envoy-gateway-system), where <hash> is derived per-Gateway and is not
// guessable. A deployed connector pod has no Kubernetes API access, so it
// cannot enumerate Services to discover that name — the entries below only
// cover the static, well-known names. In an Envoy Gateway deploy the operator
// /platform must inject the resolved edge via the MOSES_EDGE_URL env var
// (always preferred over this probe, see DetectEdge), or the user must set it
// manually under the control panel's Advanced → edge-URL field. Do NOT add a
// guessed hashed name here. (Platform-side auto-injection: CHAT-t4l6c.2.)
var edgeCandidates = []EdgeCandidate{
	{Label: "Moses gateway (moses namespace)", URL: "http://moses-gateway.moses.svc.cluster.local", host: "moses-gateway.moses.svc.cluster.local:80"},
	{Label: "Envoy Gateway (envoy-gateway-system)", URL: "http://envoy-gateway.envoy-gateway-system.svc.cluster.local", host: "envoy-gateway.envoy-gateway-system.svc.cluster.local:80"},
	{Label: "ingress-nginx controller", URL: "http://ingress-nginx-controller.ingress-nginx.svc.cluster.local", host: "ingress-nginx-controller.ingress-nginx.svc.cluster.local:80"},
}

// DetectEdgeURL probes the well-known in-cluster edge service DNS names and
// returns the first one that resolves and accepts a TCP connection. It returns
// ("", false) when none answers — the control panel then falls back to the
// Advanced manual edge-URL field. A platform-injected MOSES_EDGE_URL env value
// is always preferred over a probe (see DetectEdge).
//
// The probe is best-effort and time-boxed: each candidate gets a short dial
// timeout so a missing service does not stall the panel.
func DetectEdgeURL(ctx context.Context) (EdgeCandidate, bool) {
	for _, c := range edgeCandidates {
		dialCtx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", c.host)
		cancel()
		if err == nil {
			_ = conn.Close()
			return c, true
		}
	}
	return EdgeCandidate{}, false
}

// EnvEdgeURLConfigured reports whether the platform injected a usable
// MOSES_EDGE_URL at deploy time. When true the panel shows that value as the
// detected edge without running a network probe.
func EnvEdgeURLConfigured() (string, bool) {
	v := strings.TrimSpace(os.Getenv(EnvEdgeURL))
	return v, v != ""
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
