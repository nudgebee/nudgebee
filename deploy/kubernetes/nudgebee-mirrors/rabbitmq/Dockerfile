# The umbrella chart's RabbitMQ (templates/rabbitmq/, rabbitmq.image): Red Hat's own
# RabbitMQ image with our labels and license, one image for plain Kubernetes and OpenShift.
#
# Not a plain copy, because Red Hat certifies an image under the address it is pulled
# from, and refuses one that carries Red Hat's name in its labels or has no /licenses.
#
# There is no package manager in the base, so OS_PKG_EPOCH does nothing here: security
# fixes come from a newer base tag. That needs a new tag in infra-mirrors-image.yaml, and
# a new certification.
FROM registry.access.redhat.com/hi/rabbitmq:4.2.9-1798404995
ARG OS_PKG_EPOCH=2026-W53
ARG IMAGE_RELEASE=1
LABEL name="nudgebee-rabbitmq" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="4.2.9" \
      release="${IMAGE_RELEASE}" \
      summary="RabbitMQ message broker" \
      description="RabbitMQ, the Nudgebee chart's message broker, from Red Hat's RabbitMQ image." \
      org.opencontainers.image.vendor="nudgebee"
# Red Hat certification (HasLicense). RabbitMQ is MPL-2.0, and the base ships no copy of
# it. The repo LICENSE comes in through the `repo` named context:
#   docker buildx build --build-context repo=<repo root> .
COPY LICENSE.rabbitmq /licenses/LICENSE.rabbitmq
COPY --from=repo LICENSE /licenses/LICENSE
