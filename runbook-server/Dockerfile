# --- Build Stage ---
# Debian-based Go image (mirrored); the binary is static, so it runs on the UBI runtime
FROM ghcr.io/nudgebee/golang:1.27.3 AS builder

# Use the builder image's bundled Go toolchain, never an auto-downloaded one.
# Pins the compile to the base's Go and gives the build layer a distinct cache
# key so a stale toolchain can't slip back in via edge.yaml's registry cache.
ENV GOTOOLCHAIN=local

# Set the working directory
WORKDIR /app

# Copy the go.mod and go.sum files to download dependencies
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

# Copy the rest of the application source code
COPY . .

# Build the application. CGO_ENABLED=0 is important for static linking.
# -o /server builds the binary and places it at the root.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o /server ./cmd

# --- Runtime rootfs ---
# Packages are installed into a chroot on full UBI and copied onto ubi9-micro, which has no
# package manager (same pattern as llm/code-analysis). Red Hat container certification (#40411).
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
ARG TRACEROUTE_VERSION=2.1.6
ARG TRACEROUTE_SHA256=9ccef9cdb9d7a98ff7fbf93f79ebd0e48881664b525c4b232a0fcec7dcb9db5e

# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key
# so BuildKit re-runs the dnf install and pulls current security patches instead of a
# stale cached layer. Committed (not a build-arg) so each refresh is a reviewable,
# revertable diff; bump it together with the epoch in the other images.
# Runtime dependencies:
# - bash, coreutils: /bin/sh and mkdir/chgrp/chmod for the final stage's RUN
# - iputils: provides 'ping'
# - ca-certificates, tzdata: TLS checks, time zones
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=install_weak_deps=false --nodocs \
      bash coreutils iputils ca-certificates tzdata \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/*

# traceroute is not in the UBI repos (EPEL only) and the network.traceroute task calls it
# by name with its flags (-n -m -w -q) and parses its output, so build it from the pinned
# upstream source (a single small C program), like llm/code-analysis does for `tree`.
RUN dnf install -y gcc make \
 && curl -fsSL --retry 5 --retry-delay 5 --retry-all-errors \
      "https://downloads.sourceforge.net/project/traceroute/traceroute/traceroute-${TRACEROUTE_VERSION}/traceroute-${TRACEROUTE_VERSION}.tar.gz" \
      -o /tmp/traceroute.tar.gz \
 && echo "${TRACEROUTE_SHA256}  /tmp/traceroute.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/traceroute.tar.gz -C /tmp \
 && make -C /tmp/traceroute-${TRACEROUTE_VERSION} \
 && install -m 0755 /tmp/traceroute-${TRACEROUTE_VERSION}/traceroute/traceroute /rootfs/usr/bin/traceroute

# --- Final Stage ---
# Red Hat UBI 9 micro: minimal runtime for the Red Hat certification. The Go binary is
# static; everything else comes from the rootfs above.
FROM registry.access.redhat.com/ubi9/ubi-micro
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-runbook-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee runbook server" \
      description="Executes runbooks and automation workflows for the Nudgebee platform."

ENV HOME=/home/appuser

COPY --from=rootfs-builder /rootfs/ /

# Copy the compiled binary from the builder stage
COPY --from=builder /server /

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

# Run as a numeric non-root user. OpenShift assigns a random UID in group 0, so the home
# directory is group-0 writable. Set after the
# COPY --from steps, which create their destinations as root 755.
RUN mkdir -p /home/appuser \
 && chgrp -R 0 /home/appuser && chmod -R g=u /home/appuser \
 && echo "appuser:x:1000:0:appuser:/home/appuser:/sbin/nologin" >> /etc/passwd
USER 1000

# Expose the port the API server runs on
EXPOSE 8000

# Set the entrypoint for the container
CMD ["/server"]
