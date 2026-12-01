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
	"unicode/utf8"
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

// exactHost normalises a Host header for comparison: lower-case, one optional
// ":443", one optional trailing dot. Nothing else is tolerated, so "x/evil",
// "x:evil", "x?q", "u@x" or "x:8443" never equal the node name.
func exactHost(v string) string {
	v = strings.ToLower(v)
	v = strings.TrimSuffix(v, ":443")
	return strings.TrimSuffix(v, ".")
}

// strippedHeaderPrefixes are removed from every inbound internet request: a
// client must never supply forwarding information or platform identity.
var strippedHeaderPrefixes = []string{
	"x-forwarded-", "x-original-", "x-envoy-", "x-moses-", "x-real-ip", "x-client-ip",
	"forwarded", "x-user-", "x-tenant-", "x-forwarded",
}

// withHostGuard forwards only requests addressed to the node's OWN public name.
//
// Funnel routes by SNI, but the Host header is client-chosen: without this an
// internet client could connect to the funnel hostname and send the platform's
// own Host, which the Moses edge routes, bypassing the approved-hostname
// allowlist (enforced only by Envoy host matching). The match is EXACT (see
// exactHost); anything else, any absolute-form request target, and any TLS SNI
// other than the node's name is refused with 421 and never reaches the edge.
// If the node's own name is unknown the guard fails closed. Upstream then sees
// exactly the bare public name as Host (needed for the platform's Origin==Host
// CSRF check), client forwarding/identity headers are dropped, and the
// connector sets X-Forwarded-Proto itself (X-Forwarded-For is added by the
// reverse proxy from the real peer).
func withHostGuard(next http.Handler, publicURL string) http.Handler {
	want := hostOf(publicURL)
	refuse := func(w http.ResponseWriter, r *http.Request, why string) {
		log.Printf("tunnel: refused request (%s) for Host %q (this node is %q)", why, r.Host, want)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte(`{"error":"misdirected_request","code":"E_MISDIRECTED_REQUEST"}`))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case want == "":
			refuse(w, r, "node name unknown")
			return
		case r.URL.IsAbs() || r.URL.Host != "":
			refuse(w, r, "absolute-form request target")
			return
		case exactHost(r.Host) != want:
			refuse(w, r, "foreign host")
			return
		case r.TLS != nil && r.TLS.ServerName != "" && exactHost(r.TLS.ServerName) != want:
			refuse(w, r, "foreign SNI")
			return
		}
		if !utf8.ValidString(r.URL.Path) {
			http.Error(w, `{"error":"bad_path","code":"E_BAD_PATH"}`, http.StatusBadRequest)
			return
		}
		// Client Connection tokens may only be the ones a websocket needs: a
		// client must not be able to name (and so make the proxy drop) headers
		// the connector sets itself.
		var keep []string
		for _, tok := range strings.Split(strings.Join(r.Header.Values("Connection"), ","), ",") {
			switch strings.ToLower(strings.TrimSpace(tok)) {
			case "upgrade":
				keep = append(keep, "Upgrade")
			case "keep-alive":
				keep = append(keep, "keep-alive")
			case "close":
				keep = append(keep, "close")
			}
		}
		r.Header.Del("Connection")
		if len(keep) > 0 {
			r.Header.Set("Connection", strings.Join(keep, ", "))
		}
		for k := range r.Header {
			if strings.Contains(k, "_") { // X_Moses_User_ID and friends
				delete(r.Header, k)
				continue
			}
			lk := strings.ToLower(k)
			for _, p := range strippedHeaderPrefixes {
				if strings.HasPrefix(lk, p) {
					delete(r.Header, k)
					break
				}
			}
		}
		r.Header.Del("Host")
		r.Host = want
		r.Header.Set("X-Forwarded-Proto", "https")
		next.ServeHTTP(w, r)
	})
}
