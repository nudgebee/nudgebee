# code-analysis (workspace) image on Red Hat UBI 9 micro, for the OpenShift certification
# (#40132). Packages are installed into a chroot on full UBI and copied onto ubi9-micro,
# which has no package manager (the pattern Keycloak's container image uses). The image
# runs as a random non-root UID with group 0, as OpenShift assigns.

FROM ghcr.io/nudgebee/golang:1.26.12 AS builder

WORKDIR /app

# Use the builder image's bundled Go toolchain, never an auto-downloaded one.
# GOTOOLCHAIN=local future-proofs a base bump (a hardcoded version would silently
# download+reuse the old toolchain) and gives the build a distinct cache key so a
# stale registry-cached go-build layer can't be reused. The copied /usr/local/go in
# the final stage therefore also matches the builder.
ENV GOTOOLCHAIN=local

# Copy go mod and sum files
COPY go.mod go.sum ./

# Download dependencies
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

# Copy source code
COPY . .

# Build the application and the shim (static, so they run on the glibc runtime)
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o code-analysis-agent ./cmd/main.go
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o shim ./cmd/shim/main.go

# Install golangci-lint in builder where we have the right Go version
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOBIN=/usr/local/bin \
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

# nbctl, Nubi's metrics and logs CLI in the workspace. It calls llm-server's
# workspace nbctl proxy with the per-command execution token, never the
# backend directly, and the proxy only serves read-only metrics and logs. Built
# from source so the image builds for either architecture. v0.0.5 has
# logs query -o json as one object ({logs, series, truncated, partial, total})
# and --match on list-label-values; llm-server's nbctl shell hint describes
# both, so bump the two together.
# Built through a throwaway module, not `go install`, which would keep the release's own
# golang.org/x versions and the CVEs fixed since.
ARG NBCTL_VERSION=v0.0.5
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir /tmp/nbctl && cd /tmp/nbctl && go mod init nbctl-build \
    && go get github.com/nudgebee/nbctl@${NBCTL_VERSION} golang.org/x/net@v0.64.0 golang.org/x/crypto@v0.60.0 \
    && CGO_ENABLED=0 GOOS=linux go build -o /usr/local/bin/nbctl github.com/nudgebee/nbctl \
    && rm -rf /tmp/nbctl

# glab and gh are Go binaries with no UBI package, so they are built from source on the
# patched toolchain, at the versions llm-server's base image builds (keep them in
# lockstep: a version split makes the same agent prompt behave differently on the two
# execution paths). The real binaries go to /usr/local/libexec in the final stage
# (outside PATH): /usr/local/bin/{gh,glab,git} are the SCM wrapper that routes them
# through llm-server's credential-adding proxy.
#
# They get their own stage because gh v2.101+ and glab v1.122+ (the first releases on
# patched x/net, x/crypto, x/image, grpc and klauspost/compress) need Go 1.27. Both are
# static CGO-free binaries, so building them on a newer toolchain than the shipped
# /usr/local/go is safe, unlike golangci-lint, which must match the toolchain it
# analyses with.
FROM ghcr.io/nudgebee/golang:1.27.5 AS scm-cli-builder
ENV GOTOOLCHAIN=local
# Built through a throwaway module, not `go install`, which would keep the release's own
# golang.org/x versions and the CVEs fixed since. Same for nbctl above.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir /tmp/glab && cd /tmp/glab && go mod init glab-build \
    && go get gitlab.com/gitlab-org/cli/cmd/glab@v1.126.0 golang.org/x/net@v0.64.0 golang.org/x/crypto@v0.60.0 \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=v1.126.0" -o /usr/local/bin/glab gitlab.com/gitlab-org/cli/cmd/glab \
    && rm -rf /tmp/glab
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    git clone --depth 1 --branch v2.103.3 https://github.com/cli/cli.git /tmp/gh-src \
    && cd /tmp/gh-src \
    && go get golang.org/x/net@v0.64.0 golang.org/x/crypto@v0.60.0 go.opentelemetry.io/otel@v1.47.0 go.opentelemetry.io/otel/trace@v1.47.0 \
    && mkdir -p /out/gh \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X github.com/cli/cli/v2/internal/build.Version=v2.103.3" -o /out/gh/gh ./cmd/gh \
    && rm -rf /tmp/gh-src

# Everything the runtime installs from packages is assembled under /rootfs here.
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
ARG RG_VERSION=14.1.1
ARG TREE_VERSION=2.1.3

# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key
# so BuildKit re-runs the dnf install and pulls current security patches instead of a
# stale cached layer. Committed (not a build-arg) so each refresh is a reviewable,
# revertable diff; bump it together with the epoch in the other images.
ARG OS_PKG_EPOCH=2026-W51
# Runtime dependencies for the agent and the commands it runs on cloned repositories:
# git, curl, openssh-clients, bind-utils (dig), iputils (ping), net-tools (netstat),
# nmap-ncat (nc), jq, grep, findutils, coreutils, sed, gawk, tar, unzip, procps-ng,
# tzdata (Python zoneinfo), make, gcc + glibc-devel (`go test -race` needs cgo),
# python3.12 and node 24. The last two lines are the tools Alpine ships by default that
# the agent reaches for (diff, which, wget, bc, vim, compressors, lsof, ip, ...).
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf -y --setopt=module_platform_id=platform:el9 module enable nodejs:24 \
 && dnf -y --installroot /rootfs --releasever 9 --setopt=module_platform_id=platform:el9 \
      module enable nodejs:24 \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=install_weak_deps=false --nodocs \
      bash coreutils git curl openssh-clients bind-utils iputils net-tools nmap-ncat jq grep \
      findutils sed gawk tar unzip procps-ng make gcc glibc-devel tzdata ca-certificates \
      python3.12 python3.12-pip nodejs npm \
      diffutils which wget bc vim-minimal vim-common bzip2 xz cpio psmisc lsof iproute hostname time dos2unix \
      file less patch zip openssl binutils \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/*

# ripgrep is not in the UBI repos: official release binary for the build architecture
RUN case "$(uname -m)" in \
      x86_64)  rg_target=x86_64-unknown-linux-musl ;; \
      aarch64) rg_target=aarch64-unknown-linux-gnu ;; \
      *) echo "unsupported architecture $(uname -m)"; exit 1 ;; \
    esac \
 && curl -fsSL "https://github.com/BurntSushi/ripgrep/releases/download/${RG_VERSION}/ripgrep-${RG_VERSION}-${rg_target}.tar.gz" \
  | tar -xz --strip-components=1 -C /rootfs/usr/local/bin --wildcards '*/rg'

# tree is not in the UBI repos: build it from source (a single small C program)
RUN dnf install -y gcc make \
 && curl -fsSL https://gitlab.com/OldManProgrammer/unix-tree/-/archive/${TREE_VERSION}/unix-tree-${TREE_VERSION}.tar.gz | tar -xz -C /tmp \
 && make -C /tmp/unix-tree-${TREE_VERSION} \
 && install -m 0755 /tmp/unix-tree-${TREE_VERSION}/tree /rootfs/usr/local/bin/tree

# Alpine layout compatibility: python and pip names, and the Debian/Alpine CA bundle path
# that scripts hardcode (RHEL keeps the bundle under /etc/pki; /etc/ssl/certs is a symlink to it).
RUN test -x /rootfs/usr/bin/pip3.12 \
 && ln -s python3.12 /rootfs/usr/bin/python \
 && ln -s pip3.12 /rootfs/usr/bin/pip && ln -s pip3.12 /rootfs/usr/bin/pip3 \
 && mkdir -p /rootfs/etc/pki/tls/certs \
 && ln -sf ca-bundle.crt /rootfs/etc/pki/tls/certs/ca-certificates.crt

# Python tools are installed in a venv to avoid polluting system site-packages
# (yamllint, pyflakes and requests are not in the UBI repos either). The venv is built at
# its final path so the script shebangs resolve, then copied into the rootfs.
# The system python3 gets the reviewed packages skill scripts import (#42414): exact
# versions with hashes, prebuilt wheels only, so nothing compiles or runs a setup hook.
COPY ubi/python-requirements.txt /tmp/python-requirements.txt
RUN dnf install -y python3.12 python3.12-pip nodejs npm \
 && python3.12 -m venv /opt/python-tools \
 && /opt/python-tools/bin/pip install --no-cache-dir --upgrade pip \
 && /opt/python-tools/bin/pip install --no-cache-dir poetry black flake8 mypy yamllint pyflakes requests \
 && mkdir -p /rootfs/opt && cp -a /opt/python-tools /rootfs/opt/python-tools \
 && ln -s python3.12 /rootfs/usr/bin/python3 \
 && python3.12 -m pip install --no-cache-dir --root /rootfs --prefix /usr \
      --ignore-installed --require-hashes --only-binary :all: -r /tmp/python-requirements.txt \
 && npm install -g --prefix /rootfs/usr/local yarn pnpm

# Some Python packages (filelock, platformdirs) ship a CycloneDX SBOM that lists no
# components, and Red Hat's image scanner rejects the whole image because of one. Only
# those are removed: the others list real bundled libraries. The tools above are not
# pinned, so the files are found by content and not by package name.
RUN find /rootfs -type f -path '*/sboms/*.json' -print0 \
  | xargs -0 -r python3.12 -I -c 'import json, os, sys; [(print("removing empty SBOM", f), os.remove(f)) for f in sys.argv[1:] if (d := json.load(open(f))).get("bomFormat") == "CycloneDX" and not d.get("components")]'

# Patch pnpm's vendored node-tar.
# pnpm vendors its own copy of node-tar, and 11.17.0 shipped tar 7.5.20 carrying
# GHSA-r292-9mhp-454m (uncontrolled recursion in mapHas/filesFilter -> uncatchable
# stack-overflow DoS when extracting a crafted tarball). pnpm is a supported build
# runner here (orchestrator_agent.go offers `pnpm lint/build/test` on cloned
# repos), so overwrite whatever vendored copies the installed pnpm ships.
# Keep TAR_VERSION on the major pnpm itself ships (8 since pnpm 12) and no older than
# its copy: this step overwrites that copy, so a stale pin puts fixed CVEs back.
#
# The copies are discovered, not hardcoded: pnpm used to bundle a second one under
# artifacts/exe/dist/ and dropped it in 11.24.0, which broke the earlier fixed-path
# check and failed the release build. Finding zero copies is a pass (nothing
# vendored means nothing vulnerable); every copy that is found must report
# TAR_VERSION afterwards. Bump TAR_VERSION when the Trivy scan flags it again.
ARG TAR_VERSION=8.1.8
RUN npm install --no-save --prefix /tmp/tarfix "tar@${TAR_VERSION}" \
    && for d in $(find /rootfs/usr/local/lib/node_modules/pnpm \
                    -type d -path '*/node_modules/tar' -prune -print); do \
         rm -rf "$d" && cp -R /tmp/tarfix/node_modules/tar "$d"; \
       done \
    && rm -rf /tmp/tarfix \
    && for d in $(find /rootfs/usr/local/lib/node_modules/pnpm \
                    -type d -path '*/node_modules/tar' -prune -print); do \
         grep -q "\"version\": \"${TAR_VERSION}\"" "$d/package.json" \
           || { echo "ERROR: unpatched pnpm vendored tar at $d"; exit 1; }; \
       done

# Patch the undici that npm vendors (for node-gyp) in the Red Hat nodejs:24 RPM.
# npm 11.19.1 ships undici 6.28.0 (GHSA-rfgv-xxqx-mfg5, GHSA-xjj6-f33q-929c,
# GHSA-qrxm-fqhp-jwvm, GHSA-2m5v-pch6-74hx); Red Hat has no fixed npm build yet.
# undici is pure JS with no dependencies, and this is a bump within node-gyp's
# ^6.25.0 range. Copies are discovered, not hardcoded; every copy found must report
# the patched version afterwards, and at least one must be found. Drop this once
# the RPM catches up.
ARG UNDICI_VERSION=6.29.1
RUN npm install --no-save --prefix /tmp/npmfix "undici@${UNDICI_VERSION}" \
    && patched=0 \
    && for d in $(find /rootfs/usr/lib/node_modules/npm -type d -path "*/node_modules/undici" -prune -print); do \
         rm -rf "$d" && cp -R /tmp/npmfix/node_modules/undici "$d"; \
         grep -q "\"version\": \"${UNDICI_VERSION}\"" "$d/package.json" \
           || { echo "ERROR: unpatched npm vendored undici at $d"; exit 1; }; \
         patched=$((patched + 1)); \
       done \
    && { [ "$patched" -gt 0 ] || { echo "ERROR: no npm vendored undici found to patch"; exit 1; }; } \
    && rm -rf /tmp/npmfix

# Final stage
FROM registry.access.redhat.com/ubi9/ubi-micro
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-code-analysis" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee code analysis agent" \
      description="Code analysis agent used by Nudgebee to investigate and fix issues in source repositories."

# Keep dependency/build caches in explicit, workspace-owned locations so the
# runtime can share them across worktrees and remove them safely when idle.
ENV HOME=/home/appuser LANG=C.UTF-8 \
    PATH=/usr/local/go/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin \
    GOCACHE=/tmp/code-analysis/shared-cache/go-build \
    GOMODCACHE=/tmp/code-analysis/shared-cache/go-mod \
    GOLANGCI_LINT_CACHE=/tmp/code-analysis/shared-cache/go-lint \
    PIP_CACHE_DIR=/tmp/code-analysis/shared-cache/python/pip \
    PYTHONPYCACHEPREFIX=/tmp/code-analysis/shared-cache/python/pycache \
    npm_config_cache=/tmp/code-analysis/shared-cache/node/npm \
    PNPM_HOME=/tmp/code-analysis/shared-cache/node/pnpm \
    MAVEN_OPTS=-Dmaven.repo.local=/tmp/code-analysis/shared-cache/maven \
    GRADLE_USER_HOME=/tmp/code-analysis/shared-cache/gradle

COPY --from=rootfs-builder /rootfs/ /

# Copy Go toolchain and golangci-lint from builder.
# Go is copied from the builder stage because the UBI repos ship an older Go than the
# builder, which fails on target repos whose go.mod requires a newer toolchain
# (e.g. nudgebee/api-server/services requires >= 1.26.1).
COPY --from=builder /usr/local/go /usr/local/go
COPY --from=builder /usr/local/bin/golangci-lint /usr/local/bin/nbctl /usr/local/bin/
# The real glab and gh sit outside PATH: /usr/local/bin/{glab,gh} are the SCM wrapper below.
COPY --from=scm-cli-builder /usr/local/bin/glab /usr/local/libexec/glab
COPY --from=scm-cli-builder /out/gh/gh /usr/local/libexec/gh
COPY --from=builder /app/code-analysis-agent /app/code-analysis-agent
COPY --from=builder /app/shim /usr/local/bin/shim
COPY --from=repo deploy/containers/ubi/nb-uid-entrypoint.sh /usr/local/bin/nb-uid-entrypoint.sh

# gcc is installed above for race tests, and a C compiler on PATH flips Go's
# default to CGO_ENABLED=1 for every build. Keep cgo off by default so the agent's
# builds and the automatic build check compile exactly as they did without gcc.
# Set in GOROOT/go.env rather than ENV so it also applies on the /execute path,
# which builds its own environment. CGO_ENABLED=1 on a command still overrides it.
RUN echo 'CGO_ENABLED=0' >> /usr/local/go/go.env \
    && test "$(go env CGO_ENABLED)" = "0"

# yamllint: lets the agent confirm that a YAML file it edited (Helm values, plain
# manifests) still parses. The stock config also reports style findings and exits
# non-zero on a line over 80 characters, which reads as "I broke this" on a file
# that was already like that. /usr/local/bin/yamllint therefore defaults to a
# config that reports only syntax errors and duplicate keys. It is a wrapper
# rather than an ENV so the default also holds on the /execute path, which builds
# its own environment. A repository's own .yamllint, or a YAMLLINT_CONFIG_FILE set
# by the caller, still wins. Helm chart templates are Go templates, not YAML, and
# report a syntax error either way.
# The last three lines fail the build if that default stops working: a valid
# document must pass, a duplicate key and a broken indent must not.
RUN for t in poetry black flake8 mypy pyflakes; do ln -s /opt/python-tools/bin/$t /usr/local/bin/$t; done \
 && mkdir -p /etc/yamllint \
 && printf 'rules:\n  key-duplicates: enable\n' > /etc/yamllint/syntax-only.yaml \
 && printf '%s\n' \
      '#!/bin/sh' \
      'export YAMLLINT_CONFIG_FILE="${YAMLLINT_CONFIG_FILE:-/etc/yamllint/syntax-only.yaml}"' \
      'exec /opt/python-tools/bin/yamllint "$@"' > /usr/local/bin/yamllint \
 && chmod 755 /usr/local/bin/yamllint \
 && printf 'a: 1\nb: [x, y]\n' | yamllint - \
 && ! printf 'a: 1\na: 2\n' | yamllint - > /dev/null \
 && ! printf 'a: 1\n b: 2\n' | yamllint - > /dev/null

# gh, glab and git reach GitHub/GitLab through llm-server, which adds the
# integration's credential, when llm-server sets NB_SCM_PROXY_URL for a
# command; otherwise the wrapper runs the real tool unchanged (#41852).
# /usr/local/bin comes before /usr/bin on every PATH here, including the one
# /execute pins.
COPY --from=builder /app/scm-wrapper.sh /usr/local/libexec/scm-wrapper
RUN chmod 755 /usr/local/libexec/scm-wrapper && \
    ln -sf /usr/local/libexec/scm-wrapper /usr/local/bin/gh && \
    ln -sf /usr/local/libexec/scm-wrapper /usr/local/bin/git && \
    ln -sf /usr/local/libexec/scm-wrapper /usr/local/bin/glab

# Create symlinks for commands executed through an authenticated server-side
# boundary. Long-lived cloud credentials never enter the shared workspace
# process; a provider may still return a deliberately requested short-lived
# access token as command output.
RUN ln -sf /usr/local/bin/shim /usr/local/bin/kubectl && \
    ln -sf /usr/local/bin/shim /usr/local/bin/aws && \
    ln -sf /usr/local/bin/shim /usr/local/bin/gcloud && \
    ln -sf /usr/local/bin/shim /usr/local/bin/gsutil && \
    ln -sf /usr/local/bin/shim /usr/local/bin/bq && \
    ln -sf /usr/local/bin/shim /usr/local/bin/az && \
    ln -sf /usr/local/bin/shim /usr/local/bin/helm && \
    ln -sf /usr/local/bin/shim /usr/local/bin/psql && \
    ln -sf /usr/local/bin/shim /usr/local/bin/mysql && \
    ln -sf /usr/local/bin/shim /usr/local/bin/redis-cli && \
    ln -sf /usr/local/bin/shim /usr/local/bin/argocd && \
    ln -sf /usr/local/bin/shim /usr/local/bin/clickhouse-client && \
    ln -sf /usr/local/bin/shim /usr/local/bin/rabbitmqadmin && \
    ln -sf /usr/local/bin/shim /usr/local/bin/rabbitmq-api && \
    ln -sf /usr/local/bin/shim /usr/local/bin/sqlcmd && \
    ln -sf /usr/local/bin/shim /usr/local/bin/sqlplus && \
    ln -sf /usr/local/bin/shim /usr/local/bin/ssh

# OpenShift runs the container as a random UID in group 0, so everything the agent
# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

# The workspace pod (llm-server/workspace/workspace.go) overrides the command, so the
# entrypoint below does not run there. It runs as UID 1000 / GID 3000 on a read-only root
# filesystem, with emptyDirs over /tmp, /home/appuser and /tmp/code-analysis, so the
# passwd/group entries for that user have to exist in the image (the Alpine image had
# `appuser`). The entrypoint covers any other random UID (OpenShift) at container start.
# COPY --from creates the destination dirs as root 755, so permissions are set here.
RUN mkdir -p /home/appuser /app/workspaces /tmp/code-analysis \
 && chgrp -R 0 /home/appuser /tmp/code-analysis /app && chmod -R g=u /home/appuser /tmp/code-analysis /app \
 && echo "appuser:x:1000:3000:appuser:/home/appuser:/sbin/nologin" >> /etc/passwd \
 && echo "appuser:x:3000:" >> /etc/group \
 && echo "nbuser:x:1001:0:nbuser:/home/appuser:/sbin/nologin" >> /etc/passwd \
 && chmod g=u /etc/passwd

# Parity gate: fail the build if a command the agent relies on is not on PATH.
COPY ubi/required-commands.txt /tmp/required-commands.txt
RUN missing=""; for c in $(grep -v '^#' /tmp/required-commands.txt); do command -v "$c" >/dev/null 2>&1 || missing="$missing $c"; done; \
    rm -f /tmp/required-commands.txt; \
    if [ -n "$missing" ]; then echo "MISSING COMMANDS:$missing"; exit 1; fi

# Python gate: every package pinned in python-requirements.txt must be installed for the
# system python3 at its pinned version, and its top-level modules must import. The
# second command loads the compiled parts (lxml, pillow, pyyaml's C loader), which a
# top-level import does not. llm-server's knownPythonPackages is checked against the
# same file by TestKnownPythonPackagesMatchImage.
COPY ubi/python-requirements.txt ubi/check-python-packages.py /tmp/
RUN python3 -I -B /tmp/check-python-packages.py /tmp/python-requirements.txt \
 && python3 -I -B -c 'import lxml.etree, PIL.Image, yaml; PIL.Image.new("RGB", (1, 1)); yaml.CSafeLoader' \
 && rm -f /tmp/python-requirements.txt /tmp/check-python-packages.py

WORKDIR /app
USER 1001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/nb-uid-entrypoint.sh"]
CMD ["/app/code-analysis-agent"]
