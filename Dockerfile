# moses-tunnel — multi-stage Go build (CHAT-t5d1u.6).
#
# tsnet-vs-CLI: the connector embeds the Tailscale node via the tsnet Go
# library (tailscale.com/tsnet), so this image does NOT install the
# `tailscale` / `tailscaled` CLI. The whole tunnel lives in the single Go
# binary built here. The CLI fallback is documented in README.md but is not
# used and is intentionally absent from this image.
#
# Go 1.26: tailscale.com v1.98.x requires Go 1.26, so the builder image is
# pinned to 1.26 (the fullstack-unified template used 1.25 — bumped here for
# the tsnet dependency).
FROM golang:1.26.4-alpine AS builder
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
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o server .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates wget
WORKDIR /app
COPY --from=builder /build/server .

# Run as non-root for parity with the other backend templates.
RUN adduser -D -u 1000 appuser

# CHAT-t5d1u.6: pre-create the tsnet state directory owned by appuser so the
# connector can persist the Tailscale node identity. In a Moses deploy a PVC
# is mounted here (helm/templates/pvc.yaml); for a standalone `docker run`
# this directory is the writable fallback. Override with TS_STATE_DIR.
RUN mkdir -p /var/lib/moses-tunnel/tsnet \
  && chown -R appuser:appuser /var/lib/moses-tunnel

USER appuser

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --quiet --tries=1 --spider http://localhost:8080/health || exit 1

ENTRYPOINT ["./server"]
