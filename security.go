// security.go — who may operate the tunnel, and response hardening.
//
// THREAT MODEL. This app can put the Moses install on the public internet, so
// "who may call the control routes" is the core control:
//
//  1. Agents. The platform's workspace-tool proxy turns every operation in
//     api/openapi.json into an MCP tool and calls the pod in-cluster with
//     X-Moses-MCP-Source / X-Moses-Tool-ID / X-Moses-API-Key-ID (and, for OIDC
//     apps, X-Moses-Gateway-Auth / X-Moses-Roles). The app gateway strips that
//     whole family from browser traffic, so its presence means "an agent (or an
//     in-cluster caller) is acting". Operator routes refuse it outright, and the
//     OpenAPI spec lists no operator operation, so an agent can neither see nor
//     call them.
//  2. Anonymous / around-the-gateway callers. On a deployed pod (MOSES_DEPLOYED=1)
//     the gateway delivers X-Moses-User-ID and X-Moses-Tenant-ID on every
//     authenticated request; a request without them is refused (fail closed).
//  3. Tenant members who should not operate it: optional exact role match via
//     MOSES_TUNNEL_OPERATOR_ROLE against X-Moses-App-Role (a role declared in
//     moses-app.config.json access.roles and granted by a tenant admin).
//
// RESIDUAL RISK (platform-side, documented in the README): X-Moses-* headers are
// only trustworthy when the pod is reachable solely through the gateway. A pod
// in the same namespace can reach the ClusterIP Service directly and forge them;
// the chart cannot ship a NetworkPolicy (the platform strips chart policies).
package main

import (
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/moses-platform/moses-tunnel/internal/config"
)

// agentMarkerHeaders are set by the platform only on in-cluster agent / App
// Tools calls and stripped by the gateway from every browser request.
var agentMarkerHeaders = []string{
	"X-Moses-MCP-Source",
	"X-Moses-Tool-ID",
	"X-Moses-API-Key-ID",
	"X-Moses-Gateway-Auth",
	"X-Moses-Roles",
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// gatewayIdentityRequired is true on a deployed pod unless explicitly relaxed
// with MOSES_TUNNEL_REQUIRE_GATEWAY_IDENTITY=false (escape hatch for a
// gateway that does not deliver identity headers).
func gatewayIdentityRequired() bool {
	if os.Getenv("MOSES_DEPLOYED") != "1" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MOSES_TUNNEL_REQUIRE_GATEWAY_IDENTITY"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func writeRefusal(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "code": "E_" + strings.ToUpper(code), "detail": msg})
}

// operatorRole is the app role a person needs to operate the tunnel. Control
// FAILS CLOSED: on a deployed pod an unset MOSES_TUNNEL_OPERATOR_ROLE means
// "operator". Only an explicitly EMPTY value opens control to every tenant member
// who can open the app (not recommended).
func operatorRole() string {
	if v, ok := os.LookupEnv("MOSES_TUNNEL_OPERATOR_ROLE"); ok {
		return strings.TrimSpace(v)
	}
	if os.Getenv("MOSES_DEPLOYED") == "1" {
		return "operator"
	}
	return ""
}

// roleReason is shown to the person (API detail and panel) when the role is missing.
func roleReason(role string) string {
	return "You can see the tunnel's status. To start or change it, a workspace admin has to grant you the '" + role +
		"' role for this app: open this app's \u22ef menu in Moses \u2192 Access & sharing \u2192 App Roles, and give yourself the role."
}

// operatorRefusal decides whether r may operate the tunnel. ok means allowed;
// otherwise status/code/msg describe the refusal. Pure: writes nothing.
func operatorRefusal(r *http.Request) (status int, code, msg string, ok bool) {
	for _, h := range agentMarkerHeaders {
		if r.Header.Get(h) != "" {
			log.Printf("tunnel: refused agent-marked call to %s %s (%s present)", r.Method, r.URL.Path, h)
			return http.StatusForbidden, "agent_forbidden", "remote access is operated by a person in the panel, not through agent tools", false
		}
	}
	if gatewayIdentityRequired() {
		if !uuidPattern.MatchString(strings.TrimSpace(r.Header.Get("X-Moses-User-ID"))) {
			return http.StatusUnauthorized, "sign_in_required", "sign in to Moses to operate remote access", false
		}
		if strictTenantCheckEnabled() && strings.TrimSpace(r.Header.Get("X-Moses-Tenant-ID")) == "" {
			return http.StatusForbidden, "tenant_required", "the request carries no tenant identity", false
		}
	}
	if strictTenantCheckEnabled() {
		if caller := strings.TrimSpace(r.Header.Get("X-Moses-Tenant-ID")); caller != "" && caller != config.SelfTenantID() {
			return http.StatusForbidden, "tenant_mismatch", "tenant mismatch", false
		}
	}
	if role := operatorRole(); role != "" && strings.TrimSpace(r.Header.Get("X-Moses-App-Role")) != role {
		return http.StatusForbidden, "role_required", roleReason(role), false
	}
	return 0, "", "", true
}

// requireOperator authorises a call to an operator route (state-changing, or
// one that hands out the Tailscale login link). It returns true after writing a
// refusal, in which case the caller must stop.
func requireOperator(w http.ResponseWriter, r *http.Request) bool {
	if status, code, msg, ok := operatorRefusal(r); !ok {
		writeRefusal(w, status, code, msg)
		return true
	}
	return false
}

// withSecurityHeaders adds response hardening to every response: no MIME
// sniffing, no referrer leakage (the panel links out to Tailscale), and
// no-store on the control API (login URL, runtime config).
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.Contains(r.URL.Path, "/api/v1/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
