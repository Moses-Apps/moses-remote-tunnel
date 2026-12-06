(function () {
  // ── MOSES ROUTING ──────────────────────────────────────────────────────
  // This file uses the pattern:  fetch(base + '/api/v1/...')
  //
  // `base` is resolved from the <base href="..."> tag injected by the
  // Moses static-serve layer. It already contains the full origin AND the
  // tenant/chart subpath, e.g. "https://host/apps/tenant/chart".
  //
  // The leading '/' that follows `base` is safe ONLY because `base`
  // includes the full origin+subpath — the browser treats the result as
  // an absolute URL, NOT a root-relative path.
  //
  //   CORRECT:  fetch(base + '/my/endpoint')
  //   WRONG:    fetch('/api/v1/something')   ← bypasses subpath, will 404
  // ────────────────────────────────────────────────────────────────────────
  var base = document.querySelector('base').href.replace(/\/$/, '');

  var el = {
    loading: document.getElementById('loading'),
    error: document.getElementById('error'),
    statusCard: document.getElementById('status-card'),
    setupCard: document.getElementById('setup-card'),
    badge: document.getElementById('badge'),
    toggleText: document.getElementById('toggle-text'),
    btnToggle: document.getElementById('btn-toggle'),
    actionError: document.getElementById('action-error'),
    // Connector URL.
    urlCard: document.getElementById('url-card'),
    urlCardTitle: document.getElementById('url-card-title'),
    urlReach: document.getElementById('url-reach'),
    urlLink: document.getElementById('url-link'),
    btnCopy: document.getElementById('btn-copy'),
    qr: document.getElementById('qr'),
    qrCaption: document.getElementById('qr-caption'),
    // Second address for apps.
    appsCard: document.getElementById('apps-card'),
    appsToggle: document.getElementById('apps-toggle'),
    appsStatus: document.getElementById('apps-status'),
    appsUrlRow: document.getElementById('apps-url-row'),
    appsUrl: document.getElementById('apps-url'),
    appsCopy: document.getElementById('apps-copy'),
    appsApprove: document.getElementById('apps-approve'),
    appsAuthLink: document.getElementById('apps-auth-link'),
    // Step 1 — interactive auth.
    step1Mark: document.getElementById('step-1-mark'),
    step1Status: document.getElementById('step-1-status'),
    btnConnectTS: document.getElementById('btn-connect-ts'),
    authLink: document.getElementById('auth-link'),
    advAuthToggle: document.getElementById('adv-auth-toggle'),
    advAuth: document.getElementById('adv-auth'),
    cfgAuthKey: document.getElementById('cfg-authkey'),
    // Step 2 — access mode + the mode-conditional sub-step.
    step2Mark: document.getElementById('step-2-mark'),
    accessFunnel: document.getElementById('access-funnel'),
    accessTailnet: document.getElementById('access-tailnet'),
    accessBlockFunnel: document.getElementById('access-block-funnel'),
    accessBlockTailnet: document.getElementById('access-block-tailnet'),
    funnelConfirm: document.getElementById('funnel-confirm'),
    // Step 3 — scope.
    step3Mark: document.getElementById('step-3-mark'),
    scopePlatform: document.getElementById('scope-platform'),
    scopeApp: document.getElementById('scope-app'),
    appPick: document.getElementById('app-pick'),
    cfgAppPath: document.getElementById('cfg-apppath'),
    // Step 4 — edge + save.
    step4Mark: document.getElementById('step-4-mark'),
    edgeValue: document.getElementById('edge-value'),
    advEdgeToggle: document.getElementById('adv-edge-toggle'),
    advEdge: document.getElementById('adv-edge'),
    cfgEdgeURL: document.getElementById('cfg-edgeurl'),
    cfgHostname: document.getElementById('cfg-hostname'),
    btnSave: document.getElementById('btn-save'),
    configMsg: document.getElementById('config-msg'),
  };

  var lastURL = '';
  // edgeDetectFailed remembers that the auto-detect probe resolved with
  // detected=false. It drives the explicit edge error state + auto-expand of
  // the Advanced manual-edge-URL block, and feeds the disabled-Enable hint so
  // the user is told the edge probe failed (rather than the generic
  // "finish steps 1–4" message). Cleared once a manual edge URL is saved.
  var edgeDetectFailed = false;
  // Resolved connector state, refreshed on every poll.
  var state = {
    configured: false,     // auth key OR completed interactive login + edge
    authKeyConfigured: false,
    edgeURLConfigured: false,
    edgeURL: '',
    scope: 'platform',
    appPathPrefix: '',
    accessMode: 'funnel',  // 'funnel' (public) | 'tailnet' (private)
    running: false,
    enabled: false,
    authenticated: false,  // step 1 done — node authorized
  };
  // funnelConfirmed persists the step-2 checkbox in localStorage — the server
  // cannot know whether the user edited their Tailscale ACL, so this single
  // bit of UX state lives client-side.
  var funnelConfirmed = false;
  try { funnelConfirmed = localStorage.getItem('moses-tunnel-funnel-ack') === '1'; } catch (e) { /* ignore */ }
  // authPollTimer is non-null while an interactive login is being polled.
  var authPollTimer = null;

  // ── small helpers ──────────────────────────────────────────────────────
  function showError(msg) {
    el.loading.hidden = true;
    el.error.textContent = msg;
    el.error.hidden = false;
  }
  function showActionError(msg) {
    el.actionError.textContent = msg;
    el.actionError.hidden = false;
  }
  function clearActionError() {
    el.actionError.hidden = true;
    el.actionError.textContent = '';
  }
  function showConfigMsg(msg, isError) {
    if (!el.configMsg) return;
    el.configMsg.textContent = msg;
    el.configMsg.hidden = false;
    el.configMsg.className = 'config-msg' + (isError ? ' error' : ' ok');
  }

  // setStepState paints a step's number badge: 'done', 'pending', or 'active'.
  function setStepState(mark, st) {
    if (!mark) return;
    mark.className = 'step-mark';
    if (st === 'done') {
      mark.classList.add('done');
      mark.textContent = '✓';
    } else {
      if (st === 'active') mark.classList.add('active');
      mark.textContent = mark.getAttribute('data-num') || mark.textContent;
    }
  }
  // Remember each step's original number so 'done' (✓) can be reverted.
  ['step1Mark', 'step2Mark', 'step3Mark', 'step4Mark'].forEach(function (k, i) {
    if (el[k]) el[k].setAttribute('data-num', String(i + 1));
  });

  // ── rendering ──────────────────────────────────────────────────────────

  // renderSteps repaints the four step badges + gating from current state.
  function renderSteps() {
    // Step 1 — connected to Tailscale (interactive auth done OR auth key set).
    var step1Done = state.authenticated || state.authKeyConfigured || state.running;
    setStepState(el.step1Mark, step1Done ? 'done' : 'active');
    if (el.step1Status) {
      el.step1Status.textContent = step1Done
        ? 'Connected'
        : (authPollTimer ? 'Waiting for you to authorize in Tailscale…' : '');
      el.step1Status.className = 'step-status' + (step1Done ? ' ok' : '');
    }
    if (el.btnConnectTS) {
      el.btnConnectTS.disabled = step1Done || !!authPollTimer;
      el.btnConnectTS.textContent = step1Done ? 'Connected' : 'Connect to Tailscale';
    }

    // Step 2 — access mode + its mode-conditional sub-step.
    //   funnel  → done once the user confirms the Funnel ACL (client-side bit).
    //   tailnet → done immediately: there is no public/manual step, ACL
    //             tightening is optional, so picking the mode completes step 2.
    var step2Done = state.accessMode === 'tailnet' || funnelConfirmed;
    setStepState(el.step2Mark, step2Done ? 'done' : 'pending');
    if (el.funnelConfirm) el.funnelConfirm.checked = funnelConfirmed;
    if (el.accessFunnel) el.accessFunnel.checked = state.accessMode !== 'tailnet';
    if (el.accessTailnet) el.accessTailnet.checked = state.accessMode === 'tailnet';
    if (el.accessBlockFunnel) el.accessBlockFunnel.hidden = state.accessMode === 'tailnet';
    if (el.accessBlockTailnet) el.accessBlockTailnet.hidden = state.accessMode !== 'tailnet';

    // Step 3 — a scope choice is always made (platform is the default), so
    // it is "done" once a valid choice is in place: platform always, app
    // only when an /apps/ path is present.
    var step3Done = state.scope === 'platform' ||
      (state.scope === 'app' && /^\/apps\/.+\//.test(state.appPathPrefix));
    setStepState(el.step3Mark, step3Done ? 'done' : 'pending');

    // Step 4 — edge configured.
    setStepState(el.step4Mark, state.edgeURLConfigured ? 'done' : 'active');

    // The Enable button is gated on every prerequisite.
    var ready = step1Done && step2Done && step3Done && state.edgeURLConfigured;
    // Edge is the ONLY missing gate when steps 1–3 are done but the edge URL
    // is still unconfigured — call that out specifically instead of the
    // generic "finish steps 1–4" message, especially after a failed probe.
    var edgeOnlyMissing = step1Done && step2Done && step3Done && !state.edgeURLConfigured;
    var hint = document.getElementById('final-hint');
    if (hint) {
      if (ready) {
        hint.textContent = 'All set — use the Enable button at the top to bring the tunnel up.';
      } else if (edgeOnlyMissing) {
        hint.textContent = edgeDetectFailed
          ? 'Edge URL not detected — set it under Advanced above, then the Enable button at the top turns on.'
          : 'Set the edge URL above (it is still detecting), then the Enable button at the top turns on.';
      } else {
        hint.textContent = 'Finish steps 1–4 above, then the Enable button at the top turns on.';
      }
    }
    if (!state.running && !state.enabled) {
      el.btnToggle.disabled = !ready;
    }
  }

  // renderConfig stores the secret-free config view and repaints scope/edge UI.
  function renderConfig(cfg) {
    cfg = cfg || {};
    state.authKeyConfigured = !!cfg.authKeyConfigured;
    state.edgeURLConfigured = !!cfg.edgeURLConfigured;
    state.edgeURL = cfg.edgeURL || '';
    state.scope = cfg.exposureScope === 'app' ? 'app' : 'platform';
    state.appPathPrefix = cfg.appPathPrefix || '';
    state.accessMode = cfg.accessMode === 'tailnet' ? 'tailnet' : 'funnel';
    state.configured = (state.authKeyConfigured || state.authenticated) && state.edgeURLConfigured;

    // Scope radios + app-path field.
    if (el.scopePlatform && el.scopeApp) {
      el.scopePlatform.checked = state.scope === 'platform';
      el.scopeApp.checked = state.scope === 'app';
    }
    if (el.appPick) el.appPick.hidden = state.scope !== 'app';
    if (el.cfgAppPath && document.activeElement !== el.cfgAppPath) {
      el.cfgAppPath.value = state.appPathPrefix || '';
    }

    // A configured edge URL clears any prior auto-detect failure so the row +
    // hint stop nagging once the user (or the env) supplies one.
    if (state.edgeURLConfigured) edgeDetectFailed = false;

    // Edge value (read-only display); the Advanced manual field mirrors it.
    // Don't clobber the explicit auto-detect error message: detectEdge() owns
    // the edge row when the probe failed and no manual URL is configured.
    if (el.edgeValue && !(edgeDetectFailed && !state.edgeURLConfigured)) {
      el.edgeValue.textContent = state.edgeURL || 'not detected';
      el.edgeValue.className = 'edge-value mono' + (state.edgeURL ? ' ok' : ' missing');
    }
    if (el.cfgEdgeURL && document.activeElement !== el.cfgEdgeURL) {
      el.cfgEdgeURL.value = state.edgeURL || '';
    }
  }

  // render paints the tunnel snapshot { enabled, running, publicURL, ... }.
  function render(tunnel) {
    tunnel = tunnel || {};
    el.loading.hidden = true;
    el.error.hidden = true;
    el.statusCard.hidden = false;
    el.setupCard.hidden = false;

    state.running = !!tunnel.running;
    state.enabled = !!tunnel.enabled;
    if (state.running) state.authenticated = true; // a live tunnel ⇒ authed

    // State badge + toggle.
    el.badge.className = 'badge';
    if (state.running) {
      el.badge.textContent = 'online';
      el.badge.classList.add('on');
    } else if (state.enabled) {
      el.badge.textContent = 'starting';
      el.badge.classList.add('pending');
    } else {
      el.badge.textContent = 'off';
      el.badge.classList.add('off');
    }

    if (state.running || state.enabled) {
      el.btnToggle.disabled = false;
      el.btnToggle.textContent = 'Disable';
      el.btnToggle.classList.add('danger');
      var scopeNote;
      if (state.running) {
        // WHERE it is reachable (access mode) + HOW MUCH (exposure scope).
        var reach = tunnel.accessMode === 'tailnet'
          ? 'on your Tailscale network only — never public'
          : 'on the public internet';
        var what = tunnel.exposureScope === 'app'
          ? 'exposing only ' + (tunnel.appPathPrefix || 'one app')
          : 'the whole platform is exposed';
        scopeNote = 'Remote access is on (' + reach + ') — ' + what;
      } else {
        scopeNote = 'Remote access is starting…';
      }
      el.toggleText.textContent = scopeNote;
    } else {
      el.btnToggle.textContent = 'Enable';
      el.btnToggle.classList.remove('danger');
      el.toggleText.textContent = 'Remote access is off';
    }

    // Connector URL + QR — the heading + exposure note reflect the mode.
    if (state.running && tunnel.publicURL) {
      el.urlCard.hidden = false;
      var isTailnet = tunnel.accessMode === 'tailnet';
      if (el.urlCardTitle) {
        el.urlCardTitle.textContent = isTailnet
          ? 'Your private Tailscale URL'
          : 'Your public URL';
      }
      if (el.urlReach) {
        el.urlReach.textContent = isTailnet
          ? 'Reachable only from your Tailscale network — never public. Open it on a device signed in to this tailnet.'
          : 'Reachable from the public internet — anyone with this link can reach Moses.';
        el.urlReach.className = 'url-reach' + (isTailnet ? ' private' : ' public');
      }
      if (el.qrCaption) {
        el.qrCaption.textContent = isTailnet
          ? 'Scan on a phone that has Tailscale'
          : 'Scan to open on a phone';
      }
      el.urlLink.textContent = tunnel.publicURL;
      el.urlLink.href = tunnel.publicURL;
      if (tunnel.publicURL !== lastURL) {
        lastURL = tunnel.publicURL;
        try {
          if (window.MosesQR) window.MosesQR.draw(el.qr, tunnel.publicURL);
        } catch (e) {
          console.warn('QR render failed: ' + e.message);
        }
      }
      // CHAT-t5d1u.15: once the tunnel is up and its hostname is known,
      // tell the person which hostname Moses has to approve (no request made).
      maybeProposeHostname(tunnel);
    } else {
      el.urlCard.hidden = true;
      lastURL = '';
      // Tunnel is down — clear the approval hint.
      renderProposeStatus('');
    }

    renderApps(tunnel);
    renderSteps();
  }

  // renderApps paints the optional second address (apps). Everything comes from
  // tunnel.apps; text goes in with textContent, and the login link is only used
  // when it is an https URL.
  var APPS_LABEL = {
    off: 'Off.',
    waiting: 'Waiting',
    starting: 'Starting',
    needs_login: 'Needs sign-in',
    up: 'Up',
    error: 'Could not start',
  };
  function renderApps(tunnel) {
    var a = (tunnel && tunnel.apps) || { phase: 'off' };
    if (!el.appsCard) return;
    el.appsCard.hidden = false;
    if (el.appsToggle) el.appsToggle.checked = !!a.enabled;
    var phase = a.phase || 'off';
    var head = APPS_LABEL[phase] || phase;
    var text = a.enabled
      ? head + (a.message && phase !== 'up' ? ' — ' + a.message : '')
      : 'Off. Your apps open through the address above.';
    if (a.enabled && !state.running && phase === 'off') {
      text = 'Starts after remote access is switched on.';
    }
    if (el.appsStatus) el.appsStatus.textContent = text;
    var up = a.enabled && phase === 'up' && a.publicURL;
    if (el.appsUrlRow) el.appsUrlRow.hidden = !up;
    if (up) {
      el.appsUrl.textContent = a.publicURL;
      el.appsUrl.href = a.publicURL;
    }
    if (el.appsApprove) {
      el.appsApprove.hidden = !up;
      if (up) {
        el.appsApprove.textContent =
          'Approve the second address in Moses as \u201cApps for ' + hostnameFromURL(tunnel.publicURL) + '\u201d.';
      }
    }
    if (el.appsAuthLink) {
      // The login link is not part of status (agents can read that). It comes
      // from the operator-gated auth/status route, only while sign-in is needed.
      var need = a.enabled && phase === 'needs_login';
      if (!need) {
        el.appsAuthLink.hidden = true;
      } else {
        fetch(base + '/api/v1/tunnel/auth/status')
          .then(function (r) { return r.ok ? r.json() : null; })
          .then(function (d) {
            var u = d && d.apps && d.apps.authURL;
            var ok = !!u && /^https:\/\//.test(u);
            el.appsAuthLink.hidden = !ok;
            if (ok) el.appsAuthLink.href = u;
          })
          .catch(function () { el.appsAuthLink.hidden = true; });
      }
    }
  }

  // ── data flow ──────────────────────────────────────────────────────────

  // refresh fetches /status and repaints. renderConfig runs before render
  // because the step gating depends on the resolved config.
  function refresh() {
    return fetch(base + '/api/v1/status')
      .then(function (r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      })
      .then(function (data) {
        renderConfig(data.config);
        render(data.tunnel);
        applyViewer(data.viewer);
      })
      .catch(function (e) {
        showError('Failed to reach the connector: ' + e.message);
      });
  }

  // applyViewer: a signed-in person without the operator role can SEE the
  // status but not operate the tunnel. Say so plainly and disable the controls
  // (the connector refuses their calls with 403 anyway).
  function applyViewer(viewer) {
    var node = document.getElementById('role-notice');
    var can = !viewer || viewer.canOperate !== false;
    if (node) {
      node.hidden = can;
      node.textContent = can
        ? ''
        : "You can see the tunnel's status. To start or change it, a workspace admin has to grant you the '" +
          ((viewer && viewer.requiredRole) || 'operator') +
          "' role for this app: open this app's \u22ef menu in Moses \u2192 Access & sharing \u2192 App Roles, and give yourself the role.";
    }
    if (!can) {
      [el.btnToggle, el.btnConnectTS, el.btnSave, el.appsToggle].forEach(function (b) {
        if (b) b.disabled = true;
      });
    }
  }

  // detectEdge auto-fills the edge URL from the connector's probe.
  function detectEdge() {
    return fetch(base + '/api/v1/tunnel/edge-detect')
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(function (d) {
        if (!d) return;
        if (d.detected && d.edgeURL) {
          edgeDetectFailed = false;
          if (el.edgeValue) {
            el.edgeValue.textContent = d.edgeURL + (d.label ? '  (' + d.label + ')' : '');
            el.edgeValue.className = 'edge-value mono ok';
          }
          // Persist the detected edge so Enable has it — but never clobber a
          // value the user already saved.
          if (!state.edgeURLConfigured) {
            saveConfig({ edgeURL: d.edgeURL }, true);
          }
        } else if (!state.edgeURLConfigured) {
          // Probe came back detected=false and no manual edge URL is on record.
          // Put the edge row into an explicit error state and auto-expand the
          // Advanced manual-edge-URL block so the field is visible. In an Envoy
          // Gateway deploy the real edge service has an unguessable hashed name
          // (envoy-<gwNs>-<gwName>-<hash>) that the static probe list cannot
          // find, so the manual field is the user's path forward.
          edgeDetectFailed = true;
          if (el.edgeValue) {
            el.edgeValue.textContent = "Couldn't auto-detect the Moses edge — enter it manually below";
            el.edgeValue.className = 'edge-value mono missing';
          }
          if (el.advEdge) el.advEdge.hidden = false;
          renderSteps();
        }
      })
      .catch(function () { /* detection is best-effort */ });
  }

  // saveConfig POSTs a partial runtime config. `silent` suppresses the inline
  // message (used for the auto-detected edge write).
  function saveConfig(body, silent) {
    if (!silent && el.configMsg) el.configMsg.hidden = true;
    return fetch(base + '/api/v1/tunnel/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body || {}),
    })
      .then(function (r) {
        return r.json().then(function (b) {
          return { ok: r.ok, status: r.status, body: b };
        });
      })
      .then(function (res) {
        if (!res.ok) {
          var detail = (res.body && (res.body.detail || res.body.error)) || ('HTTP ' + res.status);
          if (!silent) showConfigMsg(detail, true);
          return false;
        }
        if (res.body && res.body.config) renderConfig(res.body.config);
        if (res.body && res.body.tunnel) render(res.body.tunnel);
        if (!silent) showConfigMsg('Settings saved.', false);
        return true;
      })
      .catch(function (e) {
        if (!silent) showConfigMsg('Request failed: ' + e.message, true);
        return false;
      });
  }

  // saveFromForm gathers every editable field into one POST.
  function saveFromForm() {
    var body = {};
    var authKey = el.cfgAuthKey ? el.cfgAuthKey.value : '';
    if (authKey) body.tsAuthKey = authKey;

    body.accessMode = (el.accessTailnet && el.accessTailnet.checked) ? 'tailnet' : 'funnel';
    body.exposureScope = (el.scopeApp && el.scopeApp.checked) ? 'app' : 'platform';
    if (body.exposureScope === 'app') {
      body.appPathPrefix = el.cfgAppPath ? el.cfgAppPath.value.trim() : '';
    }
    // Edge URL + hostname are taken from the Advanced fields when shown; the
    // edge value is otherwise left untouched (auto-detected separately).
    if (el.advEdge && !el.advEdge.hidden) {
      body.edgeURL = el.cfgEdgeURL ? el.cfgEdgeURL.value.trim() : '';
      body.hostname = el.cfgHostname ? el.cfgHostname.value.trim() : '';
    }

    el.btnSave.disabled = true;
    el.btnSave.textContent = 'Saving…';
    saveConfig(body, false).then(function () {
      // Clear the write-only auth-key field after a save.
      if (el.cfgAuthKey) el.cfgAuthKey.value = '';
    }).finally(function () {
      el.btnSave.disabled = false;
      el.btnSave.textContent = 'Save settings';
    });
  }

  // ── Remote-access approval hint ────────────────────────────────────────
  //
  // Before Moses serves traffic arriving on the tunnel hostname, a tenant
  // admin has to approve that hostname (Moses → Remote Access). This panel
  // CANNOT request that approval itself, and it says so instead of failing
  // silently:
  //
  //   Deployed apps run on the separate "apps origin" (/apps/<tenant>/<slug>/)
  //   inside a sandboxed iframe. By design (platform: "no Moses session on the
  //   apps origin") the viewer's Moses cookies and CSRF token never reach app
  //   scripts, and a root-relative request such as '/api/v1/tenant/remote-
  //   access/hostnames/propose' lands on the apps origin, not on the Moses
  //   API. The earlier browser-side proposal therefore never reached the
  //   platform. (A request to the Moses API origin would need credentials this
  //   page does not have.)
  //
  // TODO(follow-up): replace this hint with the platform's app-side approval
  // request once that protocol exists (the connector must not invent one).

  // hostnameFromURL strips the scheme (and any path/port) from a tunnel
  // publicURL, yielding the bare DNS hostname the platform allowlist wants,
  // e.g. "https://node.tailnet.ts.net" -> "node.tailnet.ts.net".
  function hostnameFromURL(url) {
    var h = String(url || '').trim();
    h = h.replace(/^https?:\/\//, '');
    h = h.replace(/\/.*$/, '');
    h = h.replace(/:.*$/, '');
    return h.toLowerCase();
  }

  // renderProposeStatus paints the hint under the connector URL.
  function renderProposeStatus(msg, kind) {
    var node = document.getElementById('propose-status');
    if (!node) return;
    if (!msg) {
      node.hidden = true;
      node.textContent = '';
      return;
    }
    node.hidden = false;
    node.textContent = msg;
    node.className = 'propose-status' + (kind ? ' ' + kind : '');
  }

  // maybeProposeHostname tells the person which hostname Moses has to approve.
  // It makes no network request.
  function maybeProposeHostname(tunnel) {
    if (!tunnel || !tunnel.running || !tunnel.publicURL) return;
    var host = hostnameFromURL(tunnel.publicURL);
    if (!host) return;
    renderProposeStatus(
      'This panel cannot request approval from Moses (apps run on a separate origin without your Moses session). ' +
        'An admin must add ' + host + ' under Remote Access in Moses and approve it; until then Moses does not serve traffic on this address.',
      'warn',
    );
  }

  // ── interactive Tailscale auth (step 1) ────────────────────────────────

  function startAuthPoll() {
    if (authPollTimer) return;
    authPollTimer = setInterval(pollAuth, 2500);
  }
  function stopAuthPoll() {
    if (authPollTimer) {
      clearInterval(authPollTimer);
      authPollTimer = null;
    }
  }
  function applyAuth(auth) {
    auth = auth || {};
    if (auth.authURL && el.authLink) {
      el.authLink.href = auth.authURL;
      el.authLink.hidden = false;
    }
    if (auth.authenticated) {
      state.authenticated = true;
      if (el.authLink) el.authLink.hidden = true;
      stopAuthPoll();
      refresh();
    }
    renderSteps();
  }
  function pollAuth() {
    fetch(base + '/api/v1/tunnel/auth/status')
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(function (d) { if (d) applyAuth(d.auth); })
      .catch(function () { /* keep polling */ });
  }
  // initAuthState restores the interactive-auth state on page load. The tsnet
  // node lives in the CONNECTOR and stays authenticated across page reloads,
  // but state.authenticated is page-local — without this fetch a reload
  // rendered step 1 as "not connected" even though the node was already
  // joined (the "connection lost on refresh" bug). A login that was still in
  // progress when the page reloaded resumes polling so the step completes
  // without another button click.
  function initAuthState() {
    return fetch(base + '/api/v1/tunnel/auth/status')
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(function (d) {
        if (!d || !d.auth) return;
        applyAuth(d.auth);
        if (d.auth.inProgress && !d.auth.authenticated) startAuthPoll();
      })
      .catch(function () { /* best-effort — the user can re-click Connect */ });
  }
  function connectTailscale() {
    el.btnConnectTS.disabled = true;
    el.btnConnectTS.textContent = 'Starting…';
    fetch(base + '/api/v1/tunnel/auth/start', { method: 'POST' })
      .then(function (r) {
        return r.json().then(function (b) { return { ok: r.ok, status: r.status, body: b }; });
      })
      .then(function (res) {
        if (!res.ok) {
          var detail = (res.body && (res.body.detail || res.body.error)) || ('HTTP ' + res.status);
          showActionError('Could not start Tailscale sign-in: ' + detail);
          el.btnConnectTS.disabled = false;
          el.btnConnectTS.textContent = 'Connect to Tailscale';
          return;
        }
        clearActionError();
        applyAuth(res.body && res.body.auth);
        // Open the login page for the user as soon as we have a URL.
        if (res.body && res.body.auth && res.body.auth.authURL) {
          window.open(res.body.auth.authURL, '_blank', 'noopener');
        }
        startAuthPoll();
        renderSteps();
      })
      .catch(function (e) {
        showActionError('Request failed: ' + e.message);
        el.btnConnectTS.disabled = false;
        el.btnConnectTS.textContent = 'Connect to Tailscale';
      });
  }

  // ── enable / disable ───────────────────────────────────────────────────
  function toggle() {
    clearActionError();
    var enabling = el.btnToggle.textContent === 'Enable';
    var path = enabling ? '/api/v1/tunnel/enable' : '/api/v1/tunnel/disable';
    el.btnToggle.disabled = true;
    el.btnToggle.textContent = enabling ? 'Enabling…' : 'Disabling…';

    fetch(base + path, { method: 'POST' })
      .then(function (r) {
        return r.json().then(function (body) { return { ok: r.ok, status: r.status, body: body }; });
      })
      .then(function (res) {
        if (!res.ok) {
          var detail = (res.body && (res.body.detail || res.body.error)) || ('HTTP ' + res.status);
          showActionError(detail);
        }
        if (res.body && res.body.config) renderConfig(res.body.config);
        if (res.body && res.body.tunnel) {
          render(res.body.tunnel);
        } else {
          return refresh();
        }
      })
      .catch(function (e) { showActionError('Request failed: ' + e.message); })
      .finally(function () { el.btnToggle.disabled = false; });
  }

  // ── wiring ─────────────────────────────────────────────────────────────
  el.btnToggle.addEventListener('click', toggle);

  // Second address for apps: the switch is a normal runtime-config save; the
  // connector starts or stops the second node live and never touches the first.
  if (el.appsToggle) {
    el.appsToggle.addEventListener('change', function () {
      var want = el.appsToggle.checked;
      el.appsToggle.disabled = true;
      saveConfig({ appsNode: want }, false).then(function (ok) {
        if (!ok) el.appsToggle.checked = !want;
        el.appsToggle.disabled = false;
        refresh();
      });
    });
  }
  if (el.appsCopy) {
    el.appsCopy.addEventListener('click', function () {
      var v = el.appsUrl && el.appsUrl.textContent;
      if (!v || !navigator.clipboard) return;
      navigator.clipboard.writeText(v).then(function () {
        el.appsCopy.textContent = 'Copied';
        setTimeout(function () { el.appsCopy.textContent = 'Copy'; }, 1500);
      }).catch(function () {});
    });
  }
  if (el.btnConnectTS) el.btnConnectTS.addEventListener('click', connectTailscale);
  if (el.btnSave) el.btnSave.addEventListener('click', saveFromForm);

  if (el.funnelConfirm) {
    el.funnelConfirm.addEventListener('change', function () {
      funnelConfirmed = el.funnelConfirm.checked;
      try { localStorage.setItem('moses-tunnel-funnel-ack', funnelConfirmed ? '1' : '0'); } catch (e) { /* ignore */ }
      renderSteps();
    });
  }

  function onScopeChange() {
    var isApp = el.scopeApp && el.scopeApp.checked;
    if (el.appPick) el.appPick.hidden = !isApp;
    state.scope = isApp ? 'app' : 'platform';
    renderSteps();
  }
  if (el.scopePlatform) el.scopePlatform.addEventListener('change', onScopeChange);
  if (el.scopeApp) el.scopeApp.addEventListener('change', onScopeChange);

  // Access-mode radios (step 2): swap the mode-conditional sub-step and
  // re-gate — tailnet mode needs no Funnel-ACL confirmation.
  function onAccessChange() {
    state.accessMode = (el.accessTailnet && el.accessTailnet.checked) ? 'tailnet' : 'funnel';
    renderSteps();
  }
  if (el.accessFunnel) el.accessFunnel.addEventListener('change', onAccessChange);
  if (el.accessTailnet) el.accessTailnet.addEventListener('change', onAccessChange);
  if (el.cfgAppPath) {
    el.cfgAppPath.addEventListener('input', function () {
      state.appPathPrefix = el.cfgAppPath.value.trim();
      renderSteps();
    });
  }

  // bindAdvancedToggle wires a "show/hide Advanced" link to its block.
  function bindAdvancedToggle(link, block) {
    if (!link || !block) return;
    link.addEventListener('click', function (ev) {
      ev.preventDefault();
      block.hidden = !block.hidden;
    });
  }
  bindAdvancedToggle(el.advAuthToggle, el.advAuth);
  bindAdvancedToggle(el.advEdgeToggle, el.advEdge);

  // Copy-to-clipboard for the public URL.
  el.btnCopy.addEventListener('click', function () {
    var text = el.urlLink.textContent;
    if (!text || text === '—') return;
    var done = function () {
      el.btnCopy.textContent = 'Copied';
      el.btnCopy.classList.add('copied');
      setTimeout(function () {
        el.btnCopy.textContent = 'Copy';
        el.btnCopy.classList.remove('copied');
      }, 1500);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(done).catch(function () { /* blocked */ });
    } else {
      var ta = document.createElement('textarea');
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); done(); } catch (e) { /* ignore */ }
      document.body.removeChild(ta);
    }
  });

  // Copy-to-clipboard for the Tailscale ACL snippet (step 2).
  var btnCopyAcl = document.getElementById('btn-copy-acl');
  var aclSnippet = document.getElementById('acl-snippet');
  if (btnCopyAcl && aclSnippet) {
    btnCopyAcl.addEventListener('click', function () {
      var text = aclSnippet.textContent;
      var done = function () {
        btnCopyAcl.textContent = 'Copied';
        btnCopyAcl.classList.add('copied');
        setTimeout(function () {
          btnCopyAcl.textContent = 'Copy';
          btnCopyAcl.classList.remove('copied');
        }, 1500);
      };
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(done).catch(function () { /* blocked */ });
      } else {
        var ta = document.createElement('textarea');
        ta.value = text;
        document.body.appendChild(ta);
        ta.select();
        try { document.execCommand('copy'); done(); } catch (e) { /* ignore */ }
        document.body.removeChild(ta);
      }
    });
  }

  // Initial load: status, then edge auto-detect, then a gentle poll. The
  // auth-state restore runs in parallel — it only flips step 1 to done (or
  // resumes a half-finished login), so ordering against refresh is harmless.
  refresh().then(detectEdge);
  initAuthState();
  setInterval(refresh, 10000);
})();
