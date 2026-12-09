#!/usr/bin/env bash
# Tests for the worker mode of scripts/host/deploy-import.sh, run from any
# machine with bash 4.3 or later:
#
#   scripts/host/tests/deploy-import.test.sh
#
# Covers the order of a worker deploy (the service healthy and recorded before
# the proxy starts), an image without worker mode, the rollback to one process
# (the proxy removed and its hash forgotten before the service starts), a
# render that a run did not deploy (the proxy forgets its hash and is
# recreated), and a proxy that never turns healthy.
#
# deploy-import.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for OpenBao, compose and the rendering, and a stub
# import-firewall.sh. docker, install and chown are stubs first on PATH. Every
# compose up and pull, health wait, hash record and container removal is
# appended to $STUB_STATE/calls in the order the script makes it.
set -euo pipefail

# deploy-import.sh uses namerefs (mark), which the bash 3.2 macOS ships lacks.
# CI runs this on Linux.
if [ "${BASH_VERSINFO[0]}" -lt 4 ]; then
  echo "SKIPPED: deploy-import.sh needs bash 4.3 or later; this is bash $BASH_VERSION"
  exit 0
fi

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/deploy-import-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

failures=0
current=""

pass() { printf '  ok   %s\n' "$current: $1"; }
flunk() {
  printf '  FAIL %s\n' "$current: $1"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then pass "$description"; else flunk "$description"; fi
}

# --- Stubs -------------------------------------------------------------------

HOST="$WORK/host"
BIN="$WORK/bin"
mkdir -p "$HOST" "$BIN"
cp "$SCRIPTS/deploy-import.sh" "$HOST/"

# STUB_WORKERS is IMPORT_SERVICE_WORKERS. STUB_RENDERED=1 makes every render
# write a changed file. STUB_NO_SUPERVISOR=1 is an image without worker mode.
# STUB_BROKEN lists services that never turn healthy.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
listed() { [[ " $1 " == *" $2 "* ]]; }
log() { echo "$*" >>"$STUB_STATE/calls"; }
filone_init() {
  FILONE_NODE=test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_SECRETS_DIR="$STUB_STATE/secrets"
  FILONE_STATE_DIR="$STUB_STATE/state" FILONE_BAO_MOUNT=filone
  IMPORT_SERVICE_PORT=8443 IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=ab
  IMPORT_SERVICE_WORKERS="$STUB_WORKERS"
}
take_deploy_lock() { :; }
bao_is_unsealed() { :; }
bao_get() { echo value; }
import_service_placeholders() { :; }
import_service_image() { echo "registry.example/import:v1@sha256:$(printf 'a%.0s' {1..64})"; }
import_recovery_key_is_hex() { :; }
import_service_address() { echo 172.30.0.250; }
import_pgpass_line() { echo line; }
ledger_dsn_has_password() { return 1; }
rendered() { [ "${STUB_RENDERED:-0}" = 1 ]; }
write_secret_file() { rendered; }
render_template() { rendered; }
import_site_secret_file() { rendered; }
import_cert_name() { echo import.example; }
import_service_remove() { log "remove $1"; }
mark() {
  local -n flag="$1"
  shift
  if "$@"; then flag=1; fi
}
compose_apps() {
  local args="$*"
  while [ "${1:-}" = -f ]; do shift 2; done
  case "$1" in
    ps) echo "id-$3" ;;
    up | pull) log "compose $args" ;;
  esac
}
image_differs() { return 1; }
compose_config_hash() { echo "hash-$2"; }
config_changed() {
  [ "$2" != "$(cat "$FILONE_STATE_DIR/$1.sha256" 2>/dev/null || true)" ]
}
config_hash_record() {
  printf '%s\n' "$2" >"$FILONE_STATE_DIR/$1.sha256"
  log "record $1"
}
forget_hash_on_change() {
  local name="$1"
  shift
  "$@" || return
  rm -f "$FILONE_STATE_DIR/$name.sha256"
}
import_service_workers() {
  [ -n "$1" ] || return 0
  [[ "$1" =~ ^[1-9][0-9]?$ ]] && [ "$1" -le 64 ] || return 1
  echo "$1"
}
import_proxy_upstreams() { echo "unix/$2/worker-0.sock"; }
wait_healthy() {
  local service="$3"
  ! listed "${STUB_BROKEN:-}" "$service" || die "$service is unhealthy"
  log "healthy $service"
}
STUB

printf '#!/usr/bin/env bash\n' >"$HOST/import-firewall.sh"

cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "compose --project-directory") echo import-service ;;
  "network inspect")
    case "$*" in *Subnet*) echo 172.30.0.0/16 ;; esac ;;
  "image inspect") exit 0 ;;
  "run --rm")
    [ "${STUB_NO_SUPERVISOR:-0}" != 1 ] || exit 1
    echo "image-check" >>"$STUB_STATE/calls" ;;
  "inspect --type") echo "running healthy" ;;
  *) echo "unexpected docker $*" >&2; exit 2 ;;
esac
STUB
printf '#!/usr/bin/env bash\n[ "$1" != -d ] || mkdir -p "${@: -1}" 2>/dev/null || true\n' >"$BIN/install"
printf '#!/usr/bin/env bash\n' >"$BIN/chown"
chmod +x "$HOST"/*.sh "$BIN"/*

# --- Cases -------------------------------------------------------------------

case_count=0
# deploy <description> <workers> [recorded hash...]: run the script with the
# named services' current hashes already recorded, as after a deploy.
deploy() {
  current="$1"
  local workers="$2" name
  shift 2
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  mkdir -p "$STUB_STATE/node" "$STUB_STATE/secrets/import-service" "$STUB_STATE/state"
  touch "$STUB_STATE/secrets/apps.env"
  for name in "$@"; do
    echo "hash-${name#apps-}" >"$STUB_STATE/state/$name.sha256"
  done
  : >"$STUB_STATE/calls"
  export STUB_STATE STUB_WORKERS="$workers"
  status=0
  PATH="$BIN:$PATH" bash "$HOST/deploy-import.sh" >"$STUB_STATE/output" 2>&1 || status=$?
}
# The line of the first call matching <pattern>, or nothing.
line_of() { grep -nE -- "$1" "$STUB_STATE/calls" | head -n1 | cut -d: -f1; }
called() { [ -n "$(line_of "$1")" ]; }
not_called() { ! called "$1"; }
before() { # before <pattern> <pattern>: both called, the first earlier
  local a b
  a="$(line_of "$1")" b="$(line_of "$2")"
  [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]
}
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
WORKERS_FILE='-f [^ ]*/import-workers.yml'

echo "==> workers"

deploy "two workers, nothing changed" 2 apps-import-service apps-import-proxy
check "succeeds" test "$status" -eq 0
check "asks the image for worker mode before starting anything" \
  before '^image-check$' '^compose .* up '
check "starts the service with the worker file" \
  called "^compose .*$WORKERS_FILE up -d --no-recreate --no-deps import-service$"
check "waits for the service before starting the proxy" \
  before '^healthy import-service$' ' up .* import-proxy$'
check "records the service before starting the proxy" \
  before '^record apps-import-service$' ' up .* import-proxy$'
check "starts the proxy with the worker file" \
  called "^compose .*$WORKERS_FILE up -d --no-recreate --no-deps import-proxy$"
check "records the proxy once it is healthy" \
  before '^healthy import-proxy$' '^record apps-import-proxy$'
check "removes nothing" not_called '^remove '
check "leaves no retry" test ! -e "$STUB_STATE/state/import-retry"

STUB_NO_SUPERVISOR=1 && export STUB_NO_SUPERVISOR
deploy "an image without worker mode" 2 apps-import-service apps-import-proxy
unset STUB_NO_SUPERVISOR
check "fails" test "$status" -ne 0
check "says why" said "has no worker mode"
check "starts nothing" not_called ' up '
check "leaves the retry" test -e "$STUB_STATE/state/import-retry"

deploy "a worker count out of range" 65 apps-import-service
check "fails" test "$status" -ne 0
check "says why" said "set a number from 1 to 64"
check "starts nothing" not_called ' up '

deploy "a render a run did not deploy" 2 apps-import-proxy
check "succeeds" test "$status" -eq 0
check "recreates the service" \
  called "^compose .*$WORKERS_FILE up -d --force-recreate --no-deps import-service$"
check "recreates the proxy, whose recorded hash it forgot" \
  called "^compose .*$WORKERS_FILE up -d --force-recreate --no-deps import-proxy$"

export STUB_RENDERED=1
deploy "new certificates" 2 apps-import-service apps-import-proxy
unset STUB_RENDERED
check "recreates the service" \
  called "up -d --force-recreate --no-deps import-service$"
check "recreates the proxy, which reads the same files" \
  called "up -d --force-recreate --no-deps import-proxy$"

export STUB_BROKEN=import-proxy
deploy "a proxy that never turns healthy" 2 apps-import-service apps-import-proxy
unset STUB_BROKEN
check "fails" test "$status" -ne 0
check "still records the service" called '^record apps-import-service$'
check "does not record the proxy" not_called '^record apps-import-proxy$'
check "leaves the retry" test -e "$STUB_STATE/state/import-retry"

echo "==> one process"

deploy "back to one process" "" apps-import-service apps-import-proxy
check "succeeds" test "$status" -eq 0
check "asks the image nothing" not_called '^image-check$'
check "removes the proxy before starting the service" \
  before '^remove filone-import-proxy$' ' up .* import-service$'
check "forgets the proxy's hash" test ! -e "$STUB_STATE/state/apps-import-proxy.sha256"
check "starts the service without the worker file" \
  called '^compose up -d --no-recreate --no-deps import-service$'
check "starts no proxy" not_called ' up .* import-proxy$'

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
