# Nuclei with its templates baked in, for the App Security Scan task agent's scan
# Job (nudgebee-library, bees/app_scan). The scan pulls nothing at run time, and
# its checks change only when this file is bumped.
#
# The binary is built from the release tag on our Go builder; the templates are
# the nuclei-templates release archive, checked against its sha256. The image
# sets NUCLEI_TEMPLATES_DIR, and the scan runs nuclei with -duc, so nuclei never
# tries to install or update templates.
#
# To bump: change NUCLEI_VERSION, or TEMPLATES_VERSION and TEMPLATES_SHA256
# (sha256 of https://github.com/projectdiscovery/nuclei-templates/archive/refs/tags/v<version>.tar.gz),
# then the tag in infra-mirrors-image.yaml and the image in the pack.

# Stage 1: build nuclei.
FROM ghcr.io/nudgebee/golang:1.26.12-alpine AS nuclei
ENV GOTOOLCHAIN=local CGO_ENABLED=0
ARG NUCLEI_VERSION=v3.11.1
RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${NUCLEI_VERSION}" \
        https://github.com/projectdiscovery/nuclei /src
WORKDIR /src
RUN go build -trimpath -ldflags "-s -w" -o /nuclei ./cmd/nuclei

# Stage 2: the templates.
FROM ghcr.io/nudgebee/alpine:3.23 AS templates
ARG TEMPLATES_VERSION=10.5.5
ARG TEMPLATES_SHA256=8c822cc932e5d61bc43ebd5802347c027ed47260067d55671d8c32e5e8c069fa
RUN wget -q -O /t.tgz "https://github.com/projectdiscovery/nuclei-templates/archive/refs/tags/v${TEMPLATES_VERSION}.tar.gz" \
    && echo "${TEMPLATES_SHA256}  /t.tgz" | sha256sum -c - \
    && mkdir /nuclei-templates \
    && tar xzf /t.tgz -C /nuclei-templates --strip-components=1 \
    && rm -rf /nuclei-templates/.github /t.tgz

ARG OS_PKG_EPOCH=2026-W53
FROM ghcr.io/nudgebee/alpine:3.23

ARG OS_PKG_EPOCH

RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && apk upgrade --no-cache
COPY --from=nuclei /nuclei /usr/local/bin/nuclei
COPY --from=templates /nuclei-templates /opt/nuclei-templates
ENV NUCLEI_TEMPLATES_DIR=/opt/nuclei-templates HOME=/tmp
USER 65532:65532

# Fails the build when nuclei cannot load the baked templates offline.
RUN nuclei -duc -silent -tl -t /opt/nuclei-templates/http/exposed-panels/ > /tmp/tl \
    && [ "$(wc -l < /tmp/tl)" -gt 500 ] \
    && rm -rf /tmp/tl /tmp/.config
