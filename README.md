# Moses Tunnel

A Moses-deployed **connector app** that gives a desktop Moses install remote access through an embedded [Tailscale](https://tailscale.com/) node — so you can reach your workspaces, apps, and dashboard from elsewhere on a stable `https://<node>.<tailnet>.ts.net` URL.

It supports **two access modes**:

- **`funnel`** (default — public) — [Tailscale Funnel](https://tailscale.com/kb/1223/funnel): the connector is reachable from the **public internet**. Anyone with the URL can reach it; you opt in by adding the `funnel` node-attribute to your Tailscale ACL.
- **`tailnet`** (private — NEW) — the connector listens on the **tailnet only**: reachable solely by your own Tailscale devices, governed by Tailscale ACLs (a real firewall), with **zero public-internet exposure**. Devices that need access must have the Tailscale client installed — that is the accepted, intended tradeoff.

The access mode is **orthogonal** to the exposure scope (below): all four combinations are valid.

Built on the `fullstack-unified` Moses app template: one Go binary, plain HTML/CSS/JS frontend embedded via `//go:embed`, no build step, no separate frontend container.

## What it does

The single Go binary does **three jobs in one process**:

1. **HTTP control server** — the control-panel UI + `/health` + `/api/openapi.json` + the `/api/v1/*` control endpoints. This is the standard Moses app pattern: `MOSES_BASE_PATH` sub-path routing, the `withEmbeddingHeaders` (CSP/embedding) middleware, the BLF-J browser-logger meta tag, the `internal/config` tenant contract.
2. **Tunnel client** — a Tailscale node embedded via the [`tsnet`](https://pkg.go.dev/tailscale.com/tsnet) library. It joins a tailnet with an auth key (or an interactive login) and opens a listener: `ListenFunnel(":443")` for `funnel` mode (public, Tailscale terminates TLS upstream) or `ListenTLS(":443")` for `tailnet` mode (tailnet-only, HTTPS terminated in-process with the node's `<node>.<tailnet>.ts.net` certificate so Moses's `Secure` / `SameSite=None` cookies hold).
3. **Reverse proxy** — inbound traffic arriving over the listener is reverse-proxied (`net/http/httputil`) to the in-cluster Moses edge. The proxy is identical in both access modes; only the listener differs.

```
  funnel mode (public)                          tailnet mode (private)

  public internet                               your Tailscale devices
        │                                              │
        ▼                                              ▼
  Tailscale Funnel  ──►  moses-tunnel pod  ◄──  tailnet (WireGuard mesh)
  https://<node>.        ├─ tsnet node            governed by Tailscale ACLs
  <tailnet>.ts.net       ├─ reverse proxy  ──►  Moses edge (Gateway / ingress)
                         └─ control panel :8080   MOSES_EDGE_URL → /apps, /api, …
```

## ⚠️ Security: two independent axes

**Access mode** — *where* the connector is reachable:

- **`funnel`** (default) — the **public internet**. Convenient (the visiting device needs nothing) but anyone with the URL reaches your connector.
- **`tailnet`** — your **Tailscale network only**. Never on the public internet; Tailscale ACLs decide which of your tailnet members can reach it. The visiting device must have Tailscale installed.

**Exposure scope** — *how much* of Moses is reachable (applies in both access modes):

- **`platform`** (default) — **the ENTIRE Moses platform**: every workspace, every deployed app, every admin page. Anyone who reaches the URL hits your Moses login screen.
- **`app`** — **one designated deployed app only** (`/apps/<tenant>/<slug>/`), plus the minimal Moses platform-API subset a deployed app needs (`/api/v1/apps/...`, `/api/v1/browser-logs`). Every other path is answered with `404` *at the connector* — the login UI, `/auth`, admin APIs, and other apps never reach the edge.

`app` scope works cleanly for a **self-contained app**. An app that requires the Moses login (a `tenant`/`restricted`-access app) still needs the platform login UI, which is *not* exposed in `app` scope, so it may not fully work — use `platform` scope for those, or set the app to public access first.

Either way traffic still flows **through the Moses edge**: the gateway ForwardAuth and per-app access checks stay enforced. Neither axis bypasses platform auth — `tailnet` mode and `app` scope each narrow what is reachable. The connector does **not** auto-enable on a fresh deploy — it is opt-in.

Set up your **AI-provider OAuth** (Claude, Codex, Gemini, …) from the **local install**, not over the tunnel — provider login flows expect a loopback redirect.

## Compatibility

Release **1.2.0** is written against the current Moses platform and needs:

- **App model:** `templateApiVersion: moses-manager.eu/v1`; the pod gets its wiring as `.Values.env` / `.Values.globalEnv` (both are consumed, every name rendered once) and serves under `MOSES_BASE_PATH`.
- **Apps origin:** the panel is embedded in a sandboxed iframe on the separate apps origin. Every request is built from `<base href>`; no third-party origins (fonts and the QR generator are local); no reliance on `window.top`, Moses cookies or the Moses CSRF token. Because of that origin split the panel **cannot request remote-access approval itself**: it shows the hostname an admin must add and approve under *Remote Access* in Moses. (TODO: switch to the platform's app-side approval request once it exists.)
- **Gateway identity headers** (`X-Moses-User-ID`, `X-Moses-Tenant-ID`, `X-Moses-App-Role`) on every authenticated browser request, and the `X-Moses-*` family stripped from browser traffic — see *Who may call what* above. A platform without them locks the operator routes out; `MOSES_TUNNEL_REQUIRE_GATEWAY_IDENTITY=false` restores the old behaviour.
- **Pod hardening:** non-root uid/gid 1000, no privilege escalation, `drop: [ALL]`, seccomp `RuntimeDefault`, read-only root filesystem, no ServiceAccount token. Writable: `/tmp` (emptyDir) and the tsnet state PVC.
- **Storage:** a ReadWriteOnce PVC (default 100Mi, default StorageClass) with `helm.sh/resource-policy: keep` so the node key survives uninstall/redeploy.
- **Network (tsnet):** egress to DNS and HTTPS (443) to Tailscale's control plane and DERP relays; UDP (STUN 3478, direct WireGuard) is optional — without it traffic uses DERP over 443. Egress to the Moses edge service named by `MOSES_EDGE_URL`.
- **Toolchain:** Go 1.27.4, `tailscale.com` v1.106.1; runtime image `alpine:3.24.4`.

### Known limitations of 1.2.0 (read before enabling remote access)

- **(a) The public name is refused until an admin approves it.** Moses only serves hostnames on its remote-access allowlist. After the tunnel is up, an admin has to add the `*.ts.net` hostname shown in the panel under **Remote Access** in Moses (`RemoteAccessPanel.tsx`, tenant admin) and approve it. Without that, requests for the public name are refused (the platform's origin guard answers the tunnel pod with 403), by design.
- **(b) The panel cannot request that approval automatically yet.** Apps run on a separate origin without a Moses session, so the panel only shows the hostname to add. An app-side request needs a platform route that does not exist yet.
- **(c) Pods in the same project namespace can forge the gateway's identity headers** (`X-Moses-User-ID`, `X-Moses-Tenant-ID`) and call the control API directly until the platform restricts pod-to-pod access to apps or gives apps a way to verify the gateway. This is a known platform-side gap; the app cannot close it.
- **Control fails closed (operator role).** By default (`MOSES_TUNNEL_OPERATOR_ROLE=operator`, chart `access.operatorRole`) nobody can start, stop or reconfigure the tunnel, or read the login link, until a tenant admin grants the `operator` app role (declared in `moses-app.config.json`) under the app's menu → Access → App Roles. A signed-in person without it sees the status and a plain notice; the control routes answer 403 with the same reason. Setting the value to **empty** lets every tenant member who can open the app control the tunnel — **not recommended**.
- **(d) Delete the old `server`, `server-1` ... nodes in the Tailscale admin console.** The node is now named `<app slug>-<tenant8>` and the old URLs do not return.
- **Logs:** the chart sets `TS_NO_LOGS_NO_SUPPORT=true`, so tsnet uploads no node logs to Tailscale. Set `tailscale.uploadLogs: true` to opt out of that.
- **Path scope:** in `app` scope the connector refuses paths with dot segments, encoded slashes/dots/backslashes, `;`, `//`, control characters or double encoding (404) and forwards only the cleaned path, on a path-segment boundary.
- **Host:** the funnel handler accepts only the node's exact public name (optionally `:443`), rejects absolute-form targets and a foreign TLS SNI with 421, forwards that bare name as `Host`, and drops client headers whose name contains `_`, restricts client `Connection` tokens to `upgrade`/`keep-alive`/`close` (WebSockets keep working), refuses paths that are not valid UTF-8 (e.g. `%c0%ae`), drops client `X-Forwarded-*`, `Forwarded`, `X-Original-*`, `X-Envoy-*` and `X-Moses-*` headers (it sets `X-Forwarded-Proto` itself).

### What changed in 1.2.0

- **A second address for apps (optional, off by default).** A second Tailscale node of this same app, named `<first node>-apps` by default, so Moses can serve your apps on an address of their own. Switch it on in the panel (*Second address for apps*). Nothing changes for an install that does not: a 1.1.0 install upgrades to the same single node. The setting is stored by the app (`appsNode` in `runtime-config.json`); there is no new environment variable.
- **It starts only after the first address is approved in Moses.** The app cannot be told that; it asks the Moses edge for `/` with the first address as `Host` (as a request from this pod arrives) and sorts the answer three ways: **2xx = approved**, **403 or 404 = refused** (the platform's origin guard answers an unapproved name with 403; expected, to be confirmed by the spike), and anything else (a network error, a 5xx such as "Moses is starting", 429, a redirect) = **no clear answer**. The node starts only on "approved". It re-checks every 2 minutes and switches the second node off only after **two refusals in a row**; a "no clear answer" changes nothing, so a Moses restart does not tear down a healthy node. Two 404s (or 403s) in a row, about 4 minutes, stop the second node until the next approved answer; if a Moses upgrade answers the first address with 404 for that long, the second address goes off and comes back by itself afterwards. Until then the panel says it is waiting. No platform API is called.
- **Then approve the second address in Moses as *Apps for <first address>*.** The first request that arrives on it raises the usual pending remote-access item.
- **Same rules on both nodes.** Each node has its own exact host guard (only its own name; the other node's name, the Moses host, an IP or an empty Host get `421` before anything is forwarded), forwards the public `Host` unchanged to `MOSES_EDGE_URL`, and handles client headers exactly as before. The apps node serves only that proxy: no control panel and no API of this app on it.
- **The first address is never taken down by the second.** If the second node cannot start (no reusable auth key, Funnel not allowed for it in the tailnet policy, HTTPS certificates off) the panel says what to do in plain words and the app retries slowly; a crash in it is contained. It stays off while sharing is limited to one app.
- **Same access mode, same auth.** The second node uses the first one's **running** access mode (Funnel or tailnet; a saved-but-not-yet-applied change does not count, so a private first address never gets a public second one) and the same auth key; with interactive sign-in it needs its own sign-in link (shown in the panel). An auth key must be **reusable** to enrol two nodes. Funnel must be allowed for both nodes in your tailnet policy.
- **State and memory.** The second node keeps its identity in the `apps` sub-directory of the existing state volume (no extra volume). The memory limit default goes from 256 Mi to 384 Mi with request 128 Mi (estimate, not measured; `services[0].resources` in `helm/values.yaml`); the chart sets `GOMEMLIMIT` to 85% of that limit so Go collects garbage before the kernel kills the pod.
- **Shared fate (limit).** Both nodes live in one process. A panic in the app's own supervisor is contained, but a panic inside tsnet's goroutines cannot be recovered in-process: the whole pod restarts (both addresses go down briefly and come back from state).
- **Hardening.** Both public listeners have a header-read timeout (15 s) and an idle timeout (2 min); there is no overall read/write timeout, so WebSockets and long streams are unaffected. A retry after a healthy run starts again at the short wait. Changes to the switch or the name are logged with the operator's id.
- **Names.** `appsHostname` must differ from the first address's node name (400 otherwise).
- **Status never carries the second node's sign-in link or raw error text** (agents can read status): the link is on the operator-only `auth/status` route, error details are in the pod log.
- Not verified by the maintainers: two `tsnet.Server`s in one process with Funnel on both, certificates for both, and the real memory use need a real Tailscale account; see the release notes of this version for the spike.

### What changed in 1.1.0

- **Security (Host pinning):** the reverse proxy now forwards only requests whose `Host` is the node's own `<node>.<tailnet>.ts.net` name; any other Host gets `421` and never reaches the Moses edge (Funnel routes by SNI, the Host header is client-chosen, so before this an internet client could send the platform's own Host and bypass the approved-hostname allowlist, which the edge enforces only by Host matching). Client `X-Forwarded-Host`/`Forwarded` are dropped; the Host header itself is still passed through unchanged for the platform's Origin==Host CSRF check.
- **Security:** agents can no longer open, close or reconfigure remote access, or read the Tailscale login link (OpenAPI trimmed to read-only; operator routes refuse agent-marked calls; gateway identity required on a deployed pod; optional role). The login link is no longer written to the pod log. API responses are `no-store`.
- **Stable node:** the node is named `<app slug>-<tenant8>` instead of `server`; the state PVC is kept on uninstall; the boot log says whether a node identity was found.
- **Panel:** no Google Fonts request; truthful approval hint instead of a silent failed proposal.
- **Chart:** hardened pod/container security contexts, `/tmp` emptyDir, `tailscale.hostname`.
- **Dependencies:** `tailscale.com` 1.98.2 → 1.106.1, Go 1.26.4 → 1.27.4, alpine 3.21 (end of life) → 3.24.4, images pinned by digest; `renovate.json` covers go.mod and both Dockerfile images.
- If you earlier registered nodes called `server`, `server-1` … remove the stale ones in the Tailscale admin console; the new node name is different and the old URL will not return.

## Guided setup

The control panel walks you through four numbered steps and automates everything it can:

1. **Connect to Tailscale** — *interactive* login. Click the button; the connector starts a Tailscale node, surfaces a `https://login.tailscale.com/...` URL, and you authorize the node in your Tailscale account in a browser. No auth key to generate or paste. tsnet persists the node creds on the connector's volume, so you do this once. (An auth-key field stays available under *Advanced* as a fallback.)
2. **Choose how to reach Moses** — pick the **access mode**, then a mode-conditional sub-step:
   - **`funnel`** (public) — the panel shows the one irreducible manual step: turn on Funnel by adding the `funnel` node-attribute to your [Tailscale ACL](https://tailscale.com/kb/1223/funnel) (a copy-paste `nodeAttrs` snippet is provided), then tick the confirmation box.
   - **`tailnet`** (private) — there is **no public step**. The panel explains that each device needing access must have the Tailscale client installed and be on the same tailnet, and (optionally) how to restrict which tailnet members reach the connector via a Tailscale ACL grant.
3. **Choose what to expose** — whole platform or one app (the exposure scope above).
4. **Review and enable** — the in-cluster **edge URL is auto-detected** (the panel probes the well-known gateway/ingress service DNS; an *Advanced* manual override is offered if detection fails). The hostname auto-defaults. Then enable.

The connector-URL card and the on-state banner reflect the active mode: `funnel` reads "reachable from the public internet"; `tailnet` reads "reachable only from your Tailscale network — never public".

## Key design choices

### tsnet, not the `tailscale` CLI

`tsnet.Server` exposes both listeners this connector needs directly: `ListenFunnel` (public-internet exposure) and `ListenTLS` (tailnet-only, HTTPS terminated in-process with the node's own certificate). There is therefore **no reason to shell out** to `tailscaled` — tsnet genuinely does both access modes, and a one-process design is simpler and has no daemon to supervise. The CLI fallback is documented here only as a contingency: if a future `tsnet` release drops these APIs, install `tailscale` in the `Dockerfile` and run `tailscaled` as a sidecar. **It is not used today.**

### `tailnet` mode terminates HTTPS itself

In `funnel` mode Tailscale terminates TLS upstream and the in-process listener yields plain HTTP. In `tailnet` mode there is no upstream terminator, so the connector terminates HTTPS itself: `tsnet.Server.ListenTLS` wraps the tailnet listener in a `tls.Config` whose `GetCertificate` serves the node's real `<node>.<tailnet>.ts.net` Let's Encrypt certificate (via `LocalClient().GetCertificate`). This is what lets Moses's `Secure` / `SameSite=None` cookies work for tailnet members — a plain-HTTP listener would break them. `ListenTLS` requires MagicDNS + HTTPS certs enabled in the tailnet and returns a clear error otherwise, which the panel surfaces.

### Stable public hostname → persistent volume

The tsnet node identity is stored in a state directory (`TS_STATE_DIR`, default `/var/lib/moses-tunnel/tsnet`). If that directory were lost on every pod restart, the public hostname would change each time. The Helm chart therefore mounts a small **PersistentVolumeClaim** (`helm/templates/pvc.yaml`, 100 Mi) at the state directory, and the deployment uses a `Recreate` strategy so two pods never contend for the `ReadWriteOnce` volume.

### Host header is preserved

The reverse proxy **does not rewrite the inbound `Host` header**. The Moses platform's CSRF defence checks `Origin == Host`; a browser reaching the connector (over Funnel or over the tailnet) sends the `<node>.<tailnet>.ts.net` hostname in both. Rewriting `Host` to the in-cluster service name would make every mutating request fail the CSRF check. The proxy's `Director` therefore sets only the outbound URL scheme/host for routing and leaves `req.Host` untouched. WebSockets (`/api/v1/ai/ws`) carry through because `httputil.ReverseProxy` transparently handles `Connection: Upgrade`. The proxy is identical in both access modes — only the listener differs.

### The auth key is a secret

`TS_AUTHKEY` is consumed by `tsnet` and is **never** logged, never returned by any endpoint, and never written to a ConfigMap or values file. It is supplied via a Kubernetes Secret **or** the runtime-config file (see below). The `/api/v1/status` and `/api/v1/tunnel/config` payloads are structurally secret-free — they report an `authKeyConfigured` boolean, never the key.

### Runtime configuration — no redeploy

The connector resolves its config from **two layers**:

| Layer | Source | Role |
|---|---|---|
| env | `TS_AUTHKEY` / `MOSES_EDGE_URL` / `TS_HOSTNAME` / `MOSES_TUNNEL_SCOPE` / `MOSES_TUNNEL_APP_PATH` / `MOSES_TUNNEL_ACCESS_MODE` | Deploy-time default, wired once via Helm. |
| file | `runtime-config.json` inside `TS_STATE_DIR` | Runtime user config, written by the control panel. **Overrides** env field-by-field. Carries `tsAuthKey` / `edgeURL` / `hostname` / `enabled` / `exposureScope` / `appPathPrefix` / `accessMode`. |

This means a **deployed** connector can be (re)configured straight from its control panel — no `helm upgrade`. The persisted file lives on the same PVC as the tsnet node keys (the connector's own `ReadWriteOnce` volume), is written **mode 0600**, and holds the auth key as a secret that is never logged or echoed. Saving **merges**: a `POST /api/v1/tunnel/config` only updates the fields it carries, so a blank auth-key field keeps the current key.

The file also records the last **enable intent** (`enabled: true/false`). On boot the connector resumes remote access — in whichever access mode was persisted — when `MOSES_TUNNEL_AUTOSTART` is set **or** the persisted file records `enabled: true`. A human who turned remote access on once gets it back after a pod restart. A fresh deploy with no persisted file still exposes nothing until someone opts in.

## Layout

```
moses-tunnel/
├── moses-app.config.json     # appType: hybrid, 1 docker image
├── helm/                     # agent-deployed-app chart
│   ├── Chart.yaml
│   ├── values.yaml           # tailscale.*, edge.url, exposure.*, access.mode
│   └── templates/
│       ├── deployment.yaml   # tunnel env + PVC mount + Recreate strategy
│       ├── service.yaml
│       ├── pvc.yaml          # tsnet state volume (stable hostname)
│       └── _helpers.tpl
├── Dockerfile                # multi-stage Go build (golang:1.26.4-alpine)
├── go.mod                    # module github.com/moses-platform/moses-tunnel
├── main.go                   # control server + handlers
├── main_test.go
├── internal/
│   ├── config/               # MOSES_TENANT_ID self-identity contract
│   │   ├── moses.go
│   │   └── moses_test.go
│   └── tunnel/               # the tunnel + reverse proxy
│       ├── tunnel.go         # Manager: enable/disable, reverse proxy
│       ├── tsnet.go          # the only file importing tailscale.com/tsnet
│       ├── appsnode.go       # optional second node (apps address): gate, guard, supervision
│       ├── config.go         # env wiring + persisted runtime config + URL helper
│       ├── tunnel_test.go    # incl. Host-preservation acceptance test
│       └── config_test.go
├── api/
│   └── openapi.json          # OpenAPI 3.x spec → MCP tool autoreg
├── static/                   # embedded into the binary at build time
│   ├── index.html            # control panel
│   ├── style.css
│   ├── app.js
│   ├── qrcode.js             # tiny vendored QR generator (no CDN)
│   ├── favicon.svg
│   └── moses-browser-logger.js
└── skills/
    └── usage.md
```

## Control endpoints

All registered under `MOSES_BASE_PATH` (collapses to the bare path for standalone deploys).

**Who may call what.** Routes marked *operator* are refused for any request carrying an agent / App Tools marker header (`X-Moses-MCP-Source`, `X-Moses-Tool-ID`, `X-Moses-API-Key-ID`, `X-Moses-Gateway-Auth`, `X-Moses-Roles` — the app gateway strips these from browser traffic) with `403 agent_forbidden`. On a deployed pod (`MOSES_DEPLOYED=1`) they also need the gateway-delivered `X-Moses-User-ID` (a UUID) and `X-Moses-Tenant-ID` (matching this app's tenant), else `401`/`403` (fail closed). If `MOSES_TUNNEL_OPERATOR_ROLE` is set, `X-Moses-App-Role` must equal it. Only `GET /health` and `GET /api/v1/status` are in `api/openapi.json`, so agents get read-only App Tools and cannot see, let alone call, the control operations.

| Method | Path | Description |
|---|---|---|
| `GET`  | `/api/v1/status` | Connector uptime + a secret-free tunnel snapshot `{ enabled, running, publicURL, provider, tailnet, exposureScope, appPathPrefix, accessMode, apps: { enabled, phase, hostname, publicURL, message } }` + the secret-free runtime-config view. |
| `GET`  | `/api/v1/tunnel/config` | Secret-free runtime-config view: `{ authKeyConfigured, edgeURLConfigured, edgeURL, hostname, exposureScope, appPathPrefix, accessMode, appsNode, appsHostname }`. Never the auth key. |
| `POST` | `/api/v1/tunnel/config` *(operator)* | Persist runtime config — JSON `{ tsAuthKey?, edgeURL?, hostname?, exposureScope?, appPathPrefix?, accessMode?, appsNode?, appsHostname? }`, merged (`appsNode` switches the second address on or off live). Reconfigures the connector with no redeploy. `app` scope requires an `/apps/...` `appPathPrefix`; `accessMode` must be `funnel` or `tailnet`. |
| `GET`  | `/api/v1/tunnel/edge-detect` *(operator)* | Auto-detect the in-cluster Moses edge URL — `{ detected, source, edgeURL, label }`. |
| `POST` | `/api/v1/tunnel/auth/start` *(operator)* | Begin interactive Tailscale login; returns the login URL. |
| `GET`  | `/api/v1/tunnel/auth/status` *(operator; carries the login link)* | Poll the interactive-login state — `{ auth: { inProgress, authURL, backendState, authenticated }, apps: { authURL? } }`. `apps.authURL` is the second address's login link (only while it needs sign-in); it is served here and nowhere else. |
| `POST` | `/api/v1/tunnel/enable` *(operator)* | Start the tsnet listener (Funnel or tailnet-only, per `accessMode`) + reverse proxy. Idempotent. Persists `enabled: true`. |
| `POST` | `/api/v1/tunnel/disable` *(operator)* | Stop them. Persists `enabled: false`. Idempotent. |
| `GET`  | `/health` | Kubernetes / kubelet probe. |
| `GET`  | `/api/openapi.json` | OpenAPI spec (platform discovery hook) — read-only operations only. |

## Environment variables

All of `TS_AUTHKEY` / `MOSES_EDGE_URL` / `TS_HOSTNAME` are the **deploy-time fallback layer** — the persisted runtime-config file (set via `POST /api/v1/tunnel/config`) overrides them. A connector with no env wiring at all can be configured entirely from its control panel.

| Env var | Purpose |
|---|---|
| `TS_AUTHKEY` | **Secret.** Tailscale auth key used by `tsnet` to join the tailnet. Never logged or echoed. Overridable at runtime by the persisted config. |
| `TS_STATE_DIR` | tsnet state directory. Default `/var/lib/moses-tunnel/tsnet`. **Must be a persisted volume** — it holds both the tsnet node keys and the `runtime-config.json` file, so a stable public hostname *and* the runtime config survive restarts. |
| `TS_HOSTNAME` | Optional desired tailnet node name (the left-most label of the public URL). Overridable at runtime. When unset the connector uses `<app slug>-<tenant8>` (tsnet would otherwise name the node after the binary: `server`, `server-1`, …). The chart sets it from `tailscale.hostname`. |
| `MOSES_EDGE_URL` | Absolute URL of the in-cluster Moses edge (Gateway / ingress controller — the service that owns the `/apps` route). Overridable at runtime. When empty the connector **auto-detects** it (probes well-known gateway/ingress DNS). Required (from either layer or the probe) to enable the tunnel. |
| `MOSES_TUNNEL_SCOPE` | Deploy-time default exposure scope: `platform` (default) or `app`. Overridable at runtime. |
| `MOSES_TUNNEL_APP_PATH` | Deploy-time default `/apps/<tenant>/<slug>/` prefix for `app` scope. Overridable at runtime. |
| `MOSES_TUNNEL_ACCESS_MODE` | Deploy-time default access mode: `funnel` (default — public, Tailscale Funnel) or `tailnet` (private — tailnet-only). Overridable at runtime. |
| `MOSES_TUNNEL_AUTOSTART` | When truthy *and* the tunnel is configured, the connector brings remote access up on boot (in the configured access mode). The connector ALSO resumes on boot when the persisted config records `enabled: true`. Default `false`. |
| `MOSES_BASE_PATH` | Sub-path prefix; mounts every route under it. |
| `MOSES_TENANT_ID` | Required on a deployed pod (CHAT-pxeo.12). Deploy-pinned self-identity. |
| `MOSES_TUNNEL_OPERATOR_ROLE` | App role required to operate the tunnel. Default `operator` on a deployed pod (fails closed). Explicitly empty = any tenant member (not recommended). |
| `MOSES_TUNNEL_REQUIRE_GATEWAY_IDENTITY` | Default `true` on a deployed pod: operator routes need the gateway identity headers. `false` is an escape hatch only. |
| `MOSES_STRICT_TENANT_CHECK` | Default `true`. A mismatched `X-Moses-Tenant-ID` → 403 on mutating + diagnostic endpoints. |
| `MOSES_EMBEDDING_FRAMING` / `…_ALLOWED_ANCESTORS` / `…_REPORT_URI` | CSP `frame-ancestors` policy. |
| `MOSES_CHART_ID` / `MOSES_DEPLOYMENT_ID` / `MOSES_API_BASE` | Rendered into the BLF-J browser-logger `<meta>` tag. |
| `BASE_URL` | Deprecated alias for `MOSES_BASE_PATH`. |

## Prerequisites

1. A **Tailscale account** with a tailnet, and **MagicDNS + HTTPS certificates** enabled in the Tailscale admin console (DNS page). `funnel` mode additionally needs **Funnel** enabled (the `funnel` node-attribute in the ACL); `tailnet` mode does not.
2. Either an interactive Tailscale login (the default — no key) or a **Tailscale auth key** (reusable, ideally tagged) stored in a Kubernetes Secret.
3. The in-cluster **Moses edge** URL — the Gateway / ingress-controller service, *not* `moses-frontend` (which has no `/apps` route). Auto-detected by the panel.

## Running locally (without Moses)

```bash
go mod download
go run .                 # control server listens on :8080

# In another terminal:
curl http://localhost:8080/health
curl http://localhost:8080/api/openapi.json
curl http://localhost:8080/api/v1/status        # tunnel: disabled (no TS_AUTHKEY)
open http://localhost:8080/                     # control panel
```

With a real tailnet:

```bash
export TS_AUTHKEY=tskey-auth-...        # secret — do not commit
export TS_STATE_DIR=$PWD/.tsnet         # local persisted dir
export MOSES_EDGE_URL=http://localhost:80
go run .
curl -X POST http://localhost:8080/api/v1/tunnel/enable
```

Standalone Helm install:

```bash
cd helm
helm install moses-tunnel-test . \
  --set images.app.repository=<your-registry>/moses-tunnel-app \
  --set images.app.tag=latest \
  --set tailscale.authKeySecretName=tailscale-authkey \
  --set edge.url="$EDGE_URL"
```

> **Edge URL.** When the connector is deployed **by Moses**, the platform
> resolves the in-cluster edge and injects `MOSES_EDGE_URL` automatically — you
> do not set it by hand. The `--set edge.url=…` above is only for **standalone**
> installs. The edge is your gateway's in-cluster data-plane Service; with Envoy
> Gateway its name is generated, so discover it by label rather than guessing:
> `kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=<gateway>`.

Create the Secret first:

```bash
kubectl create secret generic tailscale-authkey \
  --from-literal=TS_AUTHKEY=tskey-auth-...
```

## Build verification

```bash
go mod tidy
go build ./...
go vet ./...
go test ./...
```

## Validation + maintenance hooks

`moses-app.config.json` declares `go build`, `go vet`, and `go test` as required validation, plus a weekly Renovate sweep and a 15-minute log-error monitor.
