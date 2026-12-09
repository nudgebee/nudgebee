#!/bin/bash
# Same logic as the upstream temporalio/server entrypoint, plus NB_TEMPORAL_SERVICES below.
set -eu -o pipefail

# Resolve hostname to IP address for binding if not already set (supports both IPv4 and IPv6)
: "${BIND_ON_IP:=$(getent hosts "$(hostname)" | awk '{print $1; exit}')}"
export BIND_ON_IP

# If binding to wildcard address (0.0.0.0 or ::0), set broadcast address if not already set
if [ "${BIND_ON_IP}" = "0.0.0.0" ] || [ "${BIND_ON_IP}" = "::0" ]; then
    : "${TEMPORAL_BROADCAST_ADDRESS:=$(getent hosts "$(hostname)" | awk '{print $1; exit}')}"
    export TEMPORAL_BROADCAST_ADDRESS
fi

# The Temporal Helm chart sets TEMPORAL_SERVICES to one role per pod and its values cannot
# override it, so NB_TEMPORAL_SERVICES (e.g. "frontend,history,matching,worker") lets one pod run several roles.
if [ -n "${NB_TEMPORAL_SERVICES:-}" ]; then
    export TEMPORAL_SERVICES="${NB_TEMPORAL_SERVICES}"
fi

exec temporal-server start
