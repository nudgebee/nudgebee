# NB AI Gateway image. Multi-stage: static Go binary → UBI minimal runtime.
# Depends on the published github.com/maximhq/bifrost/core module — a normal
# `go build`, no fork or replace.

FROM ghcr.io/nudgebee/golang:1.26.10 AS build
WORKDIR /app

COPY ./ ./

ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64}
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -o /app/llm-gateway ./cmd/gateway

# --- runtime ---
FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-llm-gateway" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee LLM gateway" \
      description="Gateway that routes and governs LLM requests for the Nudgebee platform."
# Bumping OS_PKG_EPOCH changes this layer's cache key so the registry cache
# can't serve a stale package layer (same convention as api-server/services).
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y update --nodocs --setopt=install_weak_deps=0 \
    && microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE
WORKDIR /app
COPY --from=build /app/llm-gateway /app/llm-gateway
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 10001
EXPOSE 8000
ENTRYPOINT ["/app/llm-gateway"]
