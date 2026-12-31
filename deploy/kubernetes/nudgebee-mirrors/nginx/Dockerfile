# The UI pod's nginx sidecar (app.nginx.image): Red Hat's own nginx image with our labels
# and license, one image for plain Kubernetes and OpenShift.
#
# Not a plain copy, because Red Hat certifies an image under the address it is pulled
# from, and refuses one that carries Red Hat's name in its labels or has no /licenses.
# It also has curl, which the `helm test` pods need.
#
# A new base tag needs a new tag in infra-mirrors-image.yaml, and a new certification.
FROM registry.access.redhat.com/ubi9/nginx-126:1-1797510611
ARG OS_PKG_EPOCH=2026-W53
ARG IMAGE_RELEASE=2
LABEL name="nudgebee-nginx" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="1.26" \
      release="${IMAGE_RELEASE}" \
      summary="nginx web server and reverse proxy" \
      description="nginx, the Nudgebee UI's reverse proxy, from Red Hat's nginx image on Red Hat UBI 9."

USER 0
# Updates released after Red Hat built the base image. Not `--security`: UBI's repos carry
# no advisory data, so dnf would find nothing to do.
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf upgrade -y --setopt=install_weak_deps=false --nodocs \
 && dnf clean all && rm -rf /var/cache/dnf /var/log/dnf* /var/log/hawkey.log \
 && mkdir -p /licenses && cp -r /usr/share/licenses/nginx-core /licenses/nginx
# Red Hat certification (HasLicense). The repo LICENSE comes in through the `repo`
# named context:  docker buildx build --build-context repo=<repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

# Red Hat's uid. Numeric, so runAsNonRoot can be verified.
USER 1001
