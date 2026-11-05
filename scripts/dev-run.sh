#!/usr/bin/env bash
# Run a set of services locally, each as its own process with its own .env.
#
#   scripts/dev-run.sh                                  # services-server + app
#   scripts/dev-run.sh --services=llm-server,code-analysis   # those + the defaults
#   scripts/dev-run.sh --list
#
# Normally invoked via the root Makefile: `make run SERVICES=llm-server,code-analysis`.
# `services-server` and `app` always run. Each service is started with
# `make run` from its own directory after sourcing that directory's `.env`.
# Ctrl-C stops everything.
#
# Go services are run under `air` (hot rebuild on file change) when it is on PATH;
# otherwise they fall back to `make run`. If air is missing and `go` is present it is
# installed automatically (go install github.com/air-verse/air@latest); set INSTALL_AIR=0 /
# --no-install-air to skip that. Pass --no-air (or NO_AIR=1) to force `make run`.
set -uo pipefail

# Associative arrays below need bash >= 4 (macOS ships 3.2: `brew install bash`).
if (( BASH_VERSINFO[0] < 4 )); then
  echo "[dev-run] ERROR: bash >= 4 required (found $BASH_VERSION). On macOS: brew install bash, then re-run." >&2
  exit 1
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEFAULTS=(services-server app)

# name -> directory (relative to repo root). All of them are started with `make run`.
declare -A DIRS=(
  [services-server]=api-server/services
  [app]=app
  [llm-server]=llm/llm-server
  [code-analysis]=llm/code-analysis
  [gateway]=llm/gateway
  [rag-server]=llm/rag-server
  [ticket-server]=ticket-server
  [runbook-server]=runbook-server
  [cloud-collector]=collector-server/cloud-collector
  [relay-server]=collector-server/k8s-collector/relay-server
  [ml-k8s-server]=ml-k8s-server
  [notifications-server]=notifications-server
)

# Go services. Each has a .air.toml in its directory (build cmd, binary, args, excludes);
# with air available they run via `air -c .air.toml`, otherwise via `make run`.
GO_SERVICES=(services-server llm-server code-analysis gateway ticket-server runbook-server cloud-collector relay-server)
is_go() { [[ " ${GO_SERVICES[*]} " == *" $1 "* ]]; }

# Per-service launch overrides (the service's own `make run` is not enough for these).
#  RUN_CMD     : command used when air is unavailable (keep in sync with that service's .air.toml args) (instead of `make run`)
#  PRE_ENV     : shell run after the service's .env is sourced; may export vars.
# code-analysis only serves HTTP with --server and authenticates llm-server's calls with
# NB_WORKSPACE_TOKEN, which must equal llm-server's LLM_SERVER_WORKSPACE_LOCAL_TOKEN.
# An already-exported NB_WORKSPACE_TOKEN / SERVER_PORT wins; the port defaults to 8080.
# (ticket-server: its Makefile `run` points at a non-existent ./cmd; main.go is at the module root.)
declare -A RUN_CMD=( [code-analysis]="go run cmd/main.go --server" [ticket-server]="go run ." )
declare -A PRE_ENV=(
  [code-analysis]='export NB_WORKSPACE_TOKEN="${NB_WORKSPACE_TOKEN:-$(grep ^LLM_SERVER_WORKSPACE_LOCAL_TOKEN= ../llm-server/.env 2>/dev/null | cut -d= -f2- | tr -d "\r")}"; export SERVER_PORT="${SERVER_PORT:-8080}"'
)

list() { printf '%s\n' "${!DIRS[@]}" | sort | while read -r n; do printf '  %-22s %s\n' "$n" "${DIRS[$n]}"; done; }

requested="${SERVICES:-}"
use_air=1; [[ -n "${NO_AIR:-}" ]] && use_air=0
install_air="${INSTALL_AIR:-1}"; check_only=""  # air is auto-installed when missing unless INSTALL_AIR=0
errors=0; warnings=0
if [[ -t 2 ]]; then R=$'\033[31m'; Y=$'\033[33m'; Z=$'\033[0m'; else R=""; Y=""; Z=""; fi
warn() { warnings=$((warnings + 1)); printf '%s[dev-run] WARN:%s  %s\n' "$Y" "$Z" "$*" >&2; }
err()  { errors=$((errors + 1));     printf '%s[dev-run] ERROR:%s %s\n' "$R" "$Z" "$*" >&2; }
while [[ $# -gt 0 ]]; do
  case "$1" in
    --services=*) requested="${1#*=}" ;;
    --services)   requested="${2:-}"; shift ;;
    --no-air)     use_air=0 ;;
    --install-air) install_air=1 ;;
    --no-install-air) install_air=0 ;;
    --check)      check_only=1 ;;
    --list)       echo "Available services:"; list; exit 0 ;;
    -h|--help)    sed -n '2,/^set -/{/^set -/!p;}' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

# Defaults first, then requested extras, de-duplicated, order preserved.
selected=()
for n in "${DEFAULTS[@]}" ${requested//,/ }; do
  [[ -n "${DIRS[$n]:-}" ]] || { echo "unknown service: '$n'. Available:" >&2; list >&2; exit 2; }
  [[ " ${selected[*]:-} " == *" $n "* ]] || selected+=("$n")
done

# ---- Preflight: report everything that is missing, then abort on errors ----------------------
# Toolchain a service needs on PATH, beyond `make` (every service is started via make or air).
declare -A NEEDS=(
  [app]="node npm"
  [rag-server]="uvicorn"
  [ml-k8s-server]="python"
  [notifications-server]="uv"
)
for n in "${GO_SERVICES[@]}"; do NEEDS[$n]="go"; done

command -v make >/dev/null || err "'make' not found on PATH (needed to start services)"

# Each service gets its own process group so stop_all can kill the whole tree.
# Linux has setsid; macOS does not, but ships perl with POSIX::setsid.
if command -v setsid >/dev/null; then PGRP=(setsid)
elif command -v perl >/dev/null; then PGRP=(perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV or die "exec: $!"' --)
else err "need 'setsid' or 'perl' on PATH to run each service in its own process group"; PGRP=()
fi

# air lives in $(go env GOPATH)/bin, which is often not on PATH.
if command -v go >/dev/null; then
  gobin="$(go env GOBIN)"; gobin="${gobin:-$(go env GOPATH)/bin}"
  if ! command -v air >/dev/null && [[ -x "$gobin/air" ]]; then
    PATH="$gobin:$PATH"; warn "air found in $gobin but that directory is not on your PATH; using it for this run (add it to your shell profile)"
  fi
  if ! command -v air >/dev/null && (( use_air )) && [[ "$install_air" != 0 ]]; then
    echo "[dev-run] air not found, installing: go install github.com/air-verse/air@latest" >&2
    if go install github.com/air-verse/air@latest; then PATH="$gobin:$PATH"; echo "[dev-run] installed air to $gobin" >&2
    else warn "go install air failed (offline?); continuing without hot reload"; fi
  fi
fi

has_go_service=0
for n in "${selected[@]}"; do is_go "$n" && has_go_service=1; done
if (( use_air )) && (( has_go_service )) && ! command -v air >/dev/null; then
  warn "air not installed: Go services will run via 'make run' with NO auto-rebuild on code changes."
  warn "  install it with: go install github.com/air-verse/air@latest   (auto-install is on unless INSTALL_AIR=0)"
  use_air=0
fi
# The .air.toml files use `build.entrypoint` (newer air); older air silently ignores it and fails.
if (( use_air )) && (( has_go_service )) && ! air -h 2>&1 | grep -q 'build.entrypoint'; then
  warn "installed air is too old for the repo's .air.toml (needs build.entrypoint); upgrade: go install github.com/air-verse/air@latest. Falling back to 'make run' (no hot reload)."
  use_air=0
fi

for n in "${selected[@]}"; do
  d="${DIRS[$n]}"; dir="$ROOT/$d"
  if [[ ! -d "$dir" ]]; then err "$n: directory $d does not exist"; continue; fi
  for tool in ${NEEDS[$n]:-}; do
    command -v "$tool" >/dev/null || err "$n: '$tool' not found on PATH"
  done
  [[ -f "$dir/Makefile" ]] || err "$n: $d/Makefile is missing"
  if [[ -f "$dir/.env" || ( "$n" == app && -f "$dir/.env.local" ) ]]; then :
  elif [[ -f "$dir/.env.example" ]]; then
    warn "$n: no $d/.env, so it runs with only your shell environment. Create it: cp $d/.env.example $d/.env"
  else
    warn "$n: no $d/.env (and no .env.example to copy from)"
  fi
  if [[ "$n" == code-analysis && -z "${NB_WORKSPACE_TOKEN:-}" ]] \
     && ! grep -q '^LLM_SERVER_WORKSPACE_LOCAL_TOKEN=.' "$ROOT/llm/llm-server/.env" 2>/dev/null; then
    warn "code-analysis: NB_WORKSPACE_TOKEN will be empty (LLM_SERVER_WORKSPACE_LOCAL_TOKEN not found in llm/llm-server/.env); llm-server calls will get 401. Export NB_WORKSPACE_TOKEN or set it there."
  fi
  if [[ "$n" == app && ! -d "$dir/node_modules" ]]; then
    err "app: node_modules missing. Run: (cd app && npm ci --legacy-peer-deps)"
  fi
done

if (( errors > 0 )); then
  echo "[dev-run] $errors error(s), $warnings warning(s): fix the errors above and re-run. Nothing was started." >&2
  exit 1
fi
(( warnings > 0 )) && echo "[dev-run] preflight: $warnings warning(s), continuing." >&2
if [[ -n "$check_only" ]]; then echo "[dev-run] preflight OK (--check, not starting)."; exit 0; fi

colors=(36 33 35 32 34 31 96 93 95 92 94)
pids=(); names=(); i=0

stop_all() {
  local rc="${1:-0}"
  trap - INT TERM EXIT
  echo; echo "[dev-run] stopping all services..."
  for pid in ${pids[@]+"${pids[@]}"}; do kill -TERM -- "-$pid" 2>/dev/null; done
  sleep 2
  for pid in ${pids[@]+"${pids[@]}"}; do kill -KILL -- "-$pid" 2>/dev/null; done
  exit "$rc"
}
trap stop_all INT TERM EXIT  # Ctrl-C / kill: clean stop, exit 0

width=0; for n in "${selected[@]}"; do (( ${#n} > width )) && width=${#n}; done

for n in "${selected[@]}"; do
  dir="$ROOT/${DIRS[$n]}"
  c="${colors[i % ${#colors[@]}]}"; i=$((i + 1))
  tag="$(printf '\033[%sm%-*s |\033[0m ' "$c" "$width" "$n")"

  runner=(make run)
  [[ -n "${RUN_CMD[$n]:-}" ]] && read -r -a runner <<< "${RUN_CMD[$n]}"
  if (( use_air )) && is_go "$n" && [[ -f "$dir/.air.toml" ]]; then
    runner=(air -c .air.toml)
    mode="air"
  else
    mode="make run"
    (( use_air )) && is_go "$n" && warn "$n: no .air.toml in ${DIRS[$n]}, running without hot reload"
  fi

  # ${PGRP[@]} => own process group, so stop_all can kill the whole `make -> go run -> binary` tree.
  # `set -a` exports every variable the .env defines to the service.
  "${PGRP[@]}" bash -c 'cd "$1" && pre="$2" && shift 2 && { [[ -f .env ]] && { set -a; . ./.env; set +a; }; eval "$pre"; exec "$@"; }' _ "$dir" "${PRE_ENV[$n]:-}" "${runner[@]}" \
    > >(while IFS= read -r line; do printf '%s%s\n' "$tag" "$line"; done) 2>&1 &
  pids+=("$!"); names+=("$n")
  echo "[dev-run] started $n via $mode (pid $!)"
done

# Servers are expected to run until Ctrl-C: if any one stops, take everything down.
while :; do
  sleep 1
  for idx in "${!pids[@]}"; do
    if ! kill -0 "${pids[$idx]}" 2>/dev/null; then
      wait "${pids[$idx]}" 2>/dev/null; rc=$?
      printf '%s[dev-run] ERROR:%s server %s failed to run (exit code %s), stopping all services\n' "$R" "$Z" "${names[$idx]}" "$rc" >&2
      stop_all 1
    fi
  done
done
