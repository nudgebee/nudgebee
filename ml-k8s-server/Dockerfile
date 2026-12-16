# ml-k8s-server on Red Hat UBI 9 for the OpenShift / Red Hat container certification (#40411).
#
# Built straight on ubi9/python-312-minimal, with no conda and no shared ML base image: the
# service needs only Python (3.12 is inside its >=3.11,<3.13 range) and prebuilt
# manylinux wheels (tensorflow, numpy, scikit-learn, spacy). Dependencies come from the
# committed poetry.lock, so a build installs exactly what CI tested instead of
# re-resolving latest on every build. rag-server was moved the same way.
#
# Build with the repo root as a named context so the licence can be copied in:
#   docker build --build-context repo=<repo root> .
FROM registry.access.redhat.com/ubi9/python-312-minimal AS builder

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    POETRY_NO_INTERACTION=1 \
    POETRY_VIRTUALENVS_CREATE=false \
    POETRY_CACHE_DIR=/tmp/poetry-cache

USER 0
# Locked deps without an aarch64 wheel are built from source on arm64 and the minimal image has
# no compiler. The builder stage is discarded, so this never ships.
RUN microdnf -y install gcc python3.12-devel \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum
# Poetry lives in its own venv so it (and its dependencies) never end up in /opt/app-root,
# which is what the final stage copies. VIRTUAL_ENV points it at the app venv to install into.
RUN python -m venv /opt/poetry && /opt/poetry/bin/pip install "poetry>=2,<3"

WORKDIR /app
COPY poetry.lock pyproject.toml ./

# --no-root: the app source is copied in the final stage. Groups: main runtime deps plus
# `extras` (pulp); the dev group (black, mypy, pytest) stays out of the image. POETRY_CACHE_DIR
# is pinned to the cache mount so downloaded wheels are not baked into a layer.
RUN --mount=type=cache,target=/tmp/poetry-cache \
    set -e; \
    export VIRTUAL_ENV=/opt/app-root; \
    for i in 1 2 3; do \
        if /opt/poetry/bin/poetry install --no-root --only main,extras; then exit 0; fi; \
        echo "poetry install attempt $i failed, retrying in $((i*5))s"; sleep $((i*5)); \
    done; exit 1

# filelock ships an SBOM that lists no components, and Red Hat's image scanner rejects the
# whole image because of it. Removed here, not in the final stage, so no layer contains it.
RUN rm -f /opt/app-root/lib/python3.*/site-packages/filelock-*.dist-info/sboms/filelock.cdx.json

FROM registry.access.redhat.com/ubi9/python-312-minimal AS production
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-ml-k8s-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee ML Kubernetes server" \
      description="Machine learning server for Kubernetes analytics in the Nudgebee platform."

USER 0
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) re-runs the microdnf upgrade so the
# layer picks up current security patches instead of a stale cached one. Bump it together
# with the epoch in the other images. A full upgrade rather than --security: Red Hat
# publishes some fixed RPMs (brotli, python3-urllib3) before attaching an advisory to them,
# and --security skips those, leaving fixable HIGHs in the image.
ARG OS_PKG_EPOCH=2026-W51
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

COPY --from=repo LICENSE /licenses/LICENSE
COPY --from=builder /opt/app-root /opt/app-root

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    GUNICORN_WORKERS=2

WORKDIR /app
# Copy only the application code
COPY server ./server

# pip is a build tool and not needed at runtime; it also vendors copies of urllib3, msgpack
# and setuptools that scanners flag. Group 0 + g=u so the image also runs under an arbitrary
# UID (OpenShift restricted SCC); the app writes only to the temp dir.
RUN pip uninstall -y pip \
    && chgrp -R 0 /app && chmod -R g=u /app

USER 1001
EXPOSE 9999
EXPOSE 8081

# Use sh -c to allow environment variable expansion in exec form
# The :8081 gunicorn also runs the queue consumer (server/worker.py). Keep it at --workers 1:
# each worker would be another consumer, and another scan in memory at once. Its --timeout
# matches :9999 because a scan holding the GIL delays the worker's heartbeat.
CMD ["sh", "-c", "gunicorn --workers ${GUNICORN_WORKERS} --timeout=900 --bind=0.0.0.0:9999 server.app:app & gunicorn --workers 1 --timeout=900 --bind=0.0.0.0:8081 server.worker:health_app & wait"]
