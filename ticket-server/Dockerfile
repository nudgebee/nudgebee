# syntax=docker/dockerfile:1.7
FROM ghcr.io/nudgebee/golang:1.27.3-alpine AS build-stage

# Use the builder image's bundled Go toolchain, never an auto-downloaded one.
# Pins the compile to the base's Go and gives the build layer a distinct cache
# key so a stale toolchain can't slip back in via edge.yaml's registry cache.
ENV GOTOOLCHAIN=local

# Set destination for COPY
WORKDIR /app

# Download Go modules
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

COPY ./ ./

# Build
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build  -o /app/ticket-server .
RUN chmod +x /app/ticket-server
RUN rm -rf /go

EXPOSE 8000
CMD ["/app/ticket-server"]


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
FROM registry.access.redhat.com/ubi9/ubi-micro AS release-stage
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-ticket-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee ticket server" \
      description="Integrates the Nudgebee platform with ticketing systems."
COPY --from=rootfs-builder /rootfs/ /

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE
WORKDIR /app
# Binary stays root-owned, world-readable/executable — appuser can run but not
# overwrite it (container immutability). --chmod sets the mode in the COPY itself: a
# separate `RUN chmod` would write the whole binary into a second layer.
COPY --chmod=0755 --from=build-stage /app/ticket-server /app/ticket-server
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 1000
EXPOSE 8000
CMD ["/app/ticket-server"]
