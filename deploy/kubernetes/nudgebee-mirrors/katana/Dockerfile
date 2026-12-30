# Katana, the crawler the App Security Scan task agent's scan Job runs before
# nuclei (nudgebee-library, bees/app_scan). The Job copies the binary out of
# this image with an init container, so the scan downloads nothing.
#
# Built from the release tag on our Go builder. Headless crawling is not used,
# so there is no browser in the image.
#
# To bump: change KATANA_VERSION, then the tag in infra-mirrors-image.yaml and
# the image in the pack.

FROM ghcr.io/nudgebee/golang:1.27.5-alpine AS katana
ENV GOTOOLCHAIN=local CGO_ENABLED=0
ARG KATANA_VERSION=v1.9.0
RUN apk add --no-cache git \
    && git clone --depth 1 --branch "${KATANA_VERSION}" \
        https://github.com/projectdiscovery/katana /src
WORKDIR /src
RUN go build -trimpath -ldflags "-s -w" -o /katana ./cmd/katana

FROM ghcr.io/nudgebee/busybox:1.37.0
COPY --from=katana /katana /usr/local/bin/katana
ENV HOME=/tmp
USER 65532:65532
RUN katana -version
