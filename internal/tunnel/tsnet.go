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
package tunnel

import (
	"context"
	"net"
	"strings"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

// tsnetFunneler wraps a *tsnet.Server and implements Funneler.
type tsnetFunneler struct {
	srv *tsnet.Server
}

// newTSNetFunneler is the default Funneler factory used by NewManager.
func newTSNetFunneler() Funneler { return &tsnetFunneler{} }

// Start joins the tailnet, brings the node Up, derives the stable public URL
// from the node's MagicDNS name, and opens the Funnel listener on :443.
//
// The auth key (cfg.AuthKey) flows straight into tsnet.Server.AuthKey and is
// never logged here. Ephemeral is false so the node identity — and the public
// hostname — persists in cfg.StateDir across restarts.
func (t *tsnetFunneler) Start(ctx context.Context, cfg Config) (string, string, net.Listener, error) {
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		stateDir = DefaultStateDir
	}

	t.srv = &tsnet.Server{
		Hostname:  strings.TrimSpace(cfg.Hostname),
		AuthKey:   cfg.AuthKey, // SECRET — consumed by tsnet, never logged
		Dir:       stateDir,    // persisted volume → stable node identity
		Ephemeral: false,       // keep the node (and public hostname) stable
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
