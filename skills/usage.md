# Moses Tunnel — Agent Skill

## What this app is

Moses Tunnel is a **connector app**: a Moses-deployed app that exposes the
whole Moses platform to the public internet through a Tailscale Funnel reverse
tunnel. It is a single Go binary that runs an HTTP control panel, an embedded
Tailscale node (`tailscale.com/tsnet`), and a reverse proxy to the in-cluster
Moses edge.

It is **not** a code-generation template — it is a finished app. Do not treat
it like a scaffold to fill in.

## ⚠️ Before you touch the tunnel

Enabling the tunnel exposes **the entire platform** — every workspace, app,
and admin page — to the public internet. Treat enable/disable as a
security-sensitive action. The tunnel is opt-in: it never auto-enables on a
fresh deploy unless `MOSES_TUNNEL_AUTOSTART` is set.

## Control endpoints

All under `MOSES_BASE_PATH` (bare path when unset):

- `GET  /api/v1/status` — `{ enabled, running, publicURL, provider, tailnet }`
  plus a secret-free `config` view. Never returns the auth key.
- `GET  /api/v1/tunnel/config` — `{ authKeyConfigured, edgeURLConfigured,
  edgeURL, hostname }`. Never returns the auth key.
- `POST /api/v1/tunnel/config` — persist runtime config; body
  `{ tsAuthKey?, edgeURL?, hostname? }`, merged (only supplied fields update).
- `POST /api/v1/tunnel/enable` — start the Funnel + reverse proxy. Idempotent.
- `POST /api/v1/tunnel/disable` — stop them. Idempotent.
- `GET  /health`, `GET /api/openapi.json` — probe + discovery hook.

The mutating endpoints (`config` POST, `enable`, `disable`) enforce the tenant
cross-check; a mismatched `X-Moses-Tenant-ID` returns 403 before anything is
touched.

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
  `MOSES_BASE_PATH` routing, `withMosesHeaders` / `withEmbeddingHeaders`,
  the BLF-J browser-logger meta tag, the `internal/config` tenant contract.
  `registerAPIRoutes` is the single source of truth for routes.
- `internal/tunnel/` — the tunnel itself:
  - `tunnel.go` — `Manager` (enable/disable lifecycle) + the reverse proxy.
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
2. **Never rewrite the inbound `Host` header in the reverse proxy.** The
   platform's CSRF check needs `Origin == Host`. The proxy `Director` sets
   only the outbound URL scheme/host; `req.Host` stays as the public client
   sent it. There is a test that fails if you break this
   (`TestReverseProxy_PreservesHostHeader`).
3. **The tsnet state directory must stay on a persistent volume.** The public
   hostname is derived from the node identity stored there; lose it and the
   URL changes on every restart. The Helm chart's PVC + `Recreate` strategy
   exist for this reason — do not switch to `emptyDir` or `RollingUpdate`.
4. **Prefer tsnet over the `tailscale` CLI.** `tsnet.ListenFunnel` does the
   job; there is no `tailscaled` sidecar. Only fall back to the CLI if a
   future tsnet release genuinely drops Funnel support.
5. Keep `registerAPIRoutes` the single route source, and keep the
   `enforceTenantMatch` guard on mutating endpoints.

## Adding a control endpoint

1. Add the handler in `main.go`.
2. Register it in `registerAPIRoutes` under `baseURL`.
3. Add it to `api/openapi.json` so it becomes an MCP tool.
4. If it mutates state, call `enforceTenantMatch` first.

## Verification

```bash
go build ./...
go vet ./...
go test ./...
```

All three must pass. The test suite covers the status endpoint, the
enable/disable lifecycle, the tenant cross-check, and the reverse-proxy
Host-preservation behaviour.
