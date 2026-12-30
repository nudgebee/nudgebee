#!/bin/bash
# Script pods run as UID 1000, or on OpenShift as a random UID. A UID with no /etc/passwd
# entry breaks tools that look the user up (whoami, ssh, git commit). OpenShift's runtime
# may add the entry itself; otherwise nss_wrapper serves one from files in HOME, because
# the root filesystem is read-only.
if ! whoami >/dev/null 2>&1; then
  home_dir="${HOME:-/home/nudgebee}"
  if [ -f /usr/lib64/libnss_wrapper.so ] && [ -w "${home_dir}" ]; then
    cp /etc/passwd "${home_dir}/passwd"
    cp /etc/group "${home_dir}/group"
    echo "nbrun:x:$(id -u):$(id -g):nbrun:${home_dir}:/bin/bash" >> "${home_dir}/passwd"
    export LD_PRELOAD=/usr/lib64/libnss_wrapper.so
    export NSS_WRAPPER_PASSWD="${home_dir}/passwd"
    export NSS_WRAPPER_GROUP="${home_dir}/group"
  fi
fi
exec "$@"
