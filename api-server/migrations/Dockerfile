# Migration Job image — Atlas Community edition (Apache 2.0, ariga/atlas)
# replaces golang-migrate as the sole engine. Atlas tracks per-file revisions
# in nudgebee.atlas_schema_revisions and applies out-of-order arrivals
# natively (--exec-order non-linear in atlas.hcl), eliminating the
# silent-skip / phantom-version / CONCURRENTLY-in-tx incident classes that
# golang-migrate's single-row tracker kept producing (Fixes #33007). The
# golang-migrate binary and its multi-stage builder are no longer needed and
# have been removed.

# Atlas Community (Apache 2.0, ariga/atlas) compiled from a pinned commit, not the
# release binary: that binary carries the Go toolchain and module versions frozen
# at release time, so its CVEs stay until upstream cuts a new release. Only the
# modules a scan flags are bumped, each to an explicit version, so every build is
# reproducible and every bump shows up in a diff. When a new Atlas release ships
# them, drop the go get. x/net@v0.64.0 requires x/text@v0.44.0.
# CGO is off because only SQLite needs it; we only talk to Postgres.
FROM --platform=$BUILDPLATFORM ghcr.io/nudgebee/golang:1.27.5-alpine AS atlas-build
ARG TARGETOS
ARG TARGETARCH
ARG ATLAS_VERSION=v1.3.0
ARG ATLAS_COMMIT=9a6bc601212130aaaefcbc8dd36c710baf9716ff
RUN apk add --no-cache git && \
    git init -q /src && cd /src && \
    git remote add origin https://github.com/ariga/atlas && \
    git fetch -q --depth 1 origin "${ATLAS_COMMIT}" && git checkout -q FETCH_HEAD && \
    cd cmd/atlas && \
    go get \
        golang.org/x/net@v0.64.0 \
        golang.org/x/text@v0.44.0 \
        go.opentelemetry.io/otel/sdk@v1.47.0 \
        go.opentelemetry.io/otel/trace@v1.47.0 \
        google.golang.org/grpc@v1.83.2 && \
    go mod tidy && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath \
        -ldflags "-s -w -X ariga.io/atlas/cmd/atlas/internal/cmdapi.version=${ATLAS_VERSION}" \
        -o /out/atlas .

# Runtime on Red Hat UBI 9 minimal (Red Hat container certification, #40411). The
# runtime only needs psql + bash + curl + python3, all in the UBI repos; the atlas
# binary built above is static.
FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-migrations" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee database migrations" \
      description="Runs Atlas-based database schema migrations for the Nudgebee platform."

ENV TZ=Etc/UTC

# postgresql provides psql, used by run-migrations.sh to
#   * pre-create the nudgebee schema (Atlas does not auto-create the schema
#     its revisions table lives in)
#   * detect cutover state (legacy nudgebee.schema_migrations vs new
#     nudgebee.atlas_schema_revisions) before handing off to atlas
# bash runs the script; curl (curl-minimal in the base) does the services-server /
# RabbitMQ health probes; ca-certificates/tzdata cover TLS + timezone; gawk is the
# awk run-migrations.sh calls. The atlas binary is static, so it needs nothing from the base.
# python3 runs detect_migration_gap.py, the pre-cutover check that blocks
# `atlas migrate set` from stamping a silently-skipped migration as applied.
# Stdlib only -- no pip, no venv, no requirements file.
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's
# cache key so BuildKit re-runs the upgrade and pulls current security patches --
# a registry cache otherwise serves a stale package layer forever.
# Committed (not a build-arg) so each refresh is a reviewable, revertable diff.
ARG OS_PKG_EPOCH=2026-W51
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" && \
    microdnf -y upgrade --refresh --nodocs && \
    microdnf -y install --nodocs --setopt=install_weak_deps=0 bash postgresql python3 ca-certificates tzdata gawk sed && \
    microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

RUN mkdir -p /hasura-migrations

COPY ./ /hasura-migrations

WORKDIR /hasura-migrations

# ATLAS_NO_UPDATE_NOTIFIER suppresses the default daily HTTP update check so the
# migration Job has no implicit egress requirement on release.ariga.io (relevant
# for air-gapped / NetworkPolicy environments).
ENV ATLAS_NO_UPDATE_NOTIFIER=1
COPY --from=atlas-build /out/atlas /usr/local/bin/atlas
RUN atlas version

# Run the Job as a non-root user. run-migrations.sh only reads the world-
# readable migration files under /hasura-migrations and talks to Postgres /
# RabbitMQ over the network -- it writes nothing to disk -- so no root is
# needed. A numeric uid keeps runAsNonRoot verifiable without a passwd entry; USER
# lands AFTER the atlas install so we still have root to write
# /usr/local/bin/atlas (chmod +x above, readable by all users at runtime).
USER 1000

CMD ["/bin/bash", "./run-migrations.sh"]
