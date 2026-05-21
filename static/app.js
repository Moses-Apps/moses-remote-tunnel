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
    provider: document.getElementById('provider'),
    tailnet: document.getElementById('tailnet'),
    urlCard: document.getElementById('url-card'),
    urlLink: document.getElementById('url-link'),
    btnCopy: document.getElementById('btn-copy'),
    qr: document.getElementById('qr'),
    toggleText: document.getElementById('toggle-text'),
    btnToggle: document.getElementById('btn-toggle'),
    actionError: document.getElementById('action-error'),
  };

  var lastURL = '';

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
    el.btnToggle.disabled = false;
    if (running || enabled) {
      el.toggleText.textContent = running
        ? 'Remote access is on'
        : 'Remote access is starting';
      el.btnToggle.textContent = 'Disable';
      el.btnToggle.classList.add('danger');
    } else {
      el.toggleText.textContent = 'Remote access is off';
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

  // refresh fetches the current status and repaints.
  function refresh() {
    return fetch(base + '/api/v1/status')
      .then(function (r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      })
      .then(function (data) {
        render(data.tunnel);
      })
      .catch(function (e) {
        showError('Failed to reach the connector: ' + e.message);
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

  // Initial load + a gentle 10s poll so the badge tracks a tunnel that is
  // still coming up (tsnet "starting" -> "online").
  refresh();
  setInterval(refresh, 10000);
})();
