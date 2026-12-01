// hardening.go — node-name, log-redaction, state-diagnostic and Host-guard helpers.
package tunnel

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// fallbackHostname is used when neither TS_HOSTNAME nor the platform wiring
// gives a node name.
const fallbackHostname = "moses-tunnel"

var nonLabelChars = regexp.MustCompile(`[^a-z0-9]+`)

// DefaultHostname is the tailnet node name used when none is configured.
//
// tsnet otherwise names the node after the executable ("server"), so every
// Moses tunnel on a tailnet registers as "server", "server-1", "server-2"...
// and the public URL (https://<node>.<tailnet>.ts.net) drifts every time the
// node key is lost. The default is "<app slug>-<tenant8>" — readable in the
// Tailscale admin console and unique per Moses install.
func DefaultHostname() string {
	slug := strings.Trim(nonLabelChars.ReplaceAllString(strings.ToLower(os.Getenv("MOSES_APP_SLUG")), "-"), "-")
	if slug == "" {
		slug = fallbackHostname
	}
	tenant := nonLabelChars.ReplaceAllString(strings.ToLower(os.Getenv("MOSES_TENANT_ID")), "")
	if tenant != "" && tenant != "localdev" {
		if len(tenant) > 8 {
			tenant = tenant[:8]
		}
		if len(slug) > 63-1-len(tenant) {
			slug = slug[:63-1-len(tenant)]
		}
		return strings.TrimRight(slug, "-") + "-" + tenant
	}
	if len(slug) > 63 {
		slug = slug[:63]
	}
	return strings.TrimRight(slug, "-")
}

// EffectiveHostname returns the configured node name, or DefaultHostname.
func EffectiveHostname(cfg Config) string {
	if h := strings.TrimSpace(cfg.Hostname); h != "" {
		return h
	}
	return DefaultHostname()
}

var (
	urlPattern    = regexp.MustCompile(`https?://\S+`)
	authKeyFormat = regexp.MustCompile(`tskey-[A-Za-z0-9_-]+`)
)

// RedactLoginURLs removes Tailscale login links and auth keys from a log line.
//
// tsnet prints its interactive login URL to the process log every few seconds
// while a node needs login. That URL authorises a node into the account of
// whoever opens it, and pod logs are readable by agents and log shippers; the
// person gets it through the control panel instead.
func RedactLoginURLs(s string) string {
	s = urlPattern.ReplaceAllString(s, "<link hidden - open the Moses Tunnel panel>")
	return authKeyFormat.ReplaceAllString(s, "tskey-<redacted>")
}

// DescribeState reports, for the boot log, whether the tsnet state directory
// already holds a node identity. "no node state" on a restart means the
// volume was lost (a new registration, a new "-N" hostname suffix).
func DescribeState(dir string) string {
	if _, err := os.Stat(dir); err != nil {
		return fmt.Sprintf("tsnet state dir %s not accessible: %v", dir, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tailscaled.state")); err != nil {
		return fmt.Sprintf("no node state in %s (first registration: a new node and hostname will be created)", dir)
	}
	return fmt.Sprintf("existing node state found in %s (node identity and hostname are reused)", dir)
}

// hostOf returns the lower-cased host of a URL or Host header value: no
// scheme, port or trailing dot.
func hostOf(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	if i := strings.Index(v, "://"); i >= 0 {
		v = v[i+3:]
	}
	if i := strings.IndexAny(v, "/?#"); i >= 0 {
		v = v[:i]
	}
	if h, _, err := net.SplitHostPort(v); err == nil {
		v = h
	}
	return strings.TrimSuffix(v, ".")
}

// withHostGuard forwards only requests addressed to the node's OWN public name.
//
// Funnel routes by SNI, but the Host header is client-chosen: without this an
// internet client could connect to the funnel hostname and send the platform's
// own Host, which the Moses edge routes, bypassing the approved-hostname
// allowlist (enforced only by Envoy host matching). Anything else is refused
// with 421 Misdirected Request and never reaches the edge. If the node's own
// name is unknown the guard fails closed. Client-supplied forwarding host
// headers are dropped; the Host header itself is left untouched for the
// platform's Origin==Host CSRF check.
func withHostGuard(next http.Handler, publicURL string) http.Handler {
	want := hostOf(publicURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want == "" || hostOf(r.Host) != want {
			log.Printf("tunnel: refused request for foreign Host %q (this node is %q)", r.Host, want)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = w.Write([]byte(`{"error":"misdirected_request","code":"E_MISDIRECTED_REQUEST"}`))
			return
		}
		r.Header.Del("X-Forwarded-Host")
		r.Header.Del("Forwarded")
		next.ServeHTTP(w, r)
	})
}
