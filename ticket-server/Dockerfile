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


# UBI minimal runtime (Red Hat BasedOnUbi). ca-certificates is already in the
# image; the binary is static (CGO off), so only an OS refresh is needed.
FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8 AS release-stage
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-ticket-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee ticket server" \
      description="Integrates the Nudgebee platform with ticketing systems."
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y update --nodocs --setopt=install_weak_deps=0 \
    && microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE
WORKDIR /app
COPY --from=build-stage /app/ticket-server /app/ticket-server
# Binary stays root-owned, world-readable/executable — appuser can run but not
# overwrite it (container immutability; avoids a chown layer-copy of the binary).
RUN chmod +x /app/ticket-server
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 1000
EXPOSE 8000
CMD ["/app/ticket-server"]
