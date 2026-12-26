# kube-bench on Red Hat UBI 9, pulled by the on-demand kube_bench_scan
# job. Pinned in api-server/services/scan_orchestrator/images.go
# (KUBE_BENCH_IMAGE).
#
# Bump OS_PKG_EPOCH (ISO week) to pull the current Red Hat patches; the weekly
# workflow run passes the current week.
#
# v0.16.0 is the newest release, and both Go binaries in it lag the fixes, so
# build the same sources on a patched toolchain with patched x/net and x/text.
# kube-bench only runs `kubectl version`; kubectl is rebuilt the same way from the
# newest 1.36 patch release.

# Stage 1: rebuild kube-bench.
FROM ghcr.io/nudgebee/golang:1.26.12 AS kube-bench
ENV GOTOOLCHAIN=local CGO_ENABLED=0
ARG KUBE_BENCH_VERSION=v0.16.0
RUN git clone --depth 1 --branch "${KUBE_BENCH_VERSION}" \
        https://github.com/aquasecurity/kube-bench /src
WORKDIR /src
RUN go get golang.org/x/net@v0.64.0 golang.org/x/text@v0.44.0 && go mod tidy
RUN go build -trimpath \
    -ldflags "-X github.com/aquasecurity/kube-bench/cmd.KubeBenchVersion=${KUBE_BENCH_VERSION}" \
    -o /kube-bench .

# Stage 2: rebuild kubectl.
FROM ghcr.io/nudgebee/golang:1.26.12 AS kubectl
ENV GOTOOLCHAIN=local CGO_ENABLED=0
ARG KUBECTL_VERSION=v1.36.6
RUN git clone --depth 1 --branch "${KUBECTL_VERSION}" \
        https://github.com/kubernetes/kubernetes /src
WORKDIR /src
RUN rm -rf vendor \
    && go work edit \
        -replace golang.org/x/net=golang.org/x/net@v0.64.0 \
        -replace golang.org/x/text=golang.org/x/text@v0.44.0 \
    && go work sync
RUN go build -trimpath \
    -ldflags "-s -w -X k8s.io/client-go/pkg/version.gitVersion=${KUBECTL_VERSION} -X k8s.io/component-base/version.gitVersion=${KUBECTL_VERSION}" \
    -o /kubectl ./cmd/kubectl

# Stage 3: Red Hat UBI 9, so one image serves every platform. Same packages as
# upstream's own Dockerfile.ubi, plus gzip: the scan Job compresses its report.
ARG OS_PKG_EPOCH=2026-W52
FROM registry.access.redhat.com/ubi9/ubi-minimal

ARG OS_PKG_EPOCH
ARG KUBE_BENCH_VERSION=v0.16.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-kube-bench" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${KUBE_BENCH_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="kube-bench for Nudgebee CIS node checks" \
      description="Runs the CIS Kubernetes Benchmark node checks for the Nudgebee kube_bench_scan Job."

RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf update -y \
    && microdnf install -y --nodocs --setopt=install_weak_deps=0 \
        findutils gzip jq openssl procps-ng \
    && microdnf clean all

WORKDIR /opt/kube-bench/
ENV PATH=$PATH:/usr/local/mount-from-host/bin:/go/bin
COPY --from=kube-bench /src/LICENSE /licenses/LICENSE.kube-bench
COPY --from=kubectl /src/LICENSE /licenses/LICENSE.kubernetes
# The repo LICENSE comes in through the `repo` named context:
#   docker buildx build --build-context repo=<repo root> .
COPY --from=repo LICENSE /licenses/LICENSE
COPY --from=kube-bench /kube-bench /usr/local/bin/kube-bench
COPY --from=kubectl /kubectl /usr/bin/kubectl
COPY --from=kube-bench /src/entrypoint.sh ./
COPY --from=kube-bench /src/cfg/ cfg/
COPY --from=kube-bench --chmod=0755 /src/helper_scripts/check_files_owner_in_dir.sh /go/bin/
# Root on purpose: the checks read node files that only root can open, and the agent
# gives the Job DAC_OVERRIDE, which only a root process receives.
ENTRYPOINT ["./entrypoint.sh"]
CMD ["install"]
