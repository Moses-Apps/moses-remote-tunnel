# moses-tunnel — multi-stage Go build (CHAT-t5d1u.6).
#
# tsnet-vs-CLI: the connector embeds the Tailscale node via the tsnet Go
# library (tailscale.com/tsnet), so this image does NOT install the
# `tailscale` / `tailscaled` CLI. The whole tunnel lives in the single Go
# binary built here. The CLI fallback is documented in README.md but is not
# used and is intentionally absent from this image.
#
# Go 1.27: tailscale.com v1.106.x requires Go 1.27.4 (go.mod `go` line), so the
# builder image is pinned to 1.27.4 on alpine 3.24 (same pins as the default app
# templates). Both stages are pinned by tag AND digest (Renovate's dockerfile
# manager updates tag and digest together).
FROM golang:1.27.4-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
WORKDIR /build
# CHAT-s6qf3: optional Moses in-cluster package cache (Nexus). Empty = upstream default.
ARG GOPROXY=""
ENV GOPROXY=${GOPROXY:-https://proxy.golang.org,direct}
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
# Verify rather than tidy — keeps builds reproducible. Static frontend
# assets and the OpenAPI spec are embedded via //go:embed in main.go.
RUN go mod verify
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o server .

FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache ca-certificates wget
WORKDIR /app
COPY --from=builder /build/server .

# Run as non-root uid/gid 1000 (the chart's runAsUser/runAsGroup/fsGroup).
RUN addgroup -g 1000 appuser && adduser -D -u 1000 -G appuser appuser

# CHAT-t5d1u.6: pre-create the tsnet state directory owned by appuser so the
# connector can persist the Tailscale node identity. In a Moses deploy a PVC
# is mounted here (helm/templates/pvc.yaml); for a standalone `docker run`
# this directory is the writable fallback. Override with TS_STATE_DIR.
RUN mkdir -p /var/lib/moses-tunnel/tsnet \
  && chown -R appuser:appuser /var/lib/moses-tunnel

# Numeric so Kubernetes can verify runAsNonRoot.
USER 1000:1000

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --quiet --tries=1 --spider http://localhost:8080/health || exit 1

ENTRYPOINT ["./server"]
