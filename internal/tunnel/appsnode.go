// appsnode.go — the optional SECOND tsnet node that serves Moses apps.
//
// Why a second node: Moses serves each remote address in exactly one role. The
// primary address serves Moses itself; apps need an address of their own so the
// platform can keep the two origins apart. This file runs that second node.
//
// What the second node is, precisely:
//   - its own tsnet.Server (own Hostname, own state directory <state>/apps on the
//     SAME volume), in the same access mode as the primary (Funnel or tailnet);
//   - one listener whose ONLY handler is the host-guarded reverse proxy to
//     MOSES_EDGE_URL (newAppsHandler). It never shares a mux with the control
//     server: there is no control panel and no tunnel API on it;
//   - supervised separately: it starts only after the primary is up AND the
//     primary address has been approved in Moses, and a failure or panic in it
//     never stops the primary.
//
// Opt-in: the node is off until the operator switches it on in the panel (the
// persisted runtime config, RuntimeConfig.AppsNode). There is no env var.
//
// APPROVAL GATE. The tunnel has no channel to the platform and may not invent
// one, so it cannot be TOLD that the primary address was approved. It observes
// the same thing any request from this pod observes: the platform's origin guard
// answers an unapproved public name with 403 (remote_access_host_not_approved /
// remote_access_not_approved) and an approved one with the Moses app, 200 (see
// edgeApprovalProbe). Until the probe sees a 2xx answer, the
// apps node is not started, so the first pending item the platform raises
// always names the primary address. The probe is a seam (ApprovalProbe) so the
// rule can change without touching the lifecycle.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// AppsStateDirName is the sub-directory of the primary state directory that
// holds the apps node's identity (same volume, no extra PVC).
const AppsStateDirName = "apps"

// appsHostnameSuffix is appended to the primary node name for the default
// apps node name.
const appsHostnameSuffix = "-apps"

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidAppsHostname reports whether v is usable as a tailnet node name (one DNS
// label, lower-case letters, digits and hyphens).
func ValidAppsHostname(v string) bool { return dnsLabel.MatchString(v) }

// AppsHostname returns the apps node name: the configured override when it is a
// valid label, otherwise "<primary>-apps" (the primary part is shortened so the
// whole name stays a legal 63-character label).
func AppsHostname(cfg Config) string {
	primary := strings.ToLower(EffectiveHostname(cfg))
	// An override equal to the primary's own name is ignored: two nodes must
	// never ask for the same name.
	if h := strings.ToLower(strings.TrimSpace(cfg.AppsHostname)); h != "" && ValidAppsHostname(h) && h != primary {
		return h
	}
	if max := 63 - len(appsHostnameSuffix); len(primary) > max {
		primary = strings.TrimRight(primary[:max], "-")
	}
	return primary + appsHostnameSuffix
}

// appsStateDir returns the state directory of the apps node.
func appsStateDir(cfg Config) string {
	dir := strings.TrimSpace(cfg.StateDir)
	if dir == "" {
		dir = DefaultStateDir
	}
	return filepath.Join(dir, AppsStateDirName)
}

// appsNodeConfig derives the apps node's Config from the primary's: own name,
// own state dir, same auth key and edge. The caller sets AccessMode to the
// primary's RUNNING mode (reconcileAppsLocked); this function copies whatever
// the config holds.
func appsNodeConfig(cfg Config) Config {
	c := cfg
	c.Hostname = AppsHostname(cfg)
	c.StateDir = appsStateDir(cfg)
	return c
}

// newAppsHandler is the ONLY handler the apps node's listener serves: the
// outermost host guard (this node's own public name, exact match) in front of
// the plain reverse proxy to the edge. Anything the guard refuses — the primary
// node's name, the local Moses host, an IP literal, an empty Host — is answered
// 421 before any forwarding. Nothing of the tunnel app itself is mounted here.
func newAppsHandler(cfg Config, publicURL string) (http.Handler, error) {
	proxy, err := newEdgeProxy(cfg.EdgeURL)
	if err != nil {
		return nil, err
	}
	return withHostGuard(proxy, publicURL), nil
}

// AppsPhase is the apps node's lifecycle phase as the panel shows it.
type AppsPhase string

const (
	// AppsOff — switched off (the default, and every 1.1.0 install).
	AppsOff AppsPhase = "off"
	// AppsWaiting — switched on, waiting for the primary address to be up and approved in Moses.
	AppsWaiting AppsPhase = "waiting"
	// AppsStarting — joining the tailnet and opening the listener.
	AppsStarting AppsPhase = "starting"
	// AppsNeedsLogin — an interactive Tailscale login is needed for this second node.
	AppsNeedsLogin AppsPhase = "needs_login"
	// AppsUp — serving.
	AppsUp AppsPhase = "up"
	// AppsError — could not start; Message says why and what to do. It retries slowly.
	AppsError AppsPhase = "error"
)

// AppsState is the snapshot of the apps node for the panel and for the
// agent-readable status endpoint. It carries no key and NO login link: the
// account-scoped Tailscale login link of the second node is served only through
// the operator-gated route (Manager.AppsAuthURL), exactly like the primary's.
// It never carries raw internal error text either (see describeAppsError).
type AppsState struct {
	// Enabled is the persisted opt-in.
	Enabled bool `json:"enabled"`
	// Phase is one of the AppsPhase values.
	Phase AppsPhase `json:"phase"`
	// Hostname is the node name the second address will use.
	Hostname string `json:"hostname"`
	// PublicURL is the second address once the node is up.
	PublicURL string `json:"publicURL"`
	// Message is one plain sentence about the current phase.
	Message string `json:"message"`
}

// ProbeResult is the three-way answer of an approval probe.
type ProbeResult int

const (
	// ProbeUnknown: no clear answer (transport error, 5xx such as "Moses is
	// starting", 429, a redirect, anything unexpected). Proves nothing either way.
	ProbeUnknown ProbeResult = iota
	// ProbeApproved: Moses serves the name (2xx).
	ProbeApproved
	// ProbeRefused: Moses refuses the name (403 from the origin guard, or 404).
	ProbeRefused
)

// refusalsToStop is how many consecutive "refused" probes stop a RUNNING node.
const refusalsToStop = 2

// ApprovalProbe asks whether Moses now serves the given public host name (that
// is, whether an admin approved it).
type ApprovalProbe func(ctx context.Context, edgeURL, host string) ProbeResult

// edgeApprovalProbe asks the Moses edge for "/" with the primary's public name
// as Host, as a request from this pod would arrive. 2xx = approved; 403 (the
// platform's origin guard for an unapproved name; expected, to be confirmed by
// the owner's spike) or 404 = refused; anything else (a transport error, 5xx
// including "Moses is starting", 429, a redirect) = unknown. Redirects are not
// followed. Nothing is sent that a visitor could not send; no platform API is
// called; the request carries no identity headers.
func edgeApprovalProbe(ctx context.Context, edgeURL, host string) ProbeResult {
	u, err := url.Parse(strings.TrimSpace(edgeURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ProbeUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(u.String(), "/")+"/", nil)
	if err != nil {
		return ProbeUnknown
	}
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("User-Agent", "moses-tunnel-approval-probe")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeUnknown
	}
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return ProbeApproved
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return ProbeRefused
	}
	return ProbeUnknown
}

// WithAppsFunneler swaps the Funneler factory used for the apps node only.
// Test seam; when unset the apps node uses the same factory as the primary.
func (m *Manager) WithAppsFunneler(f func() Funneler) *Manager {
	m.appsNewFunc = f
	return m
}

// WithApprovalProbe swaps the approval probe. Test seam.
func (m *Manager) WithApprovalProbe(p ApprovalProbe) *Manager {
	m.probe = p
	return m
}

// WithAppsTiming sets the approval poll interval and the retry backoff start.
// Test seam; production uses 15s and 30s.
func (m *Manager) WithAppsTiming(poll, backoff time.Duration) *Manager {
	m.appsPoll, m.appsBackoff = poll, backoff
	return m
}

// appsSupervisor is one running supervision loop for the apps node.
type appsSupervisor struct {
	cancel context.CancelFunc
	done   chan struct{}
	host   string       // node name the loop was started with
	lost   bool         // approval was lost once; the waiting text says so (supervisor goroutine only)
	srv    *http.Server // the serving listener's server while up (guarded by Manager.mu)
}

// errPrimaryNotApproved ends an attempt when the re-probe shows Moses no longer
// serves the primary address.
const lostApprovalMsg = "The first address is no longer approved in Moses, so the second address is switched off until it is approved again."

var errSameName = errors.New("the second node got the same name as the first address")

var errPrimaryNotApproved = errors.New("the first address is no longer approved")

// nextBackoff is the retry wait after a failed attempt: it starts over at base
// after an attempt that reached "up" (a healthy run), otherwise it doubles up to
// ten minutes.
func nextBackoff(cur, base time.Duration, reachedUp bool) time.Duration {
	if reachedUp {
		return base
	}
	if cur *= 2; cur > 10*time.Minute {
		cur = 10 * time.Minute
	}
	return cur
}

// WithAppsReprobe sets how often an up apps node re-checks that the primary is
// still approved (production: 2 minutes). Test seam.
func (m *Manager) WithAppsReprobe(d time.Duration) *Manager {
	m.appsReprobe = d
	return m
}

// setApps updates the apps snapshot under m.mu.
func (m *Manager) setApps(mut func(*AppsState)) {
	m.mu.Lock()
	mut(&m.apps)
	m.mu.Unlock()
}

func (m *Manager) phase(p AppsPhase, msg string) {
	m.mu.Lock()
	m.apps.Phase, m.apps.Message = p, msg
	m.appsAuthURL = ""
	m.mu.Unlock()
}

// AppsAuthURL returns the second node's Tailscale login link while it waits for
// a sign-in, else "". The link enrols a node into whoever opens it, so callers
// MUST be operator-gated (main.go serves it only on /tunnel/auth/status). It is
// never part of State, never logged.
func (m *Manager) AppsAuthURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.apps.Phase != AppsNeedsLogin {
		return ""
	}
	return m.appsAuthURL
}

// ReconcileAppsNode makes the apps node match the current Config and the
// primary's state: it starts the supervision loop when the apps node is
// switched on and the primary is running, and stops it otherwise. It is called
// by Enable (after the primary is up), by Disable/Shutdown (via teardown) and by
// the config handler after a change. It returns once the loop is started or
// stopped; it never waits for the second node to come up.
func (m *Manager) ReconcileAppsNode() {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.reconcileAppsLocked()
}

// reconcileAppsLocked is ReconcileAppsNode with opMu already held.
func (m *Manager) reconcileAppsLocked() {
	m.mu.Lock()
	cfg := m.cfg
	running := m.running
	primaryURL := m.public
	// The second node follows the primary's RUNNING access mode, never the saved
	// one: a saved change applies to the primary only at its next Enable, and the
	// second node must not become public while the primary is private.
	if running {
		cfg.AccessMode = m.runMode
	}
	sup := m.appsSup
	m.mu.Unlock()

	want := cfg.AppsNode && running
	wantHost := AppsHostname(cfg)

	// Refresh the static parts of the snapshot.
	m.setApps(func(a *AppsState) { a.Enabled = cfg.AppsNode; a.Hostname = wantHost })

	if sup != nil && (!want || sup.host != wantHost) {
		m.stopAppsLocked()
		sup = nil
	}
	if !want {
		m.setApps(func(a *AppsState) { *a = AppsState{Enabled: cfg.AppsNode, Phase: AppsOff, Hostname: wantHost} })
		if cfg.AppsNode && !running {
			m.phase(AppsWaiting, "Waiting for remote access to be switched on.")
		}
		return
	}
	if sup != nil {
		return
	}
	if NormalizeScope(m.runScopeSnapshot()) == ScopeApp {
		m.phase(AppsError, "The second address serves all of your apps, so it stays off while sharing is limited to one app. "+
			"Switch sharing to the whole platform, or switch the second address off.")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &appsSupervisor{cancel: cancel, done: make(chan struct{}), host: wantHost}
	m.mu.Lock()
	m.appsSup = s
	m.mu.Unlock()
	m.phase(AppsWaiting, "Waiting for the first address to be approved in Moses.")
	go m.superviseApps(ctx, s, cfg, primaryURL)
}

func (m *Manager) runScopeSnapshot() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runScope
}

// stopAppsLocked stops the supervision loop (and with it the apps node) and
// waits for it. opMu must be held.
func (m *Manager) stopAppsLocked() {
	m.mu.Lock()
	s := m.appsSup
	m.appsSup = nil
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		log.Printf("tunnel: apps node did not stop within 15s")
	}
}

// superviseApps runs the apps node until ctx is cancelled: wait for approval,
// start, serve, and on failure report in plain words and retry with backoff.
// A panic is contained here and never reaches the primary.
func (m *Manager) superviseApps(ctx context.Context, s *appsSupervisor, cfg Config, primaryURL string) {
	defer close(s.done)
	base := m.appsBackoff
	if base <= 0 {
		base = 30 * time.Second
	}
	backoff := base
	for ctx.Err() == nil {
		reachedUp, err := m.appsAttempt(ctx, s, cfg, primaryURL)
		if ctx.Err() != nil {
			return
		}
		// Details go to the log only (redacted); the status gets a small set of
		// plain messages (describeAppsError).
		log.Printf("tunnel: apps node: %s", RedactLoginURLs(fmt.Sprint(err)))
		if errors.Is(err, errPrimaryNotApproved) {
			s.lost = true
			m.phase(AppsWaiting, lostApprovalMsg)
			backoff = base
			continue
		}
		m.phase(AppsError, describeAppsError(err, cfg))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = nextBackoff(backoff, base, reachedUp)
	}
}

// appsAttempt is one start-to-stop run of the apps node. It returns when the
// node stopped or could not start; a nil error means ctx was cancelled.
func (m *Manager) appsAttempt(ctx context.Context, sup *appsSupervisor, primary Config, primaryURL string) (reachedUp bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	cfg := appsNodeConfig(primary)
	primaryHost := hostOf(primaryURL)

	// 1. Wait until Moses serves the primary address.
	if err := m.waitPrimaryApproved(ctx, cfg, primaryHost, sup.lost); err != nil {
		return false, err
	}

	// 2. Bring the node up.
	m.phase(AppsStarting, "Starting the second address…")
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return false, fmt.Errorf("state directory: %w", err)
	}
	newFunc := m.appsNewFunc
	if newFunc == nil {
		newFunc = m.newFunc
	}
	f := newFunc()
	defer f.Close()

	if strings.TrimSpace(cfg.AuthKey) == "" {
		if err := m.appsInteractiveLogin(ctx, f, cfg); err != nil {
			return false, err
		}
	}
	startCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	publicURL, _, ln, err := f.Start(startCtx, cfg)
	cancel()
	if err != nil {
		return false, err
	}
	apps := hostOf(publicURL)
	if apps == "" || apps == primaryHost {
		_ = ln.Close()
		return false, errSameName
	}
	handler, err := newAppsHandler(cfg, publicURL)
	if err != nil {
		_ = ln.Close()
		return false, err
	}

	// 3. Serve until stopped or the server fails.
	srv := newPublicServer(handler)
	m.mu.Lock()
	sup.srv = srv
	m.mu.Unlock()
	serveErr := make(chan error, 1)
	go func() {
		log.Printf("tunnel: apps node serving %s traffic -> %s (url %s)", NormalizeAccessMode(cfg.AccessMode), cfg.EdgeURL, publicURL)
		serveErr <- srv.Serve(ln)
	}()
	m.setApps(func(a *AppsState) {
		a.Phase, a.PublicURL = AppsUp, publicURL
		a.Message = "Approve the second address in Moses as Apps for " + primaryHost + "."
	})
	defer m.setApps(func(a *AppsState) { a.PublicURL = "" })

	reprobe := m.appsReprobe
	if reprobe <= 0 {
		reprobe = 2 * time.Minute
	}
	probe := m.probe
	if probe == nil {
		probe = edgeApprovalProbe
	}
	refused := 0
	tick := time.NewTicker(reprobe)
	defer tick.Stop()
	shutdown := func() {
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = srv.Shutdown(sctx)
	}
	for {
		select {
		case <-ctx.Done():
			shutdown()
			return true, nil
		case e := <-serveErr:
			if e == nil || errors.Is(e, http.ErrServerClosed) {
				return true, errors.New("the second address stopped serving")
			}
			return true, e
		case <-tick.C:
			// A definite "not served" answer (no error) stops the node; an error
			// (edge unreachable) proves nothing and leaves it running.
			// Only repeated, definite refusals stop a running node; an unclear
			// answer (edge restarting, 5xx, 429) changes nothing and does not
			// move the counter either way.
			switch probe(ctx, cfg.EdgeURL, primaryHost) {
			case ProbeApproved:
				refused = 0
			case ProbeRefused:
				if refused++; refused >= refusalsToStop && ctx.Err() == nil {
					shutdown()
					return true, errPrimaryNotApproved
				}
			}
		}
	}
}

// waitPrimaryApproved polls the approval probe until it reports served.
func (m *Manager) waitPrimaryApproved(ctx context.Context, cfg Config, primaryHost string, lost bool) error {
	probe := m.probe
	if probe == nil {
		probe = edgeApprovalProbe
	}
	poll := m.appsPoll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	for {
		res := probe(ctx, cfg.EdgeURL, primaryHost)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if res == ProbeApproved {
			return nil
		}
		msg := "Waiting for the first address to be approved in Moses."
		if lost {
			msg = lostApprovalMsg
		}
		if res == ProbeUnknown {
			msg = "Waiting for the first address to be approved in Moses (Moses gave no clear answer just now; it may be starting)."
		}
		m.phase(AppsWaiting, msg)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// appsInteractiveLogin signs the second node in without an auth key: it starts
// the node, surfaces the login link in the snapshot, and returns once the node
// is authenticated (immediately when its state directory already holds an
// identity from an earlier login).
func (m *Manager) appsInteractiveLogin(ctx context.Context, f Funneler, cfg Config) error {
	auth, ok := f.(InteractiveAuthenticator)
	if !ok {
		return ErrInteractiveAuthUnsupported
	}
	if err := auth.BeginAuth(ctx, cfg); err != nil {
		return err
	}
	for {
		st := auth.AuthSnapshot(ctx)
		if st.Authenticated {
			return nil
		}
		if st.AuthURL != "" {
			m.mu.Lock()
			m.apps.Phase = AppsNeedsLogin
			m.apps.Message = "The second address needs its own Tailscale sign-in. Use the sign-in link in this panel."
			m.appsAuthURL = st.AuthURL
			m.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// describeAppsError turns a start failure into one plain sentence that says what
// to do. It never includes the raw error (paths, addresses, links): the status
// is readable by agents, the detail goes to the log only.
func describeAppsError(err error, cfg Config) string {
	l := strings.ToLower(RedactLoginURLs(fmt.Sprint(err)))
	switch {
	case strings.Contains(l, "funnel not available") && strings.Contains(l, "node attribute"):
		return "Funnel is not allowed for the second address. In your Tailscale access policy, allow the funnel attribute for this node too " +
			"(the same nodeAttrs entry as for the first address, or its tag), then wait a minute. The first address keeps working."
	case strings.Contains(l, "funnel not available") && strings.Contains(l, "https"):
		return "HTTPS certificates are not enabled in your tailnet (Tailscale admin console, DNS). The first address keeps working."
	case errors.Is(err, context.DeadlineExceeded):
		return "The second address did not come up in time. If you use an auth key, it may be single-use or expired: " +
			"create a reusable key, or remove the key and sign in with the link instead. The first address keeps working."
	case errors.Is(err, errSameName):
		return "The second address was given the same name as the first one. Choose a different name for it, or remove the stale machine in the Tailscale admin console. The first address keeps working."
	case errors.Is(err, ErrInteractiveAuthUnsupported):
		return "This build cannot sign in interactively. Provide a reusable Tailscale auth key. The first address keeps working."
	}
	return "The second address could not start. The first address keeps working; it will try again shortly. The details are in the app's log."
}

// appsSnapshotLocked returns the apps snapshot with defaults filled in. m.mu
// must be held.
func (m *Manager) appsSnapshotLocked() AppsState {
	a := m.apps
	a.Enabled = m.cfg.AppsNode
	if a.Phase == "" {
		a.Phase = AppsOff
	}
	if a.Hostname == "" || a.Phase == AppsOff {
		a.Hostname = AppsHostname(m.cfg)
	}
	return a
}

// AppsStatus returns the secret-free apps node snapshot.
func (m *Manager) AppsStatus() AppsState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appsSnapshotLocked()
}
