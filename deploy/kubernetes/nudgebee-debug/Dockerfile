# Go CLIs built from source on a patched toolchain, fetched through the Go module
# proxy.
# - sqlcmd: the go-sqlcmd v1.10.0 release binary is built on Go 1.26.0 and carries
#   stdlib CVEs fixed in later patch releases; there is no newer go-sqlcmd release,
#   so rebuild the same tag.
# - helm: the OpenShift mirror's "latest" tarball is v3.17.4, which links
#   containerd v1.7.24 and docker/cli v25 (both with fixed CVEs). Current helm v3
#   no longer depends on either. A source build also sidesteps get.helm.sh, which
#   the self-hosted CI runner's egress cannot reach.
FROM ghcr.io/nudgebee/golang:1.26.10 AS go-builder
ENV CGO_ENABLED=0
ENV GOTOOLCHAIN=local
RUN SQLCMD_VERSION="v1.10.0" && \
    go install -ldflags "-X main.version=${SQLCMD_VERSION}" \
    "github.com/microsoft/go-sqlcmd/cmd/modern@${SQLCMD_VERSION}"
RUN HELM_VERSION="v3.22.1" && \
    go install -ldflags "-s -w -X helm.sh/helm/v3/internal/version.version=${HELM_VERSION}" \
    "helm.sh/helm/v3/cmd/helm@${HELM_VERSION}"

# glibc base (Debian). The previous python:3.13-alpine (musl) base could not run
# the official ClickHouse binary — it is glibc-linked and crashed with
# "Segmentation fault (core dumped)" on musl (gcompat / alpine-pkg-glibc are
# insufficient for ClickHouse). Every other client we install is glibc-friendly
# on this base too.
FROM ghcr.io/nudgebee/python:3.13-slim
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-debug" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee debug toolbox" \
      description="Troubleshooting toolbox image used by Nudgebee to debug workloads in Kubernetes clusters."


ENV DEBIAN_FRONTEND=noninteractive

RUN sed -i 's|http://deb.debian.org|https://deb.debian.org|g' /etc/apt/sources.list.d/debian.sources && \
    echo 'Acquire::Retries "3";' > /etc/apt/apt.conf.d/80-retries && \
    apt-get update && \
    apt-get upgrade -y && \
    apt-get install -y --no-install-recommends \
    # build/code
    build-essential git bash bash-completion ncurses-bin vim tmux jq less gawk \
    # network
    dnsutils iputils-ping tcpdump curl nmap tcpflow iftop net-tools iproute2 mtr-tiny netcat-openbsd bridge-utils iperf ngrep sed \
    # certificates
    ca-certificates openssl \
    # processes/io
    htop atop strace iotop sysstat ltrace ncdu logrotate hdparm pciutils psmisc tree pv util-linux procps \
    # pg
    postgresql-client \
    # aws-cli
    awscli \
    # redis (redis-cli)
    redis-tools \
    # mysql / mariadb client
    default-mysql-client \
    # kafka (kcat — light single-binary metadata/produce/consume client)
    kcat \
    # ssh client
    openssh-client \
    && rm -rf /var/lib/apt/lists/*

# kubectl (no apt package on Debian — install the released binary)
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    K8S_VERSION="v1.32.13" && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /usr/local/bin/kubectl \
    "https://dl.k8s.io/release/${K8S_VERSION}/bin/linux/${ARCH}/kubectl" && \
    chmod +x /usr/local/bin/kubectl

# helm, built in the go-builder stage above
COPY --from=go-builder /go/bin/helm /usr/local/bin/helm

RUN curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /usr/bin/rabbitmqadmin \
    "https://raw.githubusercontent.com/rabbitmq/rabbitmq-management/v3.8.9/bin/rabbitmqadmin" && \
    chmod +x /usr/bin/rabbitmqadmin

# GitHub CLI (gh) — the runbook-server "GitHub CLI" step runs in this image with
# the customer's GitHub token, so the release is pinned and checked against its
# published sha256 per architecture.
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    GH_VERSION="2.102.0" && \
    case "${ARCH}" in \
      amd64) GH_SHA256="bb766f710eef8ede859c18578c72c327597cd4c8a85b06001b1f3843c6019386" ;; \
      arm64) GH_SHA256="7862c86c72f43df3a2d93ddde6f473285b4e2af61b494849846827e513ef6484" ;; \
    esac && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o gh.tar.gz \
    "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${ARCH}.tar.gz" && \
    echo "${GH_SHA256}  gh.tar.gz" | sha256sum -c - && \
    tar -xzf gh.tar.gz -C /usr/local/bin --strip-components=2 "gh_${GH_VERSION}_linux_${ARCH}/bin/gh" && \
    rm -f gh.tar.gz && \
    gh --version

WORKDIR /app
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY pdb-node-drain.py .
RUN curl -fsSL --connect-timeout 15 https://sdk.cloud.google.com | bash
ENV PATH=/root/google-cloud-sdk/bin:$PATH
RUN gcloud components install beta alpha --quiet && rm -rf /root/google-cloud-sdk/.install/.backup
RUN pip install --no-cache-dir azure-cli
# Lift transitive Python packages pulled in above (azure-cli, gcloud) past their
# published CVE fixes.
RUN pip install --no-cache-dir --upgrade \
    'setuptools>=78.1.1' 'urllib3>=2.8.0' 'certifi>=2026.10.18' 'msgpack>=1.2.3'

RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /usr/local/bin/argocd \
    "https://github.com/argoproj/argo-cd/releases/download/v3.5.6/argocd-linux-${ARCH}" && \
    chmod +x /usr/local/bin/argocd

# ClickHouse client — downloaded directly from ClickHouse GitHub releases
# (clickhouse-common-static provides the standalone multicall binary without
# pulling from Docker Hub). Multi-arch: supports amd64 and arm64.
RUN ARCH=$([ "$(uname -m)" = "x86_64" ] && echo "amd64" || echo "arm64") && \
    CK_VERSION="24.8.10.5" && \
    curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 5 \
    -o /tmp/clickhouse.tgz \
    "https://github.com/ClickHouse/ClickHouse/releases/download/v${CK_VERSION}-lts/clickhouse-common-static-${CK_VERSION}-${ARCH}.tgz" && \
    tar -xzf /tmp/clickhouse.tgz --strip-components=3 -C /usr/local/bin "clickhouse-common-static-${CK_VERSION}/usr/bin/clickhouse" && \
    chmod +x /usr/local/bin/clickhouse && \
    rm -f /tmp/clickhouse.tgz

# mssql-tools (sqlcmd), built in the go-builder stage above
COPY --from=go-builder /go/bin/modern /usr/local/bin/sqlcmd

ENTRYPOINT ["bash"]
