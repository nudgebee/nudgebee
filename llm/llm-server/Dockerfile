# llm-server image on Red Hat UBI 9 micro, for the OpenShift certification (#40132).
# Packages are installed into a chroot on full UBI and copied onto ubi9-micro, which has
# no package manager (the pattern Keycloak's container image uses). The runtime base
# (Chrome headless shell, gh, glab) is built by the stages below, so one
# `docker build .` produces the whole image. It runs as a random non-root UID with
# group 0, as OpenShift assigns.

# Runtime base for the final stage. MUST be declared before the first FROM:
# an ARG declared after a FROM is scoped to that stage and is invisible to
# later FROM lines, so a global ARG is the only way to parameterize the base.
# The default is the `llm-base` stage below. Override it with --build-arg to use a
# prebuilt image (it must provide /usr/local/bin/nb-uid-entrypoint.sh and a group-0
# writable /opt/nb-home).
ARG RUNTIME_BASE=llm-base

# --- Base: gh and glab built on the patched Go toolchain ---
# GitHub ships `gh` compiled on an older Go that carries stdlib CVEs, and neither gh
# nor glab has a UBI package, so both are built from source on the pinned builder.
# gh v2.101+ and glab v1.122+ (the first releases on patched x/net, x/crypto,
# x/image, grpc and klauspost/compress) need Go 1.27, so this stage builds on
# golang 1.27.3, same as the rest of llm-server now.
# llm-server shells out to them (tools/tool_github.go, tools/tool_gitlab.go). Keep the
# versions in lockstep with llm/code-analysis/Dockerfile: that image is the workspace
# pod, and a version split would make the same agent prompt behave differently
# depending on which execution path served the call.
FROM ghcr.io/nudgebee/golang:1.27.3 AS gh-builder
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
RUN go install github.com/cli/cli/v2/cmd/gh@v2.103.3

# glab v1.122+ requires Go 1.27, so it is built on the 1.27 builder (same pin as
# code-analysis's glab-builder stage).
FROM ghcr.io/nudgebee/golang:1.27.3 AS glab-builder
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
RUN go install gitlab.com/gitlab-org/cli/cmd/glab@v1.126.0

# --- Base: chroot with packages and the browser ---
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key
# so BuildKit re-runs the dnf install and pulls current security patches instead of a
# stale cached layer. Committed (not a build-arg) so each refresh is a reviewable,
# revertable diff; bump it together with the epoch in the other images.
ARG OS_PKG_EPOCH=2026-W44
ARG BROWSER_LIBS="nss atk at-spi2-atk cups-libs libdrm libxkbcommon libXcomposite libXdamage libXfixes libXrandr mesa-libgbm pango alsa-lib cairo libX11 libxcb libXext fontconfig dbus-libs glib2 systemd-libs"
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && dnf install -y --installroot /rootfs --releasever 9 \
      --setopt=install_weak_deps=false --nodocs \
      bash coreutils-single ca-certificates tzdata git openssh-clients wget ${BROWSER_LIBS} \
    && dnf --installroot /rootfs clean all \
    && rm -rf /rootfs/var/cache/*

# Chrome for Testing, pinned by version and checksum. tools/tool_web_search.go drives it
# over the DevTools protocol. Bump CHROME_VERSION and both checksums with the
# OS_PKG_EPOCH refresh. Do not wait for a scan to ask for it: Grype does not recognise
# chrome-headless-shell, so a stale browser still scans clean.
# https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json
ARG TARGETARCH
ARG CHROME_VERSION=156.0.8078.80
RUN dnf install -y --setopt=install_weak_deps=false unzip \
    && case "${TARGETARCH}" in \
        amd64) CHROME_ARCH="linux64"; CHROME_SHA256="547dcd374e02961bf998f6046a267644f8502225c36bb78ca307dab32a0b3eb4" ;; \
        arm64) CHROME_ARCH="linux-arm64"; CHROME_SHA256="5bb6a00a4285c13303d3f72c5afdb70f144ea7a93eed462365a52b69631c9607" ;; \
        *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --retry 5 --retry-all-errors -o /tmp/chrome.zip \
        "https://storage.googleapis.com/chrome-for-testing-public/${CHROME_VERSION}/${CHROME_ARCH}/chrome-headless-shell-${CHROME_ARCH}.zip" \
    && echo "${CHROME_SHA256}  /tmp/chrome.zip" | sha256sum -c - \
    && unzip -q /tmp/chrome.zip -d /tmp/chrome \
    && mkdir -p /opt/nb-home \
    && mv "/tmp/chrome/chrome-headless-shell-${CHROME_ARCH}" /opt/chrome \
    && chmod -R g=u /opt/nb-home

# tini runs as PID 1 and reaps the helper processes Chrome orphans on exit. /app/services
# can't do it: reaping every child would race the os/exec calls that run gh and glab.
ARG TINI_VERSION=v0.19.0
RUN case "${TARGETARCH}" in \
        amd64) TINI_SHA256="c5b0666b4cb676901f90dfcb37106783c5fe2077b04590973b885950611b30ee" ;; \
        arm64) TINI_SHA256="eae1d3aa50c48fb23b8cbdf4e369d0910dfc538566bfd09df89a774aa84a48b9" ;; \
        *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --retry 5 --retry-all-errors -o /usr/local/bin/tini \
        "https://github.com/krallin/tini/releases/download/${TINI_VERSION}/tini-static-${TARGETARCH}" \
    && echo "${TINI_SHA256}  /usr/local/bin/tini" | sha256sum -c - \
    && chmod 0755 /usr/local/bin/tini

# --- Base: runtime image ---
FROM registry.access.redhat.com/ubi9/ubi-micro AS llm-base
ENV HOME=/opt/nb-home LANG=C.UTF-8
COPY --from=rootfs-builder /rootfs/ /
COPY --from=gh-builder /go/bin/gh /usr/bin/
COPY --from=glab-builder /go/bin/glab /usr/bin/
COPY --from=rootfs-builder /opt/nb-home /opt/nb-home
COPY --from=rootfs-builder /opt/chrome /opt/chrome
COPY --from=rootfs-builder /usr/local/bin/tini /usr/local/bin/tini
COPY --from=repo deploy/containers/ubi/nb-uid-entrypoint.sh /usr/local/bin/nb-uid-entrypoint.sh
# COPY --from creates the destination dir itself as root 755 and drops the g=u set in
# the builder stage, so reapply it on the top-level dirs or a random UID can't write.
# The UID OpenShift assigns has no passwd entry; the entrypoint adds one for it.
# headless-shell on PATH is the first name chromedp looks for. --version proves here,
# not at the first crawl, that the browser's shared libraries are all in the image.
RUN chmod g=u /opt/nb-home \
    && ln -s /opt/chrome/chrome-headless-shell /usr/local/bin/headless-shell \
    && headless-shell --version \
    && echo "nbuser:x:1001:0:nbuser:/opt/nb-home:/sbin/nologin" >> /etc/passwd \
    && chmod g=u /etc/passwd
USER 1001

# --- Build Stage ---
FROM ghcr.io/nudgebee/golang:1.27.3 AS build-stage

ARG TARGETPLATFORM
ARG TARGETOS
ARG TARGETARCH

ENV GOOS=${TARGETOS:-linux}
ENV GOARCH=${TARGETARCH:-amd64}
ENV CGO_ENABLED=0

# Use the builder image's bundled Go toolchain, never an auto-downloaded one.
# GOTOOLCHAIN=local future-proofs a base bump (golang:1.26.10 -> compiles with
# 1.26.10 automatically; a hardcoded version would silently download+reuse the old
# toolchain) and gives the `go build` layer a distinct cache key so edge.yaml's
# registry cache can't reuse an older-toolchain build — the cause of stdlib CVEs
# lingering in the published image despite the pinned builder.
ENV GOTOOLCHAIN=local

WORKDIR /app
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download -x

COPY ./ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -o /app/services ./cmd
RUN chmod +x /app/services

# --- Final Stage ---
FROM ${RUNTIME_BASE}
USER 0
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-llm-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee LLM server" \
      description="LLM-powered investigation and automation server for the Nudgebee platform."

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

WORKDIR /app

# Refresh OS packages here, not only in Dockerfile_base: the base image is built
# by hand, so its packages (and CA bundle) go stale between rebuilds. Bumping
# OS_PKG_EPOCH changes this layer's cache key so the registry cache can't serve a
# stale package layer (same convention as Dockerfile_base).
# W44 pulls the ca-certificates update that drops the distrusted emSign ECC Root CA - G3.
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && apt-get update && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/*

# Copy the compiled Go application from the build stage
COPY --from=build-stage /app/services /app/services

# Group-0 writable, because OpenShift runs the container as a random UID in group 0
RUN chgrp -R 0 /app && chmod -R g=u /app
USER 1001
EXPOSE 8000
ENTRYPOINT ["/usr/local/bin/tini", "--", "/usr/local/bin/nb-uid-entrypoint.sh", "/app/services"]
