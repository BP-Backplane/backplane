# syntax=docker/dockerfile:1
# Multi-arch build (linux/amd64 + linux/arm64):
#   docker buildx build --platform linux/amd64,linux/arm64 -t backplane:latest .

# ---- Stage 1: build the web frontend (runs on the build platform) ----
FROM --platform=$BUILDPLATFORM node:22-alpine AS webbuild
WORKDIR /app/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

# ---- Stage 2: build the Master binary (cross-compiled to the target platform) ----
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS gobuild
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
COPY web/embed.go ./web/embed.go
COPY --from=webbuild /app/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/backplaned ./cmd/backplaned

# ---- Stage 3: minimal runtime image, non-root ----
FROM alpine:3.21
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S backplane \
    && adduser -S -G backplane backplane \
    && mkdir -p /var/lib/backplane/master \
    && chown backplane:backplane /var/lib/backplane/master
COPY --from=gobuild /out/backplaned /usr/local/bin/backplaned
USER backplane
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q --spider http://127.0.0.1:8080/api/v1/health || exit 1
ENTRYPOINT ["/usr/local/bin/backplaned"]
CMD ["-listen", ":8080", "-data-dir", "/var/lib/backplane/master"]