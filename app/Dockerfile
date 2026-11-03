# syntax=docker/dockerfile:1.7
# Frontend image on Red Hat UBI 9 Node.js (Red Hat container certification, #40411).
# The -minimal image has node, npm, sh and microdnf; it runs the build and the runtime.
# UBI ships Node 22 and 24 only (no 25/26), so this is Node 24 LTS.
FROM registry.access.redhat.com/ubi9/nodejs-24-minimal AS base
# The UBI Node image sets no NODE_ENV for the build; the runner sets production explicitly.
USER 0
# HOME is /opt/app-root/src in the UBI image; keep npm's cache where the build cache mount is.
ENV npm_config_cache=/root/.npm

# Install dependencies only when needed
FROM base AS deps
WORKDIR /app

# Install dependencies based on the preferred package manager
COPY package.json yarn.lock* package-lock.json* pnpm-lock.yaml* ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --legacy-peer-deps


# Rebuild the source code only when needed
FROM base AS builder
WORKDIR /app
COPY --from=deps /app/node_modules ./node_modules

# Copy configuration files first to leverage caching
COPY package.json package-lock.json* ./
COPY next.config.js ./
COPY tsconfig.json ./
COPY postcss.config.cjs ./
# Copy other necessary config files if they exist, e.g., babel.config.js

# Copy the rest of the application code
COPY . .

# Next.js collects completely anonymous telemetry data about general usage.
# Learn more here: https://nextjs.org/telemetry
# Uncomment the following line in case you want to disable telemetry during the build.
# ENV NEXT_TELEMETRY_DISABLED 1

ENV NODE_OPTIONS="--max_old_space_size=8192"
RUN --mount=type=cache,target=/app/.next/cache \
    npm run build --legacy-peer-deps

# Production image, copy all the files and run next
FROM base AS runner
# Refresh the base image's OS packages to the latest patch level (microdnf has no --security
# flag). Bumping OS_PKG_EPOCH (ISO week) changes this layer's cache key so the registry cache
# can't serve a stale package layer (same convention as api-server/services/Dockerfile).
ARG OS_PKG_EPOCH=2026-W44
RUN echo "os-pkg-epoch: ${OS_PKG_EPOCH}" \
    && microdnf -y upgrade --refresh --nodocs \
    && microdnf clean all && rm -rf /var/cache/dnf /var/cache/yum

# Red Hat certification (HasLicense): license text must be under /licenses.
# `repo` is a named build context pointing at the repo root:
#   docker buildx build --build-context repo=<path to repo root> app
COPY --from=repo LICENSE /licenses/LICENSE

ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-app" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Nudgebee web application" \
      description="Nudgebee web user interface for the Nudgebee platform."
WORKDIR /app

ENV NODE_ENV production
# Uncomment the following line in case you want to disable telemetry during runtime.
# ENV NEXT_TELEMETRY_DISABLED 1

# Group-0 writable (g=u) so the app also runs under an arbitrary UID (OpenShift restricted
# SCC: random UID, GID 0). Done in COPY to avoid a second layer from a recursive chmod.
COPY --from=builder --chown=1001:0 --chmod=g=u /app/public ./public

# Automatically leverage output traces to reduce image size
# https://nextjs.org/docs/advanced-features/output-file-tracing
COPY --from=builder --chown=1001:0 --chmod=g=u /app/.next/standalone ./
COPY --from=builder --chown=1001:0 --chmod=g=u /app/.next/static ./.next/static

# Drop what the runtime never uses, via rpm so the package database (what scanners read) matches
# the filesystem. A Next.js standalone server runs via `node server.js`: npm and nodemon are
# never invoked, and the util-linux / sqlite / json-glib libraries are only used by the package
# manager, which is not needed after the upgrade above (this removal makes rpm and microdnf
# unusable, so it must stay the last package step). nodejs-full-i18n is deliberately kept: without
# it Node falls back to English-only ICU and the app's en-GB / en-CA date formatting changes.
RUN rpm -e --nodeps npm nodejs-nodemon json-glib libmount libblkid libsmartcols libuuid sqlite-libs

# Numeric uid so runAsNonRoot can be verified without an /etc/passwd entry.
USER 1001

EXPOSE 3000
ARG NEXT_PUBLIC_APP_VERSION_ARG
ENV NEXT_PUBLIC_APP_VERSION=${NEXT_PUBLIC_APP_VERSION_ARG:-0.0.0}

ENV PORT 3000
# set hostname to localhost
ENV HOSTNAME "0.0.0.0"

# Trust the OS CA bundle (refreshed by microdnf upgrade above) instead of Node's
# compiled-in roots, which still include the distrusted emSign ECC Root CA - G3.
# A CLI flag, not NODE_OPTIONS, so a deployment's own NODE_OPTIONS can't drop it.
# --use-system-ca would add the OS roots on top of the bundled ones, not replace them.
CMD ["node", "--use-openssl-ca", "server.js"]
