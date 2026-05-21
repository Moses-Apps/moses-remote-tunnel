# Moses Tunnel

A Moses-deployed **connector app** that exposes a desktop Moses install to the public internet through a [Tailscale Funnel](https://tailscale.com/kb/1223/funnel) reverse tunnel — so you can reach your workspaces, apps, and dashboard from anywhere on a stable `https://<node>.<tailnet>.ts.net` URL.

Built on the `fullstack-unified` Moses app template: one Go binary, plain HTML/CSS/JS frontend embedded via `//go:embed`, no build step, no separate frontend container.

## What it does

The single Go binary does **three jobs in one process**:

1. **HTTP control server** — the control-panel UI + `/health` + `/api/openapi.json` + the `/api/v1/*` control endpoints. This is the standard Moses app pattern: `MOSES_BASE_PATH` sub-path routing, the `withMosesHeaders` / `withEmbeddingHeaders` middleware, the BLF-J browser-logger meta tag, the `internal/config` tenant contract.
2. **Tunnel client** — a Tailscale node embedded via the [`tsnet`](https://pkg.go.dev/tailscale.com/tsnet) library. It joins a tailnet with an auth key, enables Funnel, and gets a **stable** public `https` hostname.
3. **Reverse proxy** — inbound traffic arriving over the Funnel is reverse-proxied (`net/http/httputil`) to the in-cluster Moses edge.

```
  public internet                    Kubernetes cluster
        │                                    │
        ▼                                    │
  Tailscale Funnel  ──►  moses-tunnel pod  ──►  Moses edge (Gateway / ingress)
  https://<node>.        ├─ tsnet node          MOSES_EDGE_URL
  <tailnet>.ts.net       ├─ reverse proxy  ──►  /apps, /api, login, …
                         └─ control panel :8080 (Moses app proxy)
```

## ⚠️ Security warning

The tunnel's **exposure scope** governs how much it makes public:

- **`platform`** (default) — **the ENTIRE Moses platform**: every workspace, every deployed app, every admin page. Anyone who reaches the public URL hits your Moses login screen.
- **`app`** — **one designated deployed app only** (`/apps/<tenant>/<slug>/`), plus the minimal Moses platform-API subset a deployed app needs (`/api/v1/apps/...`, `/api/v1/browser-logs`). Every other path is answered with `404` *at the connector* — the login UI, `/auth`, admin APIs, and other apps never reach the edge.

`app` scope works cleanly for a **public-access, self-contained app**. An app that requires the Moses login (a `tenant`/`restricted`-access app) still needs the platform login UI, which is *not* exposed in `app` scope, so it may not fully work over the tunnel — use `platform` scope for those, or set the app to public access first.

Either way traffic still flows **through the Moses edge**: the gateway ForwardAuth and per-app access checks stay enforced. Scoping narrows what is reachable; it never bypasses platform auth. The tunnel does **not** auto-enable on a fresh deploy — it is opt-in.

Set up your **AI-provider OAuth** (Claude, Codex, Gemini, …) from the **local install**, not over the tunnel — provider login flows expect a loopback redirect.

## Guided setup

The control panel walks you through four numbered steps and automates everything it can:

1. **Connect to Tailscale** — *interactive* login. Click the button; the connector starts a Tailscale node, surfaces a `https://login.tailscale.com/...` URL, and you authorize the node in your Tailscale account in a browser. No auth key to generate or paste. tsnet persists the node creds on the connector's volume, so you do this once. (An auth-key field stays available under *Advanced* as a fallback.)
2. **Turn on Funnel in your Tailscale admin** — the one irreducible manual step. Funnel is off by default; you add the `funnel` node-attribute to your [Tailscale ACL](https://tailscale.com/kb/1223/funnel). The panel gives exact instructions and links.
3. **Choose what to expose** — whole platform or one app (the exposure scope above).
4. **Review and enable** — the in-cluster **edge URL is auto-detected** (the panel probes the well-known gateway/ingress service DNS; an *Advanced* manual override is offered if detection fails). The hostname auto-defaults. Then enable.

## Key design choices

### tsnet, not the `tailscale` CLI

`tsnet.Server` exposes `ListenFunnel` directly, which is exactly what this connector needs: embed a node, enable Funnel, get a `net.Listener` for public traffic. There is therefore **no reason to shell out** to `tailscaled` + `tailscale funnel` — tsnet genuinely does Funnel, and a one-process design is simpler and has no daemon to supervise. The CLI fallback is documented here only as a contingency: if a future `tsnet` release drops `ListenFunnel`, install `tailscale` in the `Dockerfile` and run `tailscaled` + `tailscale funnel` as a sidecar. **It is not used today.**

### Stable public hostname → persistent volume

The tsnet node identity is stored in a state directory (`TS_STATE_DIR`, default `/var/lib/moses-tunnel/tsnet`). If that directory were lost on every pod restart, the public hostname would change each time. The Helm chart therefore mounts a small **PersistentVolumeClaim** (`helm/templates/pvc.yaml`, 100 Mi) at the state directory, and the deployment uses a `Recreate` strategy so two pods never contend for the `ReadWriteOnce` volume.

### Host header is preserved

The reverse proxy **does not rewrite the inbound `Host` header**. The Moses platform's CSRF defence checks `Origin == Host`; a browser reaching the connector over the Funnel sends the public `ts.net` hostname in both. Rewriting `Host` to the in-cluster service name would make every mutating request fail the CSRF check. The proxy's `Director` therefore sets only the outbound URL scheme/host for routing and leaves `req.Host` untouched. WebSockets (`/api/v1/ai/ws`) carry through because `httputil.ReverseProxy` transparently handles `Connection: Upgrade`.

### The auth key is a secret

`TS_AUTHKEY` is consumed by `tsnet` and is **never** logged, never returned by any endpoint, and never written to a ConfigMap or values file. It is supplied via a Kubernetes Secret **or** the runtime-config file (see below). The `/api/v1/status` and `/api/v1/tunnel/config` payloads are structurally secret-free — they report an `authKeyConfigured` boolean, never the key.

### Runtime configuration — no redeploy

The connector resolves its config from **two layers**:

| Layer | Source | Role |
|---|---|---|
| env | `TS_AUTHKEY` / `MOSES_EDGE_URL` / `TS_HOSTNAME` / `MOSES_TUNNEL_SCOPE` / `MOSES_TUNNEL_APP_PATH` | Deploy-time default, wired once via Helm. |
| file | `runtime-config.json` inside `TS_STATE_DIR` | Runtime user config, written by the control panel. **Overrides** env field-by-field. Carries `tsAuthKey` / `edgeURL` / `hostname` / `enabled` / `exposureScope` / `appPathPrefix`. |

This means a **deployed** connector can be (re)configured straight from its control panel — no `helm upgrade`. The persisted file lives on the same PVC as the tsnet node keys (the connector's own `ReadWriteOnce` volume), is written **mode 0600**, and holds the auth key as a secret that is never logged or echoed. Saving **merges**: a `POST /api/v1/tunnel/config` only updates the fields it carries, so a blank auth-key field keeps the current key.

The file also records the last **enable intent** (`enabled: true/false`). On boot the connector resumes the Funnel when `MOSES_TUNNEL_AUTOSTART` is set **or** the persisted file records `enabled: true` — a human who turned remote access on once gets it back after a pod restart. A fresh deploy with no persisted file still exposes nothing until someone opts in.

## Layout

```
moses-tunnel/
├── moses-app.config.json     # appType: hybrid, 1 docker image
├── helm/                     # agent-deployed-app chart
│   ├── Chart.yaml
│   ├── values.yaml           # tailscale.*, edge.url
│   └── templates/
│       ├── deployment.yaml   # tunnel env + PVC mount + Recreate strategy
│       ├── service.yaml
│       ├── pvc.yaml          # tsnet state volume (stable hostname)
│       └── _helpers.tpl
├── Dockerfile                # multi-stage Go build (golang:1.26-alpine)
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

All registered under `MOSES_BASE_PATH` (collapses to the bare path for standalone deploys). The mutating endpoints honour the tenant cross-check (`enforceTenantMatch`).

| Method | Path | Description |
|---|---|---|
| `GET`  | `/api/v1/status` | Connector uptime + a secret-free tunnel snapshot `{ enabled, running, publicURL, provider, tailnet }` + the secret-free runtime-config view. |
| `GET`  | `/api/v1/tunnel/config` | Secret-free runtime-config view: `{ authKeyConfigured, edgeURLConfigured, edgeURL, hostname, exposureScope, appPathPrefix }`. Never the auth key. |
| `POST` | `/api/v1/tunnel/config` | Persist runtime config — JSON `{ tsAuthKey?, edgeURL?, hostname?, exposureScope?, appPathPrefix? }`, merged. Reconfigures the connector with no redeploy. `app` scope requires an `/apps/...` `appPathPrefix`. |
| `GET`  | `/api/v1/tunnel/edge-detect` | Auto-detect the in-cluster Moses edge URL — `{ detected, source, edgeURL, label }`. |
| `POST` | `/api/v1/tunnel/auth/start` | Begin interactive Tailscale login; returns the login URL. |
| `GET`  | `/api/v1/tunnel/auth/status` | Poll the interactive-login state — `{ inProgress, authURL, backendState, authenticated }`. |
| `POST` | `/api/v1/tunnel/enable` | Start the Funnel listener + reverse proxy. Idempotent. Persists `enabled: true`. |
| `POST` | `/api/v1/tunnel/disable` | Stop them. Persists `enabled: false`. Idempotent. |
| `GET`  | `/health` | Kubernetes / kubelet probe. |
| `GET`  | `/api/openapi.json` | OpenAPI spec (platform discovery hook). |

## Environment variables

All of `TS_AUTHKEY` / `MOSES_EDGE_URL` / `TS_HOSTNAME` are the **deploy-time fallback layer** — the persisted runtime-config file (set via `POST /api/v1/tunnel/config`) overrides them. A connector with no env wiring at all can be configured entirely from its control panel.

| Env var | Purpose |
|---|---|
| `TS_AUTHKEY` | **Secret.** Tailscale auth key used by `tsnet` to join the tailnet. Never logged or echoed. Overridable at runtime by the persisted config. |
| `TS_STATE_DIR` | tsnet state directory. Default `/var/lib/moses-tunnel/tsnet`. **Must be a persisted volume** — it holds both the tsnet node keys and the `runtime-config.json` file, so a stable public hostname *and* the runtime config survive restarts. |
| `TS_HOSTNAME` | Optional desired tailnet node name (the left-most label of the public URL). Overridable at runtime. |
| `MOSES_EDGE_URL` | Absolute URL of the in-cluster Moses edge (Gateway / ingress controller — the service that owns the `/apps` route). Overridable at runtime. When empty the connector **auto-detects** it (probes well-known gateway/ingress DNS). Required (from either layer or the probe) to enable the tunnel. |
| `MOSES_TUNNEL_SCOPE` | Deploy-time default exposure scope: `platform` (default) or `app`. Overridable at runtime. |
| `MOSES_TUNNEL_APP_PATH` | Deploy-time default `/apps/<tenant>/<slug>/` prefix for `app` scope. Overridable at runtime. |
| `MOSES_TUNNEL_AUTOSTART` | When truthy *and* the tunnel is configured, the connector brings the Funnel up on boot. The connector ALSO resumes on boot when the persisted config records `enabled: true`. Default `false`. |
| `MOSES_BASE_PATH` | Sub-path prefix; mounts every route under it. |
| `MOSES_TENANT_ID` | Required on a deployed pod (CHAT-pxeo.12). Deploy-pinned self-identity. |
| `MOSES_STRICT_TENANT_CHECK` | Default `true`. A mismatched `X-Moses-Tenant-ID` → 403 on mutating + diagnostic endpoints. |
| `MOSES_EMBEDDING_FRAMING` / `…_ALLOWED_ANCESTORS` / `…_REPORT_URI` | CSP `frame-ancestors` policy. |
| `MOSES_CHART_ID` / `MOSES_DEPLOYMENT_ID` / `MOSES_API_BASE` | Rendered into the BLF-J browser-logger `<meta>` tag. |
| `BASE_URL` | Deprecated alias for `MOSES_BASE_PATH`. |

## Prerequisites

1. A **Tailscale account** with a tailnet, and HTTPS + Funnel enabled in the Tailscale admin console.
2. A **Tailscale auth key** (reusable, ideally tagged) stored in a Kubernetes Secret.
3. The in-cluster **Moses edge** URL — the Gateway / ingress-controller service, *not* `moses-frontend` (which has no `/apps` route).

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
  --set edge.url=http://moses-gateway.moses.svc.cluster.local
```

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
