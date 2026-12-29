#!/usr/bin/env bash
# Tools the Nudgebee code agent needs to work on this repository.
#
# The agent's workspace runs the copy of this file on the default branch, once,
# and again whenever it changes, then puts $NB_TOOLS_BIN at the end of PATH for
# the commands it runs here. Only user-space installs work: the workspace has no
# root and a read-only system image. See llm/code-analysis/CLAUDE.md,
# "Repository setup script".
set -euo pipefail

# Every download is bounded so the three together stay inside the five minutes
# setup is given. An attempt gets 40 s, so a retry still fits in the 85 s each.
fetch() {
  curl -fsSL --connect-timeout 20 --max-time 40 --retry 2 --retry-delay 5 --retry-max-time 85 "$1" -o "$2"
}

# Atlas: api-server/migrations/new-migration.sh needs it to refresh atlas.sum.
# Keep the version and checksums in step with api-server/migrations/Dockerfile.
ATLAS_VERSION=v1.3.0
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)
    ATLAS_ARCH=amd64
    ATLAS_SHA256=10d7913e3dce43ab99b8d71534a4cbadaf11a16dc293adf3b91d10e83a0ac70b
    ;;
  Linux-aarch64 | Linux-arm64)
    ATLAS_ARCH=arm64
    ATLAS_SHA256=082188c57a53439596a3ee52173b12e785aa83ec718505674e2052db0fec0c4c
    ;;
  *)
    ATLAS_ARCH=
    echo "atlas: no pinned build for $(uname -s)-$(uname -m), skipping"
    ;;
esac
if [ -n "${ATLAS_ARCH}" ]; then
  fetch "https://release.ariga.io/atlas/atlas-community-linux-${ATLAS_ARCH}-${ATLAS_VERSION}" "${NB_TOOLS_BIN}/atlas"
  echo "${ATLAS_SHA256}  ${NB_TOOLS_BIN}/atlas" | sha256sum -c -
  chmod +x "${NB_TOOLS_BIN}/atlas"
  "${NB_TOOLS_BIN}/atlas" version
fi

# uv: llm/rag-server is a uv project, so changing one of its dependencies means
# rewriting uv.lock with `uv lock`. The image has no uv. The static musl build,
# because the glibc one needs a dynamic loader path the image does not have.
UV_VERSION=0.13.6
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)
    UV_TARGET=x86_64-unknown-linux-musl
    UV_SHA256=5d61f26b6c7213779eda90edc6971ea6b0b796bfb8d49a574c8ad69b59838548
    ;;
  Linux-aarch64 | Linux-arm64)
    UV_TARGET=aarch64-unknown-linux-musl
    UV_SHA256=819692e404d23e5aae6bc44c0e260f1f5492fd1910ab4693b2c650f926dbe800
    ;;
  *)
    UV_TARGET=
    echo "uv: no pinned build for $(uname -s)-$(uname -m), skipping"
    ;;
esac
if [ -n "${UV_TARGET}" ]; then
  # The script runs in an empty directory of its own, so the archive can sit here.
  fetch "https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-${UV_TARGET}.tar.gz" uv.tar.gz
  echo "${UV_SHA256}  uv.tar.gz" | sha256sum -c -
  tar -xzf uv.tar.gz
  cp "uv-${UV_TARGET}/uv" "uv-${UV_TARGET}/uvx" "${NB_TOOLS_BIN}/"
  chmod +x "${NB_TOOLS_BIN}/uv" "${NB_TOOLS_BIN}/uvx"
  "${NB_TOOLS_BIN}/uv" --version
fi

# Go: our modules say `go 1.27.3` and the image's go is older. A newer go in
# $NB_TOOLS_BIN would not be used, since that directory is last on PATH, but the
# image's go switches to the toolchain a module asks for (GOTOOLCHAIN=auto) and
# downloads it into GOMODCACHE on first use. Download it now, so a fix run
# doesn't wait for it and a download that can't work fails here, not mid-fix.
# Keep in step with the `go` line of api-server/services/go.mod.
GO_TOOLCHAIN=go1.27.3
# macOS has no `timeout`.
if command -v timeout >/dev/null 2>&1; then
  timeout 90 env GOTOOLCHAIN="${GO_TOOLCHAIN}" go version
else
  env GOTOOLCHAIN="${GO_TOOLCHAIN}" go version
fi
