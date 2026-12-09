#!/bin/bash
# OpenShift runs the container with a random UID in group 0 and no passwd entry,
# which breaks git and ssh. /etc/passwd is group-writable in the image, so add an
# entry for the current UID on start (named nbrun, so it never duplicates the image's
# nbuser), then exec the real command.
if ! whoami >/dev/null 2>&1 && [ -w /etc/passwd ]; then
  echo "nbrun:x:$(id -u):0:nbrun:${HOME:-/opt/nb-home}:/sbin/nologin" >> /etc/passwd
fi
exec "$@"
