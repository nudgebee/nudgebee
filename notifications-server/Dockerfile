# notifications-server on Red Hat UBI 9 for the OpenShift / Red Hat container certification (#40411).
#
# Built straight on ubi9/python-312-minimal with uv, with no shared Python base image: the
# service needs only Python 3.12 and prebuilt wheels, and the locked dependencies come
# from uv.lock. rag-server and ml-k8s-server were moved the same way.
#
# Build with the repo root as a named context so the licence can be copied in:
#   docker build --build-context repo=<repo root> .
FROM registry.access.redhat.com/ubi9/python-312-minimal AS builder

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    UV_PROJECT_ENVIRONMENT=/opt/app-root \
    UV_LINK_MODE=copy \
    UV_CACHE_DIR=/tmp/uv-cache

USER 0
# Locked deps without an aarch64 wheel are built from source on arm64 and the minimal image has
# no compiler. The builder stage is discarded, so this never ships.
RUN microdnf -y install gcc python3.12-devel \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum
# No `--upgrade pip`: the final stage uninstalls the image's pip, and a second pip layered
# over the base's would leave the older one's files behind.
RUN pip install --no-cache-dir uv

WORKDIR /usr/src/app
COPY uv.lock pyproject.toml ./

# Install the runtime dependencies exactly as pinned in uv.lock into the image's own
# /opt/app-root venv. --locked fails the build when uv.lock is out of date with
# pyproject.toml instead of re-resolving; --inexact keeps the venv's own packages (pip,
# removed in the final stage); the project itself is not installed. UV_CACHE_DIR is pinned
# to the cache mount so the cache is not copied into the final image.
RUN --mount=type=cache,target=/tmp/uv-cache \
    uv sync --locked --inexact --no-dev --no-install-project

FROM registry.access.redhat.com/ubi9/python-312-minimal AS production
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-notifications-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee notifications server" \
      description="Delivers alerts and notifications for the Nudgebee platform."

USER 0
# Bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key so the registry cache
# can't serve a stale package layer (same convention as api-server/services). A full
# upgrade rather than --security: Red Hat publishes some fixed RPMs (brotli, libX11,
# python3-urllib3) before attaching an advisory to them, and --security skips those.
# graphviz provides the `dot` CLI the python `graphviz` package shells out to.
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh \
    && microdnf -y install --setopt=install_weak_deps=0 --nodocs graphviz \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

COPY --from=repo LICENSE /licenses/LICENSE
COPY --from=builder /opt/app-root /opt/app-root

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONPATH=/usr/src/app \
    OTEL_SERVICE_NAME=notifications_server

WORKDIR /usr/src/app
COPY notifications_server notifications_server

# pip and uv are build tools and not needed at runtime; pip also vendors copies of urllib3,
# msgpack and setuptools that scanners flag. Run as root so the removal can delete the files
# the builder installed. Group 0 + g=u so the image also runs under an arbitrary UID
# (OpenShift restricted SCC).
RUN pip uninstall -y pip uv \
    && chgrp -R 0 /usr/src/app && chmod -R g=u /usr/src/app

USER 1001
EXPOSE 8080

# Command to run the application
CMD ["uvicorn", "notifications_server.server:app", "--host", "0.0.0.0", "--port", "8080", "--proxy-headers"]
