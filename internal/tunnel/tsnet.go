// tsnet.go — the production Funneler backed by tailscale.com/tsnet.
//
// This is the ONLY file in the package that imports tsnet; everything else
// works against the Funneler interface so the rest of the package (and its
// tests) stays tailnet-free.
//
// tsnet-vs-CLI (CHAT-t5d1u.6): tsnet.Server exposes ListenFunnel directly,
// which is exactly what this connector needs — embed a node, enable Funnel,
// get a stable net.Listener for public traffic. There is therefore no reason
// to fall back to the `tailscaled` + `tailscale funnel` CLI pattern: tsnet
// genuinely does Funnel. The CLI fallback documented in the README is the
// contingency if a future tsnet release drops ListenFunnel; it is not used.
//
// INTERACTIVE AUTH (Feature C). tsnet.Server.Up blocks until the node is
// Running, so it cannot surface a login URL for a node with no pre-set auth
// key. The interactive path therefore uses the non-blocking Start() and reads
// the login URL from the LocalClient status while the backend is in the
// "NeedsLogin" state — the user opens that URL once, authorizes the node, and
// tsnet persists the node creds in the state directory (Ephemeral=false) so a
// later Enable (and pod restarts) need no key at all.
package tunnel

import (
	"context"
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
		Hostname:  strings.TrimSpace(cfg.Hostname),
		AuthKey:   authKey,  // SECRET when set — consumed by tsnet, never logged
		Dir:       stateDir, // persisted volume → stable node identity
		Ephemeral: false,    // keep the node (and public hostname) stable
	}
}

// Start joins the tailnet, brings the node Up, derives the stable public URL
// from the node's MagicDNS name, and opens the Funnel listener on :443.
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

	// ListenFunnel enables Funnel and returns a listener for public traffic.
	// TLS is terminated by Tailscale; the listener yields plain HTTP conns.
	ln, err := t.srv.ListenFunnel("tcp", FunnelPort)
	if err != nil {
		_ = t.srv.Close()
		t.srv = nil
		return "", "", nil, err
	}
	return publicURL, tailnet, ln, nil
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
