# The umbrella chart's Redis (templates/redis/, redis.image) on Red Hat UBI 9: one
# image for plain Kubernetes and OpenShift, pullable without a registry login (Red
# Hat's own rhel9/redis-7 needs one).
#
# Redis is Red Hat's own RPM from the public UBI AppStream repo, so its security fixes
# are Red Hat's backports and the weekly rebuild picks them up. Same Redis version as
# the Alpine image it replaces, so data files are readable in both directions.
#
# Unlike the official Docker image, Red Hat's build keeps protected mode on: a Redis
# with no password refuses other hosts unless `protected-mode no` is set. The default
# command and the chart's redis.conf both set it.

# Exact version: if UBI stops shipping it the build fails, instead of publishing
# another Redis under this tag.
ARG REDIS_VERSION=7.2.17

# ubi-micro has no package manager, so packages are installed into /rootfs and copied.
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
ARG REDIS_VERSION
ARG OS_PKG_EPOCH=2026-W52
# openssl-libs/systemd-libs/libgcc: what redis-server links against. bash,
# coreutils-single and grep: the llm-gateway chart's redis-check init container is a
# shell script around redis-cli.
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=install_weak_deps=false --nodocs \
      bash coreutils-single grep libgcc openssl-libs systemd-libs \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/*
# The redis RPM without its dependencies: they are systemd, logrotate and PAM, for
# running it as a system service. It stays in the rpm database, so scanners see it.
RUN dnf module enable -y redis:7 \
 && dnf install -y 'dnf-command(download)' \
 && dnf download --destdir /tmp/rpm --arch "$(uname -m)" "redis-${REDIS_VERSION}" \
 && rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-redhat-release \
 && rpmkeys --checksig /tmp/rpm/redis-*.rpm \
 && rpm --root /rootfs --install --nodeps --noscripts --excludedocs /tmp/rpm/redis-*.rpm
# Group 0 and group-writable, so an arbitrary OpenShift uid (always gid 0) can write.
RUN mkdir -p /rootfs/data && chown 1001:0 /rootfs/data && chmod 0775 /rootfs/data

FROM registry.access.redhat.com/ubi9/ubi-micro
ARG REDIS_VERSION
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-redis" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${REDIS_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Redis in-memory data store" \
      description="Redis, the Nudgebee chart's cache, from Red Hat's RPM on Red Hat UBI 9."
COPY --from=rootfs-builder /rootfs/ /
# Red Hat certification (HasLicense). The repo LICENSE comes in through the `repo`
# named context:  docker buildx build --build-context repo=<repo root> .
COPY --from=rootfs-builder /rootfs/usr/share/licenses/redis/ /licenses/redis/
COPY --from=repo LICENSE /licenses/LICENSE

WORKDIR /data
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 1001
EXPOSE 6379
CMD ["redis-server", "--protected-mode", "no"]
