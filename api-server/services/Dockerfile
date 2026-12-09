# syntax=docker/dockerfile:1.7
FROM ghcr.io/nudgebee/golang:1.27.3 AS build-stage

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
    CGO_ENABLED=0 GOOS=linux go build  -o /app/services ./cmd
RUN chmod +x /app/services
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go install github.com/google/pprof@latest
EXPOSE 8000
CMD ["/app/services"]

FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8 AS release-stage
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-services" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee services API server" \
      description="Nudgebee core services API server for the Nudgebee platform."
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's
# cache key so BuildKit re-runs the install and pulls current security patches --
# its registry cache (mode=max) otherwise serves a stale package layer forever.
# Committed here (not a build-arg) so each refresh is a reviewable, revertable
# diff; bump it when the Trivy scan flags a stale package.
# git-core is enough: the adapters only clone/fetch over https (token in the URL),
# never over ssh (proxy_ssh_command goes through the ssh proxy, not a local ssh).
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh --nodocs \
    && microdnf -y install --nodocs --setopt=install_weak_deps=0 git-core graphviz \
    && microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

WORKDIR /app
COPY --from=build-stage /app/services /app/services
COPY --from=build-stage /go/bin/pprof /usr/local/bin/pprof
COPY --from=build-stage /app/knowledge_graph/core/default_relationships.json /app/knowledge_graph/core/default_relationships.json
# Files stay root-owned, world-readable/executable -- the runtime UID runs the binary
# and reads the JSON but cannot overwrite them (container immutability). Only the
# HOME git uses for its config is group-0 writable, set after COPY --from.
RUN chmod +x /app/services \
    && mkdir -p /home/appuser && chgrp 0 /home/appuser && chmod g=u /home/appuser
ENV HOME=/home/appuser
# Numeric non-root uid so runAsNonRoot can be verified without a passwd entry.
USER 1001
EXPOSE 8000
CMD ["/app/services"]
