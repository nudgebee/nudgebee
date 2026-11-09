# Init-container image for the Helm charts' "wait for PostgreSQL" step (#40411).
# The charts run `sh -c 'until pg_isready ...; do sleep 2; done'`, with sed
# splitting host and user out of the database URL. That is all this image has to
# provide, so it carries the PostgreSQL client tools and nothing else. It replaces
# ghcr.io/nudgebee/postgres:*-alpine-*, an Alpine build of the full server image.
#
# Build (the repo root LICENSE comes in through the `repo` named context):
#   docker buildx build --build-context repo=<repo root> deploy/containers/postgres-client
FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-postgres-client" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="PostgreSQL client tools for Nudgebee init containers" \
      description="pg_isready and sed, used by the Nudgebee Helm charts to wait for PostgreSQL before a service starts."

# postgresql provides pg_isready. libpq speaks the same protocol across major
# versions, so the client stream in the UBI repos checks a PostgreSQL 16 server
# fine. sed (also used by the charts' command) already ships in ubi-minimal.
# OS-package cache-bust: bump OS_PKG_EPOCH (ISO week) so BuildKit re-runs the
# upgrade and pulls current security patches instead of serving a stale cached
# layer. Committed, not a build-arg, so each refresh is a reviewable diff.
ARG OS_PKG_EPOCH=2026-W46
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" && \
    microdnf -y upgrade --refresh --nodocs && \
    microdnf -y install --nodocs --setopt=install_weak_deps=0 postgresql && \
    microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
COPY --from=repo LICENSE /licenses/LICENSE

# Numeric non-root user so runAsNonRoot is verifiable without a passwd entry.
# Nothing here writes to disk. The charts always pass the user in the database
# URL or with -U, so libpq never needs a passwd entry for an arbitrary OpenShift UID.
USER 1001

CMD ["pg_isready"]
