// tsnet.go — the production Funneler backed by tailscale.com/tsnet.
//
// This is the ONLY file in the package that imports tsnet; everything else
// works against the Funneler interface so the rest of the package (and its
// tests) stays tailnet-free.
//
// tsnet-vs-CLI (CHAT-t5d1u.6): tsnet.Server exposes ListenFunnel AND ListenTLS
// directly, which is exactly what this connector needs — embed a node, open a
// listener, get a stable net.Listener. There is therefore no reason to fall
// back to the `tailscaled` + `tailscale funnel` CLI pattern: tsnet genuinely
// does both access modes. The CLI fallback documented in the README is the
// contingency if a future tsnet release drops these; it is not used.
//
// ACCESS MODE — listener selection. The two access modes use two tsnet APIs:
//
//   - AccessFunnel  → Server.ListenFunnel("tcp", ":443"). Tailscale Funnel
//     announces the node on the PUBLIC internet. Tailscale terminates TLS
//     upstream, so the returned listener yields plain HTTP connections.
//
//   - AccessTailnet → Server.ListenTLS("tcp", ":443"). The node listens on
//     the TAILNET ONLY — no public exposure. ListenTLS wraps the tailnet
//     listener in a tls.Config whose GetCertificate serves the node's real
//     <node>.<tailnet>.ts.net certificate (via LocalClient().GetCertificate).
//     The connector therefore terminates HTTPS itself, so Moses's Secure /
//     SameSite=None cookies hold for tailnet members. ListenTLS additionally
//     requires MagicDNS + HTTPS certificates enabled in the tailnet — it
//     returns a clear error if they are not, which the panel surfaces.
//
// INTERACTIVE AUTH (Feature C). tsnet.Server.Up blocks until the node is
// Running, so it cannot surface a login URL for a node with no pre-set auth
// key. The interactive path therefore uses the non-blocking Start() and reads
// the login URL from the LocalClient status while the backend is in the
// "NeedsLogin" state — the user opens that URL once, authorizes the node, and
// tsnet persists the node creds in the state directory (Ephemeral=false) so a
// later Enable (and pod restarts) need no key at all. Interactive auth is
// orthogonal to the access mode — it works identically in both.
package tunnel

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

// tsnetFunneler wraps a *tsnet.Server and implements Funneler plus the
// optional InteractiveAuthenticator capability.
type tsnetFunneler struct {
	srv *tsnet.Server
}

// newTSNetFunneler is the default Funneler factory used by NewManager.
func newTSNetFunneler() Funneler { return &tsnetFunneler{} }

// newServer builds the tsnet.Server for a Config. authKey is passed in
// explicitly so the interactive path can force it empty without mutating cfg.
func newServer(cfg Config, authKey string) *tsnet.Server {
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	return &tsnet.Server{
		// Never empty: tsnet would name the node after the binary ("server").
		Hostname:  EffectiveHostname(cfg),
		AuthKey:   authKey,  // SECRET when set — consumed by tsnet, never logged
		Dir:       stateDir, // persisted volume → stable node identity
		Ephemeral: false,    // keep the node (and public hostname) stable
		// tsnet prints the interactive login URL to the process log; keep it
		// (and any key) out of the log stream — the panel shows it instead.
		UserLogf: func(format string, a ...any) { log.Print(RedactLoginURLs(fmt.Sprintf(format, a...))) },
	}
}

// Start joins the tailnet, brings the node Up, derives the stable URL from the
// node's MagicDNS name, and opens the listener for the configured access mode.
//
// cfg.AccessMode selects the listener:
//   - AccessFunnel  → ListenFunnel(":443") — public-internet exposure.
//   - AccessTailnet → ListenTLS(":443")    — tailnet-only, HTTPS terminated
//     here with the node's own <node>.<tailnet>.ts.net certificate.
//
// When cfg.AuthKey is empty Start expects the node to already be authenticated
// — either from a prior interactive login persisted in the state dir, or via
// the interactive path having promoted this funneler. Up() will still block
// on a genuinely unauthenticated node; the Manager only calls Start with an
// auth key or after AuthSnapshot reports Authenticated.
//
// The auth key (cfg.AuthKey) flows straight into tsnet.Server.AuthKey and is
// never logged here.
func (t *tsnetFunneler) Start(ctx context.Context, cfg Config) (string, string, net.Listener, error) {
	// If BeginAuth already created the server (interactive path), reuse it so
	// the authenticated node identity is not discarded.
	if t.srv == nil {
		t.srv = newServer(cfg, cfg.AuthKey)
	}

	// Up blocks until the node is Running; status carries the MagicDNS name.
	status, err := t.srv.Up(ctx)
	if err != nil {
		_ = t.srv.Close()
		t.srv = nil
		return "", "", nil, err
	}

	publicURL, tailnet := publicURLFromStatus(status)

	ln, err := t.listenForMode(cfg)
	if err != nil {
		_ = t.srv.Close()
		t.srv = nil
		return "", "", nil, err
	}
	return publicURL, tailnet, ln, nil
}

// listenForMode opens the inbound listener for the configured access mode.
//
//   - AccessFunnel: ListenFunnel enables Tailscale Funnel and returns a
//     listener for PUBLIC traffic. TLS is terminated by Tailscale upstream;
//     the listener yields plain HTTP connections.
//   - AccessTailnet: ListenTLS announces ONLY on the tailnet and returns a
//     TLS listener wrapping the tailnet listener — HTTPS is terminated here
//     with the node's <node>.<tailnet>.ts.net certificate. ListenTLS requires
//     MagicDNS + HTTPS certs enabled in the tailnet and returns a descriptive
//     error otherwise.
func (t *tsnetFunneler) listenForMode(cfg Config) (net.Listener, error) {
	if NormalizeAccessMode(cfg.AccessMode) == AccessTailnet {
		return t.srv.ListenTLS("tcp", ListenPort)
	}
	return t.srv.ListenFunnel("tcp", ListenPort)
}

// BeginAuth starts a tsnet node WITHOUT an auth key (non-blocking) and kicks
// off Tailscale's interactive login. It implements InteractiveAuthenticator.
// After it returns the caller polls AuthSnapshot for the login URL and for
// completion. The created node identity is kept so the subsequent Start reuses
// the authenticated node.
func (t *tsnetFunneler) BeginAuth(ctx context.Context, cfg Config) error {
	t.srv = newServer(cfg, "") // interactive login — NO pre-set auth key

	// Start (not Up) connects without blocking until Running, so a node that
	// still NeedsLogin returns control here and the caller can read the URL.
	if err := t.srv.Start(); err != nil {
		_ = t.srv.Close()
		t.srv = nil
		return err
	}

	lc, err := t.srv.LocalClient()
	if err != nil {
		_ = t.srv.Close()
		t.srv = nil
		return err
	}
	// StartLoginInteractive nudges the backend to produce a fresh AuthURL.
	// A node already authenticated from persisted state simply stays Running;
	// an error here is non-fatal — the status poll still drives the UI.
	_ = lc.StartLoginInteractive(ctx)
	return nil
}

// AuthSnapshot reports the interactive-login state by reading the tsnet
// LocalClient status. It implements InteractiveAuthenticator. The returned
// AuthURL is NOT a secret (a one-time account-scoped authorization link).
func (t *tsnetFunneler) AuthSnapshot(ctx context.Context) AuthState {
	if t.srv == nil {
		return AuthState{}
	}
	lc, err := t.srv.LocalClient()
	if err != nil {
		return AuthState{InProgress: true}
	}
	status, err := lc.StatusWithoutPeers(ctx)
	if err != nil || status == nil {
		return AuthState{InProgress: true}
	}
	authed := status.BackendState == "Running" ||
		(status.HaveNodeKey && status.BackendState != "NeedsLogin" &&
			status.BackendState != "NeedsMachineAuth" && status.BackendState != "NoState")
	return AuthState{
		InProgress:    !authed,
		AuthURL:       status.AuthURL,
		BackendState:  status.BackendState,
		Authenticated: authed,
	}
}

// publicURLFromStatus extracts the stable public URL and the tailnet name
// from a tsnet Up status. The node's MagicDNS name (status.Self.DNSName) is
// the left-most label + the tailnet domain; buildPublicURL normalises it.
// Both values may be empty if the node has not fully come up — callers
// surface that as "running but URL not yet known".
func publicURLFromStatus(status *ipnstate.Status) (publicURL, tailnet string) {
	if status == nil {
		return "", ""
	}
	if status.CurrentTailnet != nil {
		tailnet = status.CurrentTailnet.Name
	}
	if status.Self != nil {
		publicURL = buildPublicURL(status.Self.DNSName)
	}
	return publicURL, tailnet
}

// Close tears the tsnet node down.
func (t *tsnetFunneler) Close() error {
	if t.srv == nil {
		return nil
	}
	err := t.srv.Close()
	t.srv = nil
	return err
}
