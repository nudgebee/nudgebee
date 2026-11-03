# NB AI Gateway image. Multi-stage: static Go binary → UBI minimal runtime.
# Depends on the published github.com/maximhq/bifrost/core module — a normal
# `go build`, no fork or replace.

FROM ghcr.io/nudgebee/golang:1.26.10 AS build
WORKDIR /app

COPY ./ ./

ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64}
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -o /app/llm-gateway ./cmd/gateway

# --- rootfs: the only OS packages the runtime needs ---
# ubi-micro has no package manager, so the packages are installed into /rootfs here and
# copied over. ca-certificates: TLS to the database and external APIs; tzdata: time zones.
# Bumping OS_PKG_EPOCH changes this layer's cache key so the registry cache can't serve a
# stale package layer (same convention as api-server/services).
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=install_weak_deps=false --nodocs \
      ca-certificates tzdata \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/*

# Runtime on Red Hat UBI 9 micro (Red Hat container certification, #40411). The binary is
# static, so the CA bundle and tzdata from the rootfs stage are all it needs from the OS.
FROM registry.access.redhat.com/ubi9/ubi-micro
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-llm-gateway" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee LLM gateway" \
      description="Gateway that routes and governs LLM requests for the Nudgebee platform."
COPY --from=rootfs-builder /rootfs/ /

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE
WORKDIR /app
COPY --from=build /app/llm-gateway /app/llm-gateway
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 10001
EXPOSE 8000
ENTRYPOINT ["/app/llm-gateway"]
