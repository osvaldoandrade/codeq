# syntax=docker/dockerfile:1.6

FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
# RFC 3339, UTC. Empty stamps the time at which this stage is built.
ARG BUILT_AT=

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# cmd/server hands main.version, main.commit and main.builtAt to
# internal/buildinfo; the server reports them on GET /version.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    BUILT_AT="${BUILT_AT:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.builtAt=${BUILT_AT}" \
      -o /out/codeq-server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot

LABEL org.opencontainers.image.source="https://github.com/osvaldoandrade/codeq" \
      org.opencontainers.image.title="codeq-service" \
      org.opencontainers.image.description="codeQ task queue server"

WORKDIR /app
COPY --from=build /out/codeq-server /app/codeq-server

# Pre-create writable data dirs owned by nonroot. Distroless has no shell,
# so we materialize the directory tree by COPYing a placeholder; docker
# preserves the parent-dir ownership for any volume mounted on top.
COPY --from=build --chown=nonroot:nonroot /out/codeq-server /var/lib/codeq/pebble/.keep
COPY --from=build --chown=nonroot:nonroot /out/codeq-server /var/lib/codeq/artifacts/.keep

USER nonroot:nonroot
EXPOSE 8080

ENTRYPOINT ["/app/codeq-server"]
