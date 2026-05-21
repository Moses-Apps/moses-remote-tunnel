// config.go — environment wiring and the pure URL-derivation helper.
//
// Split out from tsnet.go so these helpers carry no tsnet import and stay
// fully unit-testable (config_test.go).
package tunnel

import (
	"os"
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

// ConfigFromEnv resolves the immutable tunnel Config from the process
// environment. The auth key is read but never logged.
func ConfigFromEnv() Config {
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

// AutoStartRequested reports whether MOSES_TUNNEL_AUTOSTART is truthy. The
// connector auto-starts the Funnel on boot only when this is set AND the
// tunnel is configured (see Manager.Configured). Default false: a fresh
// deploy does not expose the platform until a human opts in.
func AutoStartRequested() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvAutoEnable))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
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
