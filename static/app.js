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
  // If you add new fetch calls you MUST use the same pattern:
  //   CORRECT:  fetch(base + '/my/endpoint')
  //   WRONG:    fetch('/api/v1/something')   ← bypasses subpath, will 404
  // ────────────────────────────────────────────────────────────────────────
  var base = document.querySelector('base').href.replace(/\/$/, '');

  var el = {
    loading: document.getElementById('loading'),
    error: document.getElementById('error'),
    status: document.getElementById('status'),
    badge: document.getElementById('badge'),
    configBadge: document.getElementById('config-badge'),
    provider: document.getElementById('provider'),
    tailnet: document.getElementById('tailnet'),
    urlCard: document.getElementById('url-card'),
    urlLink: document.getElementById('url-link'),
    btnCopy: document.getElementById('btn-copy'),
    qr: document.getElementById('qr'),
    toggleText: document.getElementById('toggle-text'),
    btnToggle: document.getElementById('btn-toggle'),
    actionError: document.getElementById('action-error'),
    // Configuration form.
    configForm: document.getElementById('config-form'),
    cfgAuthKey: document.getElementById('cfg-authkey'),
    cfgEdgeURL: document.getElementById('cfg-edgeurl'),
    cfgHostname: document.getElementById('cfg-hostname'),
    btnSaveConfig: document.getElementById('btn-save-config'),
    configMsg: document.getElementById('config-msg'),
  };

  var lastURL = '';
  // configured tracks whether the connector has both an auth key and an edge
  // URL resolvable. The Enable button stays disabled until this is true.
  var configured = false;

  // renderConfig paints the configuration state from a secret-free config
  // view object: { authKeyConfigured, edgeURLConfigured, edgeURL, hostname }.
  // It NEVER receives the auth key — the input is write-only.
  function renderConfig(cfg) {
    cfg = cfg || {};
    configured = !!cfg.authKeyConfigured && !!cfg.edgeURLConfigured;

    if (el.configBadge) {
      el.configBadge.className = 'badge';
      if (configured) {
        el.configBadge.textContent = 'configured';
        el.configBadge.classList.add('on');
      } else {
        el.configBadge.textContent = 'not configured';
        el.configBadge.classList.add('off');
      }
    }

    // Prefill the non-secret fields so the user sees the current values; the
    // auth-key field is left blank on purpose (write-only). Only prefill when
    // the field is not currently focused, so a save in the background never
    // clobbers what the user is typing.
    if (el.cfgEdgeURL && document.activeElement !== el.cfgEdgeURL) {
      el.cfgEdgeURL.value = cfg.edgeURL || '';
    }
    if (el.cfgHostname && document.activeElement !== el.cfgHostname) {
      el.cfgHostname.value = cfg.hostname || '';
    }
  }

  // render paints the control panel from a tunnel snapshot object:
  //   { enabled, running, publicURL, provider, tailnet }
  function render(tunnel) {
    tunnel = tunnel || {};
    el.loading.hidden = true;
    el.error.hidden = true;
    el.status.hidden = false;

    el.provider.textContent = tunnel.provider || '—';
    el.tailnet.textContent = tunnel.tailnet || '—';

    // State badge.
    var running = !!tunnel.running;
    var enabled = !!tunnel.enabled;
    el.badge.className = 'badge';
    if (running) {
      el.badge.textContent = 'online';
      el.badge.classList.add('on');
    } else if (enabled) {
      el.badge.textContent = 'starting';
      el.badge.classList.add('pending');
    } else {
      el.badge.textContent = 'off';
      el.badge.classList.add('off');
    }

    // Public URL + QR — only shown when we actually have a URL.
    if (running && tunnel.publicURL) {
      el.urlCard.hidden = false;
      el.urlLink.textContent = tunnel.publicURL;
      el.urlLink.href = tunnel.publicURL;
      if (tunnel.publicURL !== lastURL) {
        lastURL = tunnel.publicURL;
        try {
          if (window.MosesQR) window.MosesQR.draw(el.qr, tunnel.publicURL);
        } catch (e) {
          // QR failure is non-fatal — the URL + copy button still work.
          console.warn('QR render failed: ' + e.message);
        }
      }
    } else {
      el.urlCard.hidden = true;
      lastURL = '';
    }

    // Enable/disable toggle.
    if (running || enabled) {
      // Disable is always available once the tunnel is up.
      el.btnToggle.disabled = false;
      el.toggleText.textContent = running
        ? 'Remote access is on'
        : 'Remote access is starting';
      el.btnToggle.textContent = 'Disable';
      el.btnToggle.classList.add('danger');
    } else {
      // Enable is gated on a configured connector — no auth key / edge URL,
      // no enable.
      el.btnToggle.disabled = !configured;
      el.toggleText.textContent = configured
        ? 'Remote access is off'
        : 'Remote access is off — configure the connector first';
      el.btnToggle.textContent = 'Enable';
      el.btnToggle.classList.remove('danger');
    }
  }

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

  // refresh fetches the current status and repaints. The /api/v1/status
  // response carries both a secret-free tunnel snapshot and a secret-free
  // config view; renderConfig runs first because render() gates the Enable
  // button on the resolved `configured` flag.
  function refresh() {
    return fetch(base + '/api/v1/status')
      .then(function (r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      })
      .then(function (data) {
        renderConfig(data.config);
        render(data.tunnel);
      })
      .catch(function (e) {
        showError('Failed to reach the connector: ' + e.message);
      });
  }

  // showConfigMsg paints the inline save feedback (ok or error).
  function showConfigMsg(msg, isError) {
    if (!el.configMsg) return;
    el.configMsg.textContent = msg;
    el.configMsg.hidden = false;
    el.configMsg.className = 'config-msg' + (isError ? ' error' : ' ok');
  }

  // saveConfig POSTs the configuration form to /api/v1/tunnel/config. The
  // auth-key field is sent ONLY when the user typed something — a blank field
  // means "keep the current key", so it is omitted from the request.
  function saveConfig(ev) {
    if (ev) ev.preventDefault();
    if (el.configMsg) el.configMsg.hidden = true;

    var body = {};
    var authKey = el.cfgAuthKey ? el.cfgAuthKey.value : '';
    if (authKey) body.tsAuthKey = authKey;
    // Edge URL + hostname are always sent so the user can update or clear
    // them. An empty edge URL is treated server-side as "not supplied".
    body.edgeURL = el.cfgEdgeURL ? el.cfgEdgeURL.value.trim() : '';
    body.hostname = el.cfgHostname ? el.cfgHostname.value.trim() : '';

    el.btnSaveConfig.disabled = true;
    el.btnSaveConfig.textContent = 'Saving…';

    fetch(base + '/api/v1/tunnel/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
      .then(function (r) {
        return r.json().then(function (b) {
          return { ok: r.ok, status: r.status, body: b };
        });
      })
      .then(function (res) {
        if (!res.ok) {
          var detail = (res.body && (res.body.detail || res.body.error)) || ('HTTP ' + res.status);
          showConfigMsg(detail, true);
          return;
        }
        // Clear the write-only auth-key field so the secret never lingers in
        // the DOM after a successful save.
        if (el.cfgAuthKey) el.cfgAuthKey.value = '';
        if (res.body && res.body.config) renderConfig(res.body.config);
        if (res.body && res.body.tunnel) render(res.body.tunnel);
        showConfigMsg('Configuration saved.', false);
      })
      .catch(function (e) {
        showConfigMsg('Request failed: ' + e.message, true);
      })
      .finally(function () {
        el.btnSaveConfig.disabled = false;
        el.btnSaveConfig.textContent = 'Save';
      });
  }

  // toggle posts to enable/disable then refreshes.
  function toggle() {
    clearActionError();
    var enabling = el.btnToggle.textContent === 'Enable';
    var path = enabling ? '/api/v1/tunnel/enable' : '/api/v1/tunnel/disable';
    el.btnToggle.disabled = true;
    el.btnToggle.textContent = enabling ? 'Enabling…' : 'Disabling…';

    fetch(base + path, { method: 'POST' })
      .then(function (r) {
        return r.json().then(function (body) {
          return { ok: r.ok, status: r.status, body: body };
        });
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
      .catch(function (e) {
        showActionError('Request failed: ' + e.message);
      })
      .finally(function () {
        el.btnToggle.disabled = false;
      });
  }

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
      navigator.clipboard.writeText(text).then(done).catch(function () {
        /* clipboard blocked — silent */
      });
    } else {
      // Legacy fallback.
      var ta = document.createElement('textarea');
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); done(); } catch (e) { /* ignore */ }
      document.body.removeChild(ta);
    }
  });

  el.btnToggle.addEventListener('click', toggle);
  if (el.configForm) el.configForm.addEventListener('submit', saveConfig);

  // Initial load + a gentle 10s poll so the badge tracks a tunnel that is
  // still coming up (tsnet "starting" -> "online").
  refresh();
  setInterval(refresh, 10000);
})();
