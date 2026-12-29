# Go CLIs built from source on a patched toolchain, fetched through the Go module
# proxy.
# - sqlcmd: the go-sqlcmd v1.10.0 release binary is built on Go 1.26.0 and carries
#   stdlib CVEs fixed in later patch releases; there is no newer go-sqlcmd release,
#   so rebuild the same tag.
# - helm: the OpenShift mirror's "latest" tarball is v3.17.4, which links
#   containerd v1.7.24 and docker/cli v25 (both with fixed CVEs). Current helm v3
#   no longer depends on either. A source build also sidesteps get.helm.sh, which
#   the self-hosted CI runner's egress cannot reach.
FROM ghcr.io/nudgebee/golang:1.26.12 AS go-builder
ENV CGO_ENABLED=0
ENV GOTOOLCHAIN=local
RUN SQLCMD_VERSION="v1.10.0" && \
    go install -ldflags "-X main.version=${SQLCMD_VERSION}" \
    "github.com/microsoft/go-sqlcmd/cmd/modern@${SQLCMD_VERSION}"
RUN HELM_VERSION="v3.22.1" && \
    go install -ldflags "-s -w -X helm.sh/helm/v3/internal/version.version=${HELM_VERSION}" \
    "helm.sh/helm/v3/cmd/helm@${HELM_VERSION}"

# glab, for the GitLab CLI step. Own stage because glab v1.122+ needs Go 1.27; keep the
# version in lockstep with llm/llm-server and llm/code-analysis.
FROM ghcr.io/nudgebee/golang:1.27.5 AS glab-builder
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
# Built through a throwaway module, not `go install`, which would keep the release's own
# golang.org/x versions and the CVEs fixed since.
RUN mkdir /tmp/glab && cd /tmp/glab && go mod init glab-build \
    && go get gitlab.com/gitlab-org/cli/cmd/glab@v1.126.0 golang.org/x/net@v0.64.0 golang.org/x/crypto@v0.60.0 \
    && go build -trimpath -ldflags="-s -w -X main.version=v1.126.0" -o /go/bin/glab gitlab.com/gitlab-org/cli/cmd/glab \
    && rm -rf /tmp/glab

# PostgreSQL 17 client tools (psql, pg_dump, pg_restore, pg_isready, ...), built from the
# official source: UBI ships only the end-of-life 13 client and no postgresql module. An
# older client is not enough: psql 16's \l and pg_dump 16 both fail against a 17 server.
# The 17 tarball needs bison and flex to build; UBI ships neither, so they are built first.
FROM registry.access.redhat.com/ubi9 AS pg-builder
ARG PG_VERSION=17.12
ARG PG_SHA256=9cf136a703d8ee2f83465c43be4e9e8e7930c82b0bfba13be7e2537be769ac55
ARG BISON_VERSION=3.8.2
ARG BISON_SHA256=9bba0214ccf7f1079c5d59210045227bcf619519840ebfa80cd3849cff5a5bf2
ARG FLEX_VERSION=2.6.4
ARG FLEX_SHA256=e87aae032bf07c26f85ac0ed3250998c37621d95f8bd748b31f15b33c45ee995
RUN dnf install -y --setopt=install_weak_deps=false gcc make m4 bzip2 xz findutils diffutils \
      perl openssl-devel krb5-devel zlib-devel libedit-devel
# ftp.gnu.org is often slow or unreachable, so it is only the fallback.
RUN { curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 -o /tmp/bison.tar.xz \
      "https://mirrors.kernel.org/gnu/bison/bison-${BISON_VERSION}.tar.xz" || \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 -o /tmp/bison.tar.xz \
      "https://ftp.gnu.org/gnu/bison/bison-${BISON_VERSION}.tar.xz"; } && \
    echo "${BISON_SHA256}  /tmp/bison.tar.xz" | sha256sum -c - && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 -o /tmp/flex.tar.gz \
      "https://github.com/westes/flex/releases/download/v${FLEX_VERSION}/flex-${FLEX_VERSION}.tar.gz" && \
    echo "${FLEX_SHA256}  /tmp/flex.tar.gz" | sha256sum -c - && \
    mkdir /tmp/bison /tmp/flex && \
    tar -xJf /tmp/bison.tar.xz --strip-components=1 -C /tmp/bison && \
    tar -xzf /tmp/flex.tar.gz --strip-components=1 -C /tmp/flex && \
    cd /tmp/bison && ./configure --disable-nls && make && make install && \
    cd /tmp/flex && ./configure --disable-shared CFLAGS="-g -O2 -D_GNU_SOURCE" && \
    make -C src flex && install -m 0755 src/flex /usr/local/bin/flex
RUN curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 -o /tmp/pg.tar.bz2 \
      "https://ftp.postgresql.org/pub/source/v${PG_VERSION}/postgresql-${PG_VERSION}.tar.bz2" && \
    echo "${PG_SHA256}  /tmp/pg.tar.bz2" | sha256sum -c - && \
    mkdir /tmp/pg && tar -xjf /tmp/pg.tar.bz2 --strip-components=1 -C /tmp/pg && cd /tmp/pg && \
    ./configure --prefix=/usr/local --without-icu --with-libedit-preferred --with-openssl --with-gssapi && \
    for d in src/interfaces/libpq src/bin/psql src/bin/pg_dump src/bin/scripts; do \
      make -C "$d" && make -C "$d" install DESTDIR=/out || exit 1; \
    done && \
    rm -rf /out/usr/local/include /out/usr/local/lib/pkgconfig /out/usr/local/lib/*.a

# ---------------------------------------------------------------------------
# Everything the image needs is assembled under /rootfs on full UBI 9, then copied onto
# ubi-micro, which has no package manager. No EPEL: Red Hat certification does not allow
# it, so tools missing from the UBI repos are built from source or fetched as releases.
# ---------------------------------------------------------------------------
FROM registry.access.redhat.com/ubi9 AS rootfs-builder

ARG KUBECTL_VERSION=v1.32.13
ARG ARGOCD_VERSION=v3.5.6
ARG CLICKHOUSE_VERSION=24.8.10.5
ARG GH_VERSION=2.102.0
ARG KCAT_VERSION=1.7.1
ARG YAJL_VERSION=2.1.0
ARG PWSH_VERSION=7.6.11

# Bump (ISO week) to re-run the dnf layer and pick up current security updates.
ARG OS_PKG_EPOCH=2026-W51

# Node is installed from pinned, signature-verified RPM files: since 2026-11-30 the UBI
# AppStream repodata lists no Node 24 package (`dnf install nodejs` finds Node 16 only),
# while the files are still on the CDN. These pins get no OS_PKG_EPOCH refresh — go back
# to installing `nodejs npm` by name once the repo lists Node 24 again. Same pins as
# llm/code-analysis; keep them in lockstep.
ARG NODE_RPM_VERSION=24.22.1-5.module+el9.8.0+25292+33251f3b
ARG NPM_RPM_VERSION=11.19.1-1.24.22.1.5.module+el9.8.0+25292+33251f3b
RUN mkdir /tmp/node-rpms && cd /tmp/node-rpms \
 && arch="$(uname -m)" \
 && base="https://cdn-ubi.redhat.com/content/public/ubi/dist/ubi9/9/${arch}/appstream/os/Packages/n" \
 && for rpm in "nodejs-${NODE_RPM_VERSION}.${arch}" "nodejs-libs-${NODE_RPM_VERSION}.${arch}" "npm-${NPM_RPM_VERSION}.noarch"; do \
      curl -fsSLO --retry 3 --retry-delay 2 --retry-connrefused "${base}/${rpm}.rpm" || exit 1; \
    done \
 && rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-redhat-release \
 && for f in *.rpm; do \
      rpm -K "$f" | grep -q "signatures OK" || { echo "ERROR: $f is not signed by Red Hat"; exit 1; }; \
    done

# One transaction: once redhat-release is in /rootfs, a second --installroot install
# reads the repos from /rootfs and asks for a RHEL entitlement.
# libicu and openssl-libs are PowerShell's only shared-library dependencies; nss_wrapper
# is for entrypoint.sh.
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf -y --setopt=module_platform_id=platform:el9 module enable nodejs:24 \
 && dnf -y --installroot /rootfs --releasever 9 --setopt=module_platform_id=platform:el9 \
      module enable redis:7 nodejs:24 \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=module_platform_id=platform:el9 \
      --setopt=install_weak_deps=false --nodocs \
      bash coreutils findutils grep sed gawk diffutils which tar gzip bzip2 xz unzip \
      git vim-enhanced jq less tzdata ca-certificates openssl openssh-clients \
      python3.12 python3.12-pip \
      bind-utils iputils tcpdump curl nmap nmap-ncat net-tools iproute mtr iperf3 \
      strace lsof pciutils psmisc util-linux procps-ng logrotate \
      hostname patch perl-Digest-SHA wget bc \
      mariadb redis librdkafka libedit krb5-libs \
      libicu openssl-libs nss_wrapper \
      /tmp/node-rpms/*.rpm \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/*

# python/pip names, and the Debian CA bundle path that scripts hardcode.
RUN ln -sf python3.12 /rootfs/usr/bin/python3 \
 && ln -sf python3.12 /rootfs/usr/bin/python \
 && ln -sf pip3.12 /rootfs/usr/bin/pip \
 && ln -sf pip3.12 /rootfs/usr/bin/pip3 \
 && ln -sf nc /rootfs/usr/bin/netcat \
 && ln -sf ca-bundle.crt /rootfs/etc/pki/tls/certs/ca-certificates.crt

# Build-only toolchain; stays in this stage.
RUN dnf install -y --setopt=install_weak_deps=false gcc gcc-c++ make cmake pkgconf-pkg-config \
      tar gzip findutils which unzip python3.12 python3.12-pip librdkafka-devel

# kubectl (no UBI package — install the released binary)
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /rootfs/usr/local/bin/kubectl \
    "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${ARCH}/kubectl" && \
    chmod 0755 /rootfs/usr/local/bin/kubectl

RUN curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /rootfs/usr/bin/rabbitmqadmin \
    "https://raw.githubusercontent.com/rabbitmq/rabbitmq-management/v3.8.9/bin/rabbitmqadmin" && \
    chmod 0755 /rootfs/usr/bin/rabbitmqadmin

# GitHub CLI (gh) — the runbook-server "GitHub CLI" step runs in this image with
# the customer's GitHub token, so the release is pinned and checked against its
# published sha256 per architecture.
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    case "${ARCH}" in \
      amd64) GH_SHA256="bb766f710eef8ede859c18578c72c327597cd4c8a85b06001b1f3843c6019386" ;; \
      arm64) GH_SHA256="7862c86c72f43df3a2d93ddde6f473285b4e2af61b494849846827e513ef6484" ;; \
    esac && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /tmp/gh.tar.gz \
    "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${ARCH}.tar.gz" && \
    echo "${GH_SHA256}  /tmp/gh.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/gh.tar.gz -C /rootfs/usr/local/bin --strip-components=2 "gh_${GH_VERSION}_linux_${ARCH}/bin/gh" && \
    rm -f /tmp/gh.tar.gz

RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /rootfs/usr/local/bin/argocd \
    "https://github.com/argoproj/argo-cd/releases/download/${ARGOCD_VERSION}/argocd-linux-${ARCH}" && \
    chmod 0755 /rootfs/usr/local/bin/argocd

# ClickHouse client — the standalone multicall binary from the GitHub release.
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /tmp/clickhouse.tgz \
    "https://github.com/ClickHouse/ClickHouse/releases/download/v${CLICKHOUSE_VERSION}-lts/clickhouse-common-static-${CLICKHOUSE_VERSION}-${ARCH}.tgz" && \
    tar -xzf /tmp/clickhouse.tgz --strip-components=3 -C /rootfs/usr/local/bin "clickhouse-common-static-${CLICKHOUSE_VERSION}/usr/bin/clickhouse" && \
    chmod 0755 /rootfs/usr/local/bin/clickhouse && \
    ln -sf clickhouse /rootfs/usr/local/bin/clickhouse-client && \
    rm -f /tmp/clickhouse.tgz

# kcat — built against UBI's librdkafka. yajl is linked statically; it provides `kcat -J`,
# which the Kafka agent pipes into jq.
RUN mkdir -p /tmp/yajl /tmp/kcat && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
      "https://github.com/lloyd/yajl/archive/refs/tags/${YAJL_VERSION}.tar.gz" \
      | tar -xz --strip-components=1 -C /tmp/yajl && \
    cmake -S /tmp/yajl -B /tmp/yajl/out -DCMAKE_INSTALL_PREFIX=/usr/local \
      -DCMAKE_POLICY_VERSION_MINIMUM=3.5 -DCMAKE_POSITION_INDEPENDENT_CODE=ON && \
    make -C /tmp/yajl/out install && \
    mv /usr/local/lib/libyajl_s.a /usr/local/lib/libyajl.a && rm -f /usr/local/lib/libyajl.so* && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
      "https://github.com/edenhill/kcat/archive/refs/tags/${KCAT_VERSION}.tar.gz" \
      | tar -xz --strip-components=1 -C /tmp/kcat && \
    cd /tmp/kcat && CPPFLAGS=-I/usr/local/include LDFLAGS=-L/usr/local/lib ./configure && make && \
    ./kcat -V | grep -q JSON && \
    install -m 0755 kcat /rootfs/usr/local/bin/kcat && \
    rm -rf /tmp/yajl /tmp/kcat

RUN ARCH=$(uname -m) && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
      -o /tmp/awscliv2.zip "https://awscli.amazonaws.com/awscli-exe-linux-${ARCH}.zip" && \
    unzip -q /tmp/awscliv2.zip -d /tmp/aws-unpack && \
    /tmp/aws-unpack/aws/install --install-dir /usr/local/aws-cli --bin-dir /usr/local/bin && \
    cp -a /usr/local/aws-cli /rootfs/usr/local/aws-cli && \
    cp -a /usr/local/bin/aws /usr/local/bin/aws_completer /rootfs/usr/local/bin/ && \
    rm -rf /tmp/awscliv2.zip /tmp/aws-unpack

RUN export CLOUDSDK_INSTALL_DIR=/opt CLOUDSDK_PYTHON=/usr/bin/python3.12 && \
    curl -fsSL --connect-timeout 15 https://sdk.cloud.google.com | bash -s -- --disable-prompts && \
    /opt/google-cloud-sdk/bin/gcloud components install beta alpha --quiet && \
    rm -rf /opt/google-cloud-sdk/.install/.backup && \
    cp -a /opt/google-cloud-sdk /rootfs/opt/google-cloud-sdk

# Into the system python, not a venv: user scripts import requests, yaml, kubernetes and
# the azure SDK. The second install lifts transitive packages past published CVE fixes.
COPY requirements.txt /tmp/requirements.txt
RUN python3.12 -m pip install --no-cache-dir -r /tmp/requirements.txt azure-cli && \
    python3.12 -m pip install --no-cache-dir --upgrade \
    'setuptools>=78.1.1' 'urllib3>=2.8.0' 'certifi>=2026.10.18' 'msgpack>=1.2.3' && \
    mkdir -p /rootfs/usr/local/lib /rootfs/usr/local/lib64 && \
    cp -a /usr/local/lib/python3.12 /rootfs/usr/local/lib/ && \
    { [ ! -d /usr/local/lib64/python3.12 ] || cp -a /usr/local/lib64/python3.12 /rootfs/usr/local/lib64/; } && \
    cp -a /usr/local/bin/az /rootfs/usr/local/bin/az

# PowerShell (pwsh) — installed from the MIT-licensed, self-contained "binary archive"
# tarball published on GitHub releases (NOT mcr.microsoft.com, NOT EPEL), verified
# against the release's published sha256 per architecture. Extracted to the standard
# /opt/microsoft/powershell/7 path and symlinked onto PATH.
RUN case "$(uname -m)" in \
      x86_64)  PWSH_ARCH=x64;   PWSH_SHA256="8c0150127a24e1d2058b725d205fde9c64217934f9ff7bb1b5e14ccc68a2d798" ;; \
      aarch64) PWSH_ARCH=arm64; PWSH_SHA256="92e565d57588b625d3f086b94101bc5b1250cc22d07f50b02b1f7313fee7ebb0" ;; \
      *) echo "unsupported architecture $(uname -m)"; exit 1 ;; \
    esac && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
      -o /tmp/powershell.tar.gz \
      "https://github.com/PowerShell/PowerShell/releases/download/v${PWSH_VERSION}/powershell-${PWSH_VERSION}-linux-${PWSH_ARCH}.tar.gz" && \
    echo "${PWSH_SHA256}  /tmp/powershell.tar.gz" | sha256sum -c - && \
    mkdir -p /rootfs/opt/microsoft/powershell/7 && \
    tar -xzf /tmp/powershell.tar.gz -C /rootfs/opt/microsoft/powershell/7 && \
    chmod 0755 /rootfs/opt/microsoft/powershell/7/pwsh && \
    ln -sf /opt/microsoft/powershell/7/pwsh /rootfs/usr/local/bin/pwsh && \
    rm -f /tmp/powershell.tar.gz

FROM registry.access.redhat.com/ubi9/ubi-micro
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-debug" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee debug toolbox" \
      description="Toolbox image in which Nudgebee debugs workloads in Kubernetes clusters and runs automation scripts."

ENV HOME=/home/nudgebee \
    LANG=C.UTF-8 \
    CLOUDSDK_PYTHON=/usr/bin/python3.12 \
    POWERSHELL_TELEMETRY_OPTOUT=1 \
    PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/opt/google-cloud-sdk/bin

COPY --from=rootfs-builder /rootfs/ /
COPY --from=pg-builder /out/ /
COPY --from=go-builder /go/bin/helm /usr/local/bin/helm
COPY --from=go-builder /go/bin/modern /usr/local/bin/sqlcmd
COPY --from=glab-builder /go/bin/glab /usr/local/bin/glab
COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh
COPY --from=repo LICENSE /licenses/LICENSE

WORKDIR /app
COPY pdb-node-drain.py .

# OpenShift runs the container as a random UID in group 0, so HOME and WORKDIR are
# writable by group 0. entrypoint.sh is not the ENTRYPOINT: a pod that sets its own
# command would skip it, so workflow-server names it in the script Job's command.
RUN mkdir -p /home/nudgebee && \
    echo "nudgebee:x:1001:0:nudgebee:/home/nudgebee:/bin/bash" >> /etc/passwd && \
    chown -R 1001:0 /home/nudgebee /app && chmod -R g=u /home/nudgebee /app

# Fail the build if a tool or library that Nudgebee or user scripts call is missing.
RUN missing=""; \
    for c in bash sh python3 pip git vim curl jq openssl ssh unzip xz bzip2 less \
             node npm pwsh gh glab aws az gcloud kubectl helm argocd \
             psql pg_dump pg_isready mysql mariadb redis-cli clickhouse clickhouse-client sqlcmd kcat rabbitmqadmin \
             hostname shasum patch wget bc pgrep netcat \
             dig nslookup host ping nc nmap tcpdump mtr iperf3 ip ss netstat strace lsof ps top killall; do \
      command -v "$c" >/dev/null 2>&1 || missing="$missing $c"; \
    done; \
    if [ -n "$missing" ]; then echo "MISSING COMMANDS:$missing"; exit 1; fi; \
    psql --version | grep -q " 17\." && \
    python3 -c "import requests, yaml, kubernetes, azure.core, azure.mgmt.compute, azure.mgmt.resource" && \
    test -d /opt/google-cloud-sdk/lib/surface/beta && test -d /opt/google-cloud-sdk/lib/surface/alpha && \
    test -f /usr/lib64/libnss_wrapper.so

USER 1001
ENTRYPOINT ["bash"]
