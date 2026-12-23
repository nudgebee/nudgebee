# The umbrella chart's PostgreSQL (templates/postgresql/, postgresql.image) on Red Hat
# UBI 9: one image for plain Kubernetes and OpenShift, pullable without a registry
# login (Red Hat's own rhel9/postgresql-16 needs one, and UBI ships no PostgreSQL 16
# server). The packages are the PostgreSQL project's own, for Enterprise Linux 9.
#
# Existing databases were created on Debian, whose glibc 2.41 disagrees with UBI's 2.34
# on the upper/lower case and class of some characters. An index built under one and
# read under the other can miss rows, and rebuilding takes hours on a large database.
# So en_US.utf8 is compiled here from Debian's locale source, and the build fails unless
# it behaves exactly like Debian's. PG_LOCALE_RULES tells the chart which rules these
# are, because PostgreSQL itself only records UBI's glibc version.
#
# There is no entrypoint script: the chart's StatefulSet does what the official
# image's does (image.flavor=ubi).

# Exact version: the build fails if the repo drops it, instead of publishing another
# PostgreSQL under this tag.
ARG POSTGRES_VERSION=16.16

FROM registry.access.redhat.com/ubi9 AS locale-tools
RUN dnf install -y --setopt=install_weak_deps=false --nodocs gcc glibc-devel
COPY locale-rules.c /
RUN gcc -O2 -Wall -Werror -o /locale-rules /locale-rules.c

# The image existing databases run on: the source of the locale, and the reference.
FROM docker.io/library/postgres:16.15-trixie@sha256:f9a7b9ebf6f56201f949db745e47bc423c0f0f8294bafe991cc10bf74b029657 AS debian
COPY --from=locale-tools /locale-rules /
RUN test "$(getconf GNU_LIBC_VERSION)" = "glibc 2.41" && /locale-rules > /locale-rules.txt

# ubi-micro has no package manager, so packages are installed into /rootfs and copied.
FROM registry.access.redhat.com/ubi9 AS rootfs-builder
ARG POSTGRES_VERSION
ARG OS_PKG_EPOCH=2026-W52
COPY pgdg16.repo /etc/yum.repos.d/
ADD --checksum=sha256:a70c9527426017d00fa4e6f9d2941d515357a27a7be82e155248ece53bbe5453 \
    https://download.postgresql.org/pub/repos/yum/keys/PGDG-RPM-GPG-KEY-RHEL /etc/pki/rpm-gpg/
# arm64 packages are signed with a key of their own.
ADD --checksum=sha256:cc506fa92aa97e8e58f88551a2ec99a61d9d603f7f2c1ae0c06191f58c29979f \
    https://download.postgresql.org/pub/repos/yum/keys/PGDG-RPM-GPG-KEY-AARCH64-RHEL /etc/pki/rpm-gpg/
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
 && rpm --import /etc/pki/rpm-gpg/PGDG-RPM-GPG-KEY-RHEL /etc/pki/rpm-gpg/PGDG-RPM-GPG-KEY-AARCH64-RHEL \
 && dnf install -y --installroot /rootfs --releasever 9 --setopt=install_weak_deps=false \
      --setopt=reposdir=/etc/yum.repos.d --nodocs \
      bash coreutils-single grep sed gzip glibc-common glibc-langpack-en nss_wrapper-libs \
      findutils gawk hostname less procps-ng tar which \
      "postgresql16-server-${POSTGRES_VERSION}" "postgresql16-contrib-${POSTGRES_VERSION}" \
 && dnf --installroot /rootfs clean all && rm -rf /rootfs/var/cache/* /rootfs/var/log/* \
 && for b in /rootfs/usr/pgsql-16/bin/*; do ln -sf "../pgsql-16/bin/${b##*/}" "/rootfs/usr/bin/${b##*/}"; done

# The packages want systemd, Perl and Python to run as a system service and for contrib's
# Perl/Python helper extensions, which need languages this image does not have (nor did
# the Debian one). Every remaining program and library must still load, and the tools
# people and Nudgebee's AI agents run through `kubectl exec` must be there: they are why
# procps-ng, tar (kubectl cp), less (psql's pager) and the rest are installed above.
RUN rm -f /rootfs/usr/pgsql-16/lib/*plperl* /rootfs/usr/pgsql-16/lib/*plpython* \
      /rootfs/usr/pgsql-16/share/extension/*plperl* /rootfs/usr/pgsql-16/share/extension/*plpython* \
 && rpm --root /rootfs -qa --qf '%{NAME}\n' \
      | grep -E '^(perl|python3|dbus|cracklib)(-|$)|^(systemd|systemd-pam|systemd-rpm-macros|util-linux|util-linux-core|shadow-utils|groff-base|kmod-libs|libpwquality|libutempter|libfdisk|libsemanage|expat)$' \
      | xargs rpm --root /rootfs --erase --nodeps --noscripts \
 && ldconfig -r /rootfs \
 && chroot /rootfs find /usr/bin /usr/sbin /usr/lib64 /usr/pgsql-16 -type f \( -perm -u+x -o -name '*.so*' \) -print0 > /tmp/files \
 && chroot /rootfs xargs -0 -n1 ldd < /tmp/files > /tmp/ldd.txt 2>/dev/null || true
RUN test -s /tmp/ldd.txt && ! grep 'not found' /tmp/ldd.txt \
 && for c in psql pg_dump pg_dumpall pg_restore pg_isready ps top free df du find xargs awk sed grep tar gzip less which hostname getent openssl date stat; do \
      chroot /rootfs sh -c "command -v $c" >/dev/null || { echo "missing: $c"; exit 1; }; done

# Only en_US.utf8 (and C) is kept, as in the Debian image: another locale would bring
# back UBI's rules. localedef exits 1 on warnings (2.34 does not know some of 2.41's
# transliteration, which PostgreSQL does not use); the comparison is the real check.
COPY --from=debian /usr/share/i18n /tmp/i18n
COPY --from=debian /locale-rules.txt /tmp/debian.txt
COPY --from=locale-tools /locale-rules /tmp/
RUN dnf install -y --setopt=install_weak_deps=false gzip diffutils \
 && find /rootfs/usr/lib/locale -mindepth 1 -maxdepth 1 ! -name C.utf8 -exec rm -rf {} + \
 && gunzip -kf /tmp/i18n/charmaps/UTF-8.gz \
 && { I18NPATH=/tmp/i18n localedef -c -i en_US -f UTF-8 /rootfs/usr/lib/locale/en_US.utf8 || [ $? -eq 1 ]; } \
 && LOCPATH=/rootfs/usr/lib/locale /tmp/locale-rules > /tmp/ubi.txt \
 && test -s /tmp/ubi.txt && cmp /tmp/debian.txt /tmp/ubi.txt

FROM registry.access.redhat.com/ubi9/ubi-micro
ARG POSTGRES_VERSION
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-postgres" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${POSTGRES_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="PostgreSQL database server" \
      description="PostgreSQL, the Nudgebee chart's database, from the PostgreSQL project's packages on Red Hat UBI 9."
COPY --from=rootfs-builder /rootfs/ /
# Red Hat certification (HasLicense). The repo LICENSE comes in through the `repo`
# named context:  docker buildx build --build-context repo=<repo root> .
COPY --from=repo LICENSE /licenses/LICENSE

ENV LANG=en_US.utf8 PAGER=less PG_LOCALE_RULES=2.41
# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 1001
EXPOSE 5432
CMD ["postgres", "--version"]
