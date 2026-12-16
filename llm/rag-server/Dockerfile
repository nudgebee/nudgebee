# rag-server on Red Hat UBI 9 for the OpenShift / Red Hat container certification (#40411).
#
# Built straight on ubi9/python-312-minimal with uv, with no conda and no shared ML base image:
# rag-server needs only Python (3.12 is inside its >=3.11,<=3.13 range) and prebuilt
# manylinux wheels (torch comes from the CPU index pinned in uv.lock), so the conda env of
# nudgebee-ml-base:wolfi is not required. ml-k8s-server still uses that base and is not
# changed here.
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

WORKDIR /app
COPY uv.lock pyproject.toml ./

# Install the locked dependencies into the image's own /opt/app-root venv. --frozen trusts
# the committed uv.lock (no re-resolve); --no-install-project skips the local package
# itself (the source is copied in the final stage). UV_CACHE_DIR is pinned to the cache
# mount because HOME is /opt/app-root/src here: the default cache would land under it and
# be copied into the final image (1.9 GB).
RUN --mount=type=cache,target=/tmp/uv-cache \
    set -e; \
    for i in 1 2 3; do \
        if uv sync --frozen --no-install-project --no-dev; then exit 0; fi; \
        echo "uv sync attempt $i failed, retrying in $((i*5))s"; sleep $((i*5)); \
    done; exit 1

# filelock ships an SBOM that lists no components, and Red Hat's image scanner rejects the
# whole image because of it. Removed here, not in the final stage, so no layer contains it.
RUN rm -f /opt/app-root/lib/python3.*/site-packages/filelock-*.dist-info/sboms/filelock.cdx.json

FROM registry.access.redhat.com/ubi9/python-312-minimal AS production
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-rag-server" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee RAG server" \
      description="Retrieval-augmented generation server for the Nudgebee platform."

USER 0
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) re-runs the microdnf upgrade so the
# layer picks up current security patches instead of a stale cached one. Bump it together
# with the epoch in the other images. A full upgrade, not a security-only one: microdnf has
# no --security flag, and Red Hat publishes some fixed RPMs before attaching an advisory.
# libgomp: OpenMP runtime the numpy/torch/onnxruntime wheels dlopen. file-libs: libmagic,
# which `unstructured` loads through python-magic for file-type detection.
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh \
    && microdnf -y install --setopt=install_weak_deps=0 --nodocs libgomp file-libs \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

COPY --from=repo LICENSE /licenses/LICENSE
COPY --from=builder /opt/app-root /opt/app-root

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONPATH=/app \
    UVICORN_WORKERS=1 \
    RAGSERVER_PORT=9999

WORKDIR /app
COPY . /app
# pip and uv are build tools and not needed at runtime; pip also vendors copies of urllib3
# and msgpack that scanners flag. Qdrant persistent path: group 0 + g=u so the image also
# runs under an arbitrary UID (OpenShift restricted SCC); /opt/app-root and the HOME cache
# dir are already 1001:0 g+w.
RUN pip uninstall -y pip uv \
    && chmod +x /app/entrypoint.sh \
    && mkdir -p /nudgebee/rag-server/db \
    && chgrp -R 0 /app /nudgebee && chmod -R g=u /app /nudgebee

USER 1001
EXPOSE 9999

ENTRYPOINT ["/app/entrypoint.sh"]
CMD ["web"]
