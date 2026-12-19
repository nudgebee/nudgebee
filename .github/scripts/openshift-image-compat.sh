#!/usr/bin/env bash
# OpenShift (restricted-v2 SCC) and Red Hat image-policy checks that `preflight` does not cover.
# Runs against an already built local image; nothing is pushed.
#
#   docker build --build-context repo=. -t compat-test notifications-server
#   .github/scripts/openshift-image-compat.sh --dockerfile notifications-server/Dockerfile \
#       --smoke 'python -c "import notifications_server.server"' compat-test
#
# Options
#   --dockerfile PATH   Dockerfile the image was built from (static checks on its final stage)
#   --smoke CMD         dependency/import check run in the restricted container, as `ENTRYPOINT ARGS...`
#                       (shell-word split). It replaces the image ENTRYPOINT/CMD, so it must exit 0 on
#                       its own. The real ENTRYPOINT/CMD is separately started and watched for
#                       permission/read-only errors (STARTUP_WAIT seconds, default 20).
#   --writable "A B"    extra paths the app writes to (volumes in a real pod); HOME and WORKDIR are always
#                       checked, and these are mounted as tmpfs when the real ENTRYPOINT/CMD is started
#   --immutable-workdir WORKDIR is deliberately root-owned and read-only, so skip its writable check
#   --warn-only         report failures but exit 0 (image not migrated to UBI yet)
#
# Progress goes to stdout; with $GITHUB_STEP_SUMMARY set a markdown table is appended there too.
# Single quotes below are deliberate: those scripts expand inside the container.
# shellcheck disable=SC2016
set -uo pipefail

dockerfile="" smoke="" writable="" immutable_workdir=0 warn_only=0
while [ $# -gt 1 ]; do
  case "$1" in
    --dockerfile) dockerfile=$2; shift 2 ;;
    --smoke) smoke=$2; shift 2 ;;
    --writable) writable=$2; shift 2 ;;
    --immutable-workdir) immutable_workdir=1; shift ;;
    --warn-only) warn_only=1; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
image=${1:?usage: $0 [options] IMAGE}

# setuid/setgid files UBI ships that are not a concern on their own. Anything else fails.
setuid_allow=${SETUID_ALLOW:-"/usr/bin/su /usr/bin/mount /usr/bin/umount /usr/bin/newgrp /usr/bin/passwd /usr/bin/chage /usr/bin/gpasswd /usr/bin/chfn /usr/bin/chsh /usr/bin/crontab /usr/bin/at /usr/bin/write /usr/bin/ssh-agent /usr/libexec/openssh/ssh-keysign /usr/sbin/unix_chkpwd /usr/sbin/pam_timestamp_check /usr/sbin/userhelper /usr/sbin/usernetctl /usr/sbin/mount.nfs /usr/libexec/utempter/utempter /usr/libexec/dbus-1/dbus-daemon-launch-helper /usr/libexec/cockpit-session"}
# Arbitrary UID in the range OpenShift assigns per namespace, group 0.
uid=$((1000650000 + RANDOM % 50000))
restricted=(--user "$uid:0" --cap-drop ALL --security-opt no-new-privileges)

summary=${GITHUB_STEP_SUMMARY:-/dev/null}
failures=0
{
  echo "### \`$image\`$([ "$warn_only" = 1 ] && echo ' (warn-only, not UBI-migrated yet)')"
  echo
  echo "| Check | Result | Detail |"
  echo "|---|---|---|"
} >>"$summary"

report() { # name status detail
  local mark=$2
  [ "$2" = FAIL ] && [ "$warn_only" = 1 ] && mark=WARN
  [ "$2" = FAIL ] && failures=$((failures + 1))
  printf '| %s | %s | %s |\n' "$1" "$mark" "$3" >>"$summary"
  printf '%-4s %s: %s\n' "$mark" "$1" "$3"
}
check() { # name command-that-prints-detail-on-failure ; empty output means pass
  local out
  if out=$("${@:2}" 2>&1) && [ -z "$out" ]; then
    report "$1" PASS ""
  else
    report "$1" FAIL "$(printf '%s' "$out" | tr '\n|' ' /' | cut -c1-300)"
  fi
}
inspect() { docker inspect -f "$1" "$image"; }
run() { docker run --rm "${restricted[@]}" "$@"; }

# ---- image metadata ----
user=$(inspect '{{.Config.User}}')
user_numeric() {
  case "${user%%:*}" in
    ''|*[!0-9]*) echo "USER is '${user:-unset}', want a numeric UID" ;;
    0) echo "USER is root" ;;
  esac
}
check "numeric non-root USER" user_numeric

labels_present() {
  local l v
  for l in name maintainer vendor version release summary description; do
    v=$(inspect "{{index .Config.Labels \"$l\"}}")
    [ -n "$v" ] || echo "label '$l' missing or empty"
  done
}
check "7 required labels" labels_present

privileged_ports() {
  inspect '{{range $p, $_ := .Config.ExposedPorts}}{{$p}} {{end}}' | tr ' ' '\n' | awk -F/ '$1 != "" && $1 < 1024 {print "EXPOSE " $0}'
}
check "no privileged EXPOSE" privileged_ports

# ---- Dockerfile (final stage only) ----
if [ -n "$dockerfile" ]; then
  final_stage() { # joins line continuations, drops comments
    awk '/^[[:space:]]*FROM[[:space:]]/ {buf=""} {buf = buf $0 "\n"} END {printf "%s", buf}' "$dockerfile" \
      | sed -e ':a;/\\$/{N;s/\\\n/ /;ba}' -e '/^[[:space:]]*#/d'
  }
  no_pkg_managers() { final_stage | grep -nE '(^|[;&|[:space:]])(apk|apt|apt-get|adduser -D|addgroup -S)([[:space:]]|$)' || true; }
  check "no apk/apt in final stage" no_pkg_managers
  exec_form() {
    final_stage | grep -E '^[[:space:]]*(ENTRYPOINT|CMD)[[:space:]]' | grep -vE '^[[:space:]]*(ENTRYPOINT|CMD)[[:space:]]+\[' || true
  }
  check "ENTRYPOINT/CMD exec form" exec_form
fi

# ---- runtime, restricted-v2 style ----
base_is_ubi() {
  local id
  id=$(run --entrypoint sh "$image" -c '. /etc/os-release && echo "$ID"' 2>&1) || { echo "cannot read /etc/os-release: $id"; return; }
  [ "$id" = rhel ] || echo "os-release ID=$id, want rhel (UBI)"
}
check "base image is UBI" base_is_ubi

license_present() { run --entrypoint sh "$image" -c 'test -s /licenses/LICENSE || echo "/licenses/LICENSE missing or empty"' 2>&1; }
check "/licenses/LICENSE" license_present

# Scanned from `docker export`, not from inside the image: the runtime images are minimal
# (llm-server has no findutils) and a missing tool must not read as "nothing found".
risky_binaries() {
  local cid listing rc
  cid=$(docker create "$image" 2>&1) || { echo "docker create failed: $cid"; return; }
  listing=$(mktemp)
  docker export "$cid" 2>/dev/null | tar -tvf - >"$listing" 2>&1
  rc=$?
  docker rm -f "$cid" >/dev/null 2>&1
  if [ "$rc" -ne 0 ] || [ ! -s "$listing" ]; then
    echo "could not list image filesystem (rc=$rc)"; rm -f "$listing"; return
  fi
  # tar -tv: mode in $1, path in $6; setuid = 4th mode char s/S, setgid = 7th.
  awk -v allow=" $setuid_allow " '
    $1 ~ /^-/ {
      path = $6; sub(/^\./, "", path); if (path !~ /^\//) path = "/" path
      if (substr($1, 4, 1) ~ /[sS]/ || substr($1, 7, 1) ~ /[sS]/) {
        if (index(allow, " " path " ") == 0) print "setuid/setgid: " path
      }
      if (path ~ /\/(sudo|sshd|sshd_config)$/) print "found: " path
    }' "$listing"
  rm -f "$listing"
}
check "no setuid/sudo/sshd" risky_binaries

writable_paths() {
  local home workdir
  home=$(docker run --rm --entrypoint sh "$image" -c 'echo "$HOME"' 2>/dev/null)
  workdir=$(inspect '{{.Config.WorkingDir}}')
  # HOME of "/" means the image sets none; OpenShift then gives the process HOME=/.
  for p in $([ "$home" != / ] && echo "$home") $([ "$immutable_workdir" = 1 ] || echo "$workdir") $writable; do
    run --entrypoint sh -e P="$p" "$image" -c 'test -d "$P" || { echo "$P: not a directory"; exit 0; }
      f="$P/.compat-$$"; (: >"$f") 2>/dev/null && rm -f "$f" || echo "$P: not writable as uid $(id -u) gid 0"' 2>&1
  done
}
check "HOME/WORKDIR/data dirs group-0 writable" writable_paths

if [ -n "$smoke" ]; then
  smoke_run() {
    local out ep
    eval "set -- $smoke"
    ep=$1; shift
    # --read-only with tmpfs /tmp is what a hardened pod spec gives the container
    out=$(run --read-only --tmpfs /tmp --entrypoint "$ep" "$image" "$@" 2>&1) || echo "exit $?: ${out: -250}"
  }
  check "dependencies load under random UID, read-only rootfs" smoke_run
else
  report "dependencies load under random UID, read-only rootfs" FAIL "no --smoke command given"
fi

# Runs the image's real ENTRYPOINT/CMD. Without a database or config many services exit on their
# own, so only a failure of the restricted runtime (permissions, read-only fs, missing user)
# fails the check; a service still running after the grace period passes.
startup_run() {
  local cid state logs i p mounts=()
  for p in $writable; do mounts+=(--tmpfs "$p"); done # a pod mounts a volume at these paths
  cid=$(docker run -d "${restricted[@]}" --read-only --tmpfs /tmp "${mounts[@]}" "$image" 2>&1) || { echo "docker run failed: $cid"; return; }
  for i in $(seq 1 "${STARTUP_WAIT:-20}"); do
    state=$(docker inspect -f '{{.State.Running}}' "$cid" 2>/dev/null)
    [ "$state" = true ] || break
    sleep 1
  done
  logs=$(docker logs "$cid" 2>&1 | tail -n 200)
  docker rm -f "$cid" >/dev/null 2>&1
  if printf '%s' "$logs" | grep -iE 'permission denied|read-only file system|operation not permitted|cannot create|unable to create|no such user|cannot open|EACCES|EROFS'; then
    echo "restricted-runtime error in startup logs (above)"
  fi
}
check "real entrypoint starts under restricted-v2" startup_run

echo
echo "$failures failing check(s) for $image$([ "$warn_only" = 1 ] && echo ' (warn-only)')"
[ "$warn_only" = 1 ] || [ "$failures" -eq 0 ]
