FROM registry.access.redhat.com/ubi9/ubi-minimal:9.8
ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-services-sidecar" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee services sidecar" \
      description="Sidecar container that runs alongside the Nudgebee services API server."
# curl (in the base as curl-minimal) fetches pprof profiles, bc and gawk do the
# floating point math, openssh-clients provides the ssh/scp monitor.sh uses to ship
# profiles to the VM.
# OS-package cache-bust: bumping OS_PKG_EPOCH (ISO week) changes this layer's
# cache key so BuildKit re-runs the install and pulls current security patches
# instead of a stale cached layer. Committed (not a build-arg) so each refresh is
# a reviewable, revertable diff; bump when the Trivy scan flags a stale package.
ARG OS_PKG_EPOCH=2026-W51
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh --nodocs \
    && microdnf -y install --nodocs --setopt=install_weak_deps=0 bc gawk openssh-clients \
    && microdnf clean all

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

# ssh refuses to run for a UID with no passwd entry, and OpenShift assigns a random
# one, so the entrypoint adds an entry for it at start.
COPY --from=repo deploy/containers/ubi/nb-uid-entrypoint.sh /usr/local/bin/nb-uid-entrypoint.sh

# Copy the monitoring script into the container
COPY monitor.sh /monitor.sh
# COPY --from creates files root-owned; /etc/passwd must stay group-0 writable for
# the entrypoint.
RUN chmod 755 /monitor.sh /usr/local/bin/nb-uid-entrypoint.sh \
    && mkdir -p /opt/nb-home && chgrp 0 /opt/nb-home && chmod g=u /opt/nb-home \
    && chgrp 0 /etc/passwd && chmod g=u /etc/passwd

# Run as non-root (numeric, group 0). HOME is the group-0 writable dir above; without it
# a UID with no passwd entry gets HOME=/ and the entrypoint records / as its home.
ENV HOME=/opt/nb-home
WORKDIR /opt/nb-home
USER 1001

ENTRYPOINT ["/usr/local/bin/nb-uid-entrypoint.sh"]
# The command to run when the container starts
CMD ["/monitor.sh"]
