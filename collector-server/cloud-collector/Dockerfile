
# Runtime base for the final stage. MUST be declared before the first FROM:
# an ARG declared after a FROM is scoped to that stage and is invisible to
# later FROM lines, so a global ARG is the only way to parameterize the base.
# OSS installs use the public GHCR mirror of our internal cloud-collector base
# image (UBI 9 + pre-baked tooling). EE deploys override RUNTIME_BASE to their
# internal registry via --build-arg.
ARG RUNTIME_BASE=ghcr.io/nudgebee/nudgebee-cloud-collector-base:ubi9

FROM ghcr.io/nudgebee/golang:1.27.5-alpine AS build-stage

# Use the builder image's bundled Go toolchain, never an auto-downloaded one.
# GOTOOLCHAIN=local guarantees the compile uses whatever go the base image ships
# (currently 1.27.3) and future-proofs a base bump: raising the builder to
# golang:1.27.4-alpine automatically compiles with 1.27.4 — with a hardcoded
# version this line would silently download and reuse the old toolchain. It also
# gives the `go build` layer a distinct cache key so edge.yaml's registry cache
# (mode=max) can't reuse a layer compiled by an older toolchain — the cause of
# stdlib CVEs persisting in published images despite the pinned builder.
ENV GOTOOLCHAIN=local

WORKDIR /app

# Install git (needed for go mod)
RUN apk add --no-cache git

# Copy only go mod files first (better caching)
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

# Copy application source
COPY . .

# Build binary
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=linux \
    go build -o /app/cloud-collector-server ./cmd

FROM ${RUNTIME_BASE}
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-cloud-collector" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee cloud collector" \
      description="Collects cloud provider inventory, cost and configuration data for the Nudgebee platform."

WORKDIR /app

# Refresh OS packages here, not only in the base: the GHCR base tag is pushed by
# hand, so its packages (and CA bundle) go stale between rebuilds. Bumping
# OS_PKG_EPOCH changes this layer's cache key so the registry cache can't serve a
# stale package layer (same convention as api-server/services).
# W44 pulls ca-certificates 20261020, which drops the distrusted emSign ECC Root CA - G3.
# microdnf has no --security flag, so this is a full upgrade. The base leaves USER 1001,
# so switch to root for the upgrade and back below. The semver floor repeats the base's,
# for base tags built before it was added there.
ARG OS_PKG_EPOCH=2026-W52
USER 0
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh \
    && microdnf clean all && rm -rf /var/cache/yum /var/cache/dnf \
    && /opt/azure-cli-venv/bin/python -m pip install --no-cache-dir "semver>=3.1.3,<4" "setuptools>=78.1.1" \
    && /opt/aws-cli/lib/aws-cli/bin/python -m pip install --no-cache-dir "setuptools>=78.1.1" "docutils>=0.23.1" \
    && mkdir /tmp/az-build && export HOME=/tmp/az-build TMPDIR=/tmp/az-build \
    && /opt/azure-cli-venv/bin/az extension add --upgrade --name costmanagement \
    && /opt/azure-cli-venv/bin/az extension add --upgrade --name log-analytics --allow-preview true \
    && /opt/azure-cli-venv/bin/az extension add --upgrade --name resource-graph \
    && /opt/azure-cli-venv/bin/az extension add --upgrade --name scheduled-query \
    && rm -rf /tmp/az-build

# tini (PID 1 init, see the base image Dockerfile) reaps orphans of the CLI tools this
# server spawns (az, gcloud, ...); without it they become permanent zombies (#36530).
# It is installed in the base because tini is not in the UBI repos.

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

# Binary stays root-owned, world-readable/executable. --chmod sets the mode in the COPY
# itself: a separate `RUN chmod` would write the whole binary into a second layer.
COPY --chmod=0755 --from=build-stage /app/cloud-collector-server /app/cloud-collector-server

# Numeric non-root user; also runs under an arbitrary OpenShift UID in group 0.
USER 1001
EXPOSE 8000

ENTRYPOINT ["/usr/local/bin/tini", "--"]
CMD ["/app/cloud-collector-server"]
