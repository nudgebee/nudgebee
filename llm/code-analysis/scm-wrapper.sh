#!/bin/sh
# gh, glab and git in the workspace reach GitHub/GitLab through llm-server,
# which adds the integration's credential (#41852). llm-server sets, per
# command:
#   NB_SCM_PROXY_URL  https://nb:<command token>@<llm-server>:<port>
#   NB_SCM_CA         the CA that signs the proxy's certificates
#   NB_SCM_GIT_HOSTS  the proxied hosts ("github.com gitlab.com"): git sends
#                     these through the proxy; gh and glab use it only when
#                     their own host is listed
# Without them (flag off, or the trusted code agent's own calls) the real tool
# runs unchanged. Only these three tools trust the CA, and only their traffic
# goes through the proxy.
set -e

case "$(basename "$0")" in
gh) real=/usr/local/libexec/gh ;;
git) real=/usr/bin/git ;;
glab) real=/usr/local/libexec/glab ;;
*)
	echo "scm-wrapper: unknown tool $(basename "$0")" >&2
	exit 127
	;;
esac

# gh 2.103+ refuses to print an API response containing terminal escape
# sequences, which most Actions job logs do. The output goes to the model, not
# a terminal, so let it through as older gh did.
if [ "$(basename "$0")" = gh ] && [ "$1" = api ]; then
	shift
	set -- api --allow-escape-sequences "$@"
fi

case "$(basename "$0")" in
gh) mine=github.com ;;
glab) mine=gitlab.com ;;
*) mine= ;;
esac
if [ -z "$NB_SCM_PROXY_URL" ]; then
	exec "$real" "$@"
fi
if [ -n "$mine" ] && ! printf ' %s ' "$NB_SCM_GIT_HOSTS" | grep -q " $mine "; then
	# This tool's provider is not proxied (a self-hosted server keeps its
	# own token for now).
	exec "$real" "$@"
fi
if [ ! -r "$NB_SCM_CA" ]; then
	# The proxy cannot be trusted, so do not use it: run anonymously.
	exec "$real" "$@"
fi
# gh and glab run signed in with the command's token (the proxy replaces it).
# It is set here, not by llm-server, so a pod without this wrapper never sends
# it to GitHub.
token=${NB_SCM_PROXY_URL#https://*:}
token=${token%%@*}

# System CAs plus the proxy's, keyed by the CA's content so a rotated CA gets
# a new bundle.
sum=$(cksum <"$NB_SCM_CA" | cut -d' ' -f1)
bundle="${TMPDIR:-/tmp}/nb-scm-ca-$sum.pem"
if [ ! -s "$bundle" ]; then
	tmp=$(mktemp "${TMPDIR:-/tmp}/nb-scm-ca.XXXXXX")
	cat /etc/ssl/certs/ca-certificates.crt "$NB_SCM_CA" >"$tmp"
	mv -f "$tmp" "$bundle"
fi

case "$(basename "$0")" in
git)
	# Per-host settings, so git to any other host goes out directly and does
	# not trust the proxy's CA. Passed as GIT_CONFIG_* env, not -c, so the
	# command's own arguments are untouched.
	n=${GIT_CONFIG_COUNT:-0}
	for host in $NB_SCM_GIT_HOSTS; do
		for kv in "proxy=$NB_SCM_PROXY_URL" "proxySSLCAInfo=$bundle" "sslCAInfo=$bundle"; do
			export "GIT_CONFIG_KEY_$n=http.https://$host/.${kv%%=*}"
			export "GIT_CONFIG_VALUE_$n=${kv#*=}"
			n=$((n + 1))
		done
	done
	export GIT_CONFIG_COUNT=$n
	;;
gh)
	export GH_TOKEN="$token" HTTPS_PROXY="$NB_SCM_PROXY_URL" https_proxy="$NB_SCM_PROXY_URL" SSL_CERT_FILE="$bundle"
	;;
glab)
	export GITLAB_TOKEN="$token" HTTPS_PROXY="$NB_SCM_PROXY_URL" https_proxy="$NB_SCM_PROXY_URL" SSL_CERT_FILE="$bundle"
	;;
esac
exec "$real" "$@"
