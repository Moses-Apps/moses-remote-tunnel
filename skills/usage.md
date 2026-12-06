# Moses Tunnel — Agent Skill

## What this app is

Moses Tunnel is a **connector app**: a Moses-deployed app that gives the Moses
platform remote access through an embedded Tailscale node. It is a single Go
binary that runs an HTTP control panel, an embedded Tailscale node
(`tailscale.com/tsnet`), and a reverse proxy to the in-cluster Moses edge.

It is **not** a code-generation template — it is a finished app. Do not treat
it like a scaffold to fill in.

## ⚠️ Before you touch the tunnel — two independent axes

Enabling the connector makes part of the platform remotely reachable. **Two
orthogonal axes** govern this:

**Access mode** — *where* it is reachable:

- `funnel` (default) — the **public internet**, via Tailscale Funnel. Anyone
  with the URL can reach it; needs the `funnel` node-attribute in the
  Tailscale ACL.
- `tailnet` — the **tailnet only**: reachable solely by the user's own
  Tailscale devices, governed by Tailscale ACLs, with zero public-internet
  exposure. The connector terminates HTTPS itself with the node's
  `<node>.<tailnet>.ts.net` certificate (via `tsnet.Server.ListenTLS`).

**Exposure scope** — *how much* of the platform is reachable (applies in both
access modes):

- `platform` (default) — the **entire platform**: every workspace, app, and
  admin page. Anyone with the URL hits the Moses login.
- `app` — **one designated deployed app** only (`/apps/<tenant>/<slug>/`),
  plus the minimal platform-API subset a deployed app needs
  (`/api/v1/apps/...`, `/api/v1/browser-logs`). Every other path is `404`'d at
  the connector. `app` scope works cleanly for a self-contained app; a
  `tenant`/`restricted` app still needs the platform login (not exposed in
  `app` scope) and may not fully work.

Treat enable/disable as a security-sensitive action. The connector is opt-in:
it never auto-enables on a fresh deploy unless `MOSES_TUNNEL_AUTOSTART` is set
(or the persisted file records `enabled: true`).

Whatever the access mode or scope, traffic always goes through the Moses edge —
the gateway ForwardAuth and per-app access checks stay enforced. Neither axis
bypasses platform auth.

## What an agent may and may not do

Agents get **read-only** App Tools only: `GET /api/v1/status` and `GET /health`.
Opening, closing or reconfiguring remote access, and the Tailscale login link,
are operated by a **person in the control panel**. Do not try to call the
operator endpoints below: they are not published as tools and the connector
refuses agent-marked calls with `403 agent_forbidden`. If a user asks you to
turn remote access on or off, tell them to open the Moses Tunnel app. Never
ask a user to paste a Tailscale auth key into chat.

## Control endpoints (operated from the panel)

All under `MOSES_BASE_PATH` (bare path when unset). Operator routes
(`config` POST, `enable`, `disable`, `edge-detect`, `auth/start`,
`auth/status`) need a signed-in person (gateway identity headers) and refuse
agent calls:

- `GET  /api/v1/status` — `{ enabled, running, publicURL, provider, tailnet,
  exposureScope, appPathPrefix, accessMode, apps }` (`apps` = the optional second
  address: `{ enabled, phase, hostname, publicURL, message }`) plus a secret-free `config`
  view. Never returns the auth key.
- `GET  /api/v1/tunnel/config` — `{ authKeyConfigured, edgeURLConfigured,
  edgeURL, hostname, exposureScope, appPathPrefix, accessMode, appsNode,
  appsHostname }`. Never returns the key.
- `POST /api/v1/tunnel/config` — persist runtime config; body `{ tsAuthKey?,
  edgeURL?, hostname?, exposureScope?, appPathPrefix?, accessMode?, appsNode?,
  appsHostname? }`, merged
  (only supplied fields update). `exposureScope` must be `platform` or `app`;
  `app` scope requires an `/apps/...` `appPathPrefix` or the save is rejected
  `400`. `accessMode` must be `funnel` or `tailnet`; an unrecognised value is
  rejected `400`.
- `POST /api/v1/tunnel/enable` — start the tsnet listener (Funnel or
  tailnet-only, per `accessMode`) + reverse proxy. Idempotent.
- `POST /api/v1/tunnel/disable` — stop them. Idempotent.
- `GET  /api/v1/tunnel/edge-detect` — auto-detect the in-cluster edge URL
  (`{ detected, source, edgeURL, label }`); a platform-injected
  `MOSES_EDGE_URL` wins, otherwise well-known gateway/ingress DNS is probed.
- `POST /api/v1/tunnel/auth/start` — begin **interactive** Tailscale login: a
  tsnet node is started with no pre-set auth key and a login URL is surfaced.
- `GET  /api/v1/tunnel/auth/status` — poll the interactive-login state
  (`{ auth: { inProgress, authURL, backendState, authenticated }, apps: { authURL? } }`;
  `apps.authURL` is the second address's login link, only here, never in status).
- `GET  /health`, `GET /api/openapi.json` — probe + discovery hook.

The operator endpoints enforce the agent refusal, the gateway-identity check
and the tenant cross-check; a mismatched `X-Moses-Tenant-ID` returns 403 before
anything is touched.

## The second address (apps), 1.2.0

Optional and **off by default**: a second tsnet node (`<node>-apps`) that
serves only the host-guarded reverse proxy to the Moses edge, so Moses can give
apps an address of their own. A person switches it on in the panel
(`appsNode`). It starts only after the first address is approved in Moses (the
app asks the edge for `/` with that Host; 2xx = approved, 403/404 = not yet; anything else is "no clear answer" and changes nothing; two refusals in a row switch a running node off), and the person
then approves the second address in Moses as *Apps for <first address>*. If it
cannot start, the first address keeps serving and the panel says why. It has no
control panel and no API of this app. Agents do not operate it (same rule as
everything else here). Do not describe the second address as working until
`apps.phase` is `up`.

## Interactive Tailscale auth (no key to paste)

A tsnet node started **without** a pre-set `AuthKey` surfaces a login URL.
`auth/start` does exactly that and runs `LocalClient().StartLoginInteractive`;
the user opens the `https://login.tailscale.com/...` URL once, authorizes the
node, and tsnet persists the node creds in the state dir (PVC) — so the
authorization survives pod restarts. The auth-key path stays available as an
Advanced fallback. `Enable` reuses the authenticated node; it returns
`ErrAuthIncomplete` (`409`) if called before the user finishes.

## Runtime configuration (no redeploy)

The connector resolves config from two layers: the **env** layer (`TS_AUTHKEY`
/ `MOSES_EDGE_URL` / `TS_HOSTNAME`, wired at deploy time) and the **file**
layer (`runtime-config.json` inside `TS_STATE_DIR`, written by the control
panel). The file **overrides** env field-by-field, so a deployed connector can
be (re)configured from its UI without a `helm upgrade`.

- The persisted file is mode `0600` and holds the auth key as a secret — it is
  never logged or echoed. The file lives on the same PVC as the tsnet node
  keys.
- Saving **merges**: a `POST` only updates the fields it carries.
- The file also records the last enable intent (`enabled: true/false`). On
  boot the connector resumes the Funnel when `MOSES_TUNNEL_AUTOSTART` is set
  OR the file records `enabled: true`. A fresh deploy with no file still
  exposes nothing — opt-in is preserved.

## Architecture

- `main.go` — the HTTP control server + handlers. Standard Moses app pattern:
  `MOSES_BASE_PATH` routing, `withEmbeddingHeaders` (CSP/embedding),
  the BLF-J browser-logger meta tag, the `internal/config` tenant contract.
  `registerAPIRoutes` is the single source of truth for routes.
- `internal/tunnel/` — the tunnel itself:
  - `tunnel.go` — `Manager` (enable/disable lifecycle) + the reverse proxy.
  - `appsnode.go` — the optional second node: naming, state sub-directory,
    approval gate, supervision, plain-word errors.
  - `tsnet.go` — the **only** file importing `tailscale.com/tsnet`. Everything
    else works against the `Funneler` interface, which keeps tests
    tailnet-free.
  - `config.go` — env wiring, the persisted runtime-config file (load/save/
    merge + the layered resolver), and the public-URL helper.
- `internal/config/` — `MOSES_TENANT_ID` deploy-pinned self-identity.
- `static/` — the control panel (plain HTML/CSS/JS, embedded via `//go:embed`,
  no build step). Includes a tiny vendored QR generator (`qrcode.js`).

## Hard rules when extending

1. **Never log or return `TS_AUTHKEY`.** It is a secret. The `tunnel.State`
   and `tunnel.RuntimeConfigView` structs are structurally secret-free — keep
   them that way. If you add a status field, it must not be auth-key-shaped.
   The auth key IS persisted, but only into `runtime-config.json` mode `0600`
   on the connector's own PVC — never a ConfigMap, log line, or response body.
2. **Never rewrite the inbound `Host` header in the reverse proxy, and never forward a foreign one.** `withHostGuard` (`internal/tunnel/hardening.go`) answers 421 for every Host except the node's own ts.net name, in both scopes (`internal/tunnel/hostguard_test.go`). The
   platform's CSRF check needs `Origin == Host`. The proxy `Director` sets
   only the outbound URL scheme/host; `req.Host` stays as the public client
   sent it. There is a test that fails if you break this
   (`TestReverseProxy_PreservesHostHeader`).
3. **The tsnet state directory must stay on a persistent volume.** The public
   hostname is derived from the node identity stored there; lose it and the
   URL changes on every restart. The Helm chart's PVC + `Recreate` strategy
   exist for this reason — do not switch to `emptyDir` or `RollingUpdate`.
4. **Prefer tsnet over the `tailscale` CLI.** `tsnet.ListenFunnel` (funnel
   mode) and `tsnet.ListenTLS` (tailnet mode) do the job; there is no
   `tailscaled` sidecar. Only fall back to the CLI if a future tsnet release
   genuinely drops these APIs.
5. **`funnel` stays the default.** An unset `accessMode` resolves to `funnel`
   (`NormalizeAccessMode`) — zero behaviour change for existing deploys. The
   access mode is orthogonal to the exposure scope; both axes compose.
6. Keep `registerAPIRoutes` the single route source, and keep the
   `requireOperator` guard on every operator endpoint.

## Adding a control endpoint

1. Add the handler in `main.go`.
2. Register it in `registerAPIRoutes` under `baseURL`.
3. Add it to `api/openapi.json` ONLY if it is a harmless read — every operation
   there becomes an MCP tool an agent can call. Never list a state-changing or
   login-link operation (`TestOpenAPI_ExposesNoControlOperations` fails).
4. If it mutates state or reveals anything account-scoped, call
   `requireOperator` first (agent refusal + gateway identity + tenant + role).

## Verification

```bash
go build ./...
go vet ./...
go test ./...
```

All three must pass. The test suite covers the status endpoint, the
enable/disable lifecycle, the tenant cross-check, and the reverse-proxy
Host-preservation behaviour.
