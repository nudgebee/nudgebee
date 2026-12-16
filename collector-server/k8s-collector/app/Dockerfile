# k8s-collector on Red Hat UBI 9 for the OpenShift / Red Hat container certification (#40411).
#
# Built straight on ubi9/python-312-minimal, with no shared Python base image: the service needs
# only Python 3.12 and prebuilt wheels, installed from the committed poetry.lock so a
# build gets exactly what CI tested. rag-server and ml-k8s-server were moved the same way.
# The Alpine extras the old image added (libsodium-dev, cython, pgbadger) are not used by
# the code or needed by any locked dependency, so they are not carried over.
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
# A few locked deps (e.g. lz4) ship no aarch64 wheel and are built from source on arm64;
# the minimal image has no compiler. The builder stage is discarded, so this never ships.
RUN microdnf -y install gcc python3.12-devel \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

# Poetry lives in its own venv so it (and its dependencies) never end up in /opt/app-root,
# which is what the final stage copies. VIRTUAL_ENV points it at the app venv to install into.
RUN python -m venv /opt/poetry && /opt/poetry/bin/pip install "poetry>=2,<3"

WORKDIR /opt/pysetup
COPY poetry.lock pyproject.toml ./

# --no-root: the app source is copied in the final stage. Main group only; the dev group
# (black, mypy, pytest) stays out of the image. POETRY_CACHE_DIR is pinned to the cache
# mount so downloaded wheels are not baked into a layer.
RUN --mount=type=cache,target=/tmp/poetry-cache \
    set -e; \
    export VIRTUAL_ENV=/opt/app-root; \
    for i in 1 2 3; do \
        if /opt/poetry/bin/poetry install --no-root --only main; then exit 0; fi; \
        echo "poetry install attempt $i failed, retrying in $((i*5))s"; sleep $((i*5)); \
    done; exit 1

# filelock ships an SBOM that lists no components, and Red Hat's image scanner rejects the
# whole image because of it. Removed here, not in the final stage, so no layer contains it.
RUN rm -f /opt/app-root/lib/python3.*/site-packages/filelock-*.dist-info/sboms/filelock.cdx.json

FROM registry.access.redhat.com/ubi9/python-312-minimal AS production
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-k8s-collector" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee Kubernetes collector" \
      description="Receives and processes Kubernetes cluster data sent by Nudgebee agents."

USER 0
# Bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key so the registry cache
# can't serve a stale package layer (same convention as api-server/services). A full
# upgrade rather than --security: Red Hat publishes some fixed RPMs (brotli, libX11,
# python3-urllib3) before attaching an advisory to them, and --security skips those.
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

COPY --from=repo LICENSE /licenses/LICENSE
COPY --from=builder /opt/app-root /opt/app-root

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONPATH=/app

WORKDIR /app
# Copy application code
COPY . .

# pip is a build tool and not needed at runtime (dependencies are installed with poetry);
# it also vendors copies of urllib3, msgpack and setuptools that scanners flag. Run as root
# so the removal can delete the files the builder installed. Group 0 + g=u so the image also
# runs under an arbitrary UID (OpenShift restricted SCC).
RUN pip uninstall -y pip \
    && chgrp -R 0 /app && chmod -R g=u /app

USER 1001
EXPOSE 5000

# Launch app using gunicorn.
# Threaded workers: an agent upload that stalls mid-body holds one thread, not
# the whole process. A worker still accepts connections when its threads are all
# busy, so /health is safe while fewer than 4 stalls sit on any one worker. With
# plain sync workers two stalled uploads (the agent gives up after 60s) left
# nothing to answer /health, and the liveness probe restarted the pod. A
# buffering proxy would also fix it, but not every install has one in front of
# the collector. 4 threads, not more: each thread can be decoding a large upload
# at once, and 8 tripled peak worker memory in a local load test (16 concurrent
# ~8MB discovery bodies: sync 169MiB, 4 threads 235MiB, 8 threads 623MiB).
# graceful-timeout stays under the pod's 30s terminationGracePeriodSeconds so
# shutdown finishes before the kubelet's SIGKILL.
CMD ["gunicorn", "--workers=2", "--worker-class=gthread", "--threads=4", "--bind=0.0.0.0:5000", "--timeout=300", "--graceful-timeout=25", "app:app"]
