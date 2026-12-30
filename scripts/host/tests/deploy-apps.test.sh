#!/usr/bin/env bash
# Tests for the Piri rollout in scripts/host/deploy-apps.sh, run from any
# machine with bash 4.4 or later:
#
#   scripts/host/tests/deploy-apps.test.sh
#
# Covers a Piri that never comes up healthy: the other Piris and Ingot are
# still started, the deploy fails naming it, and nothing records it as
# deployed. Also a Piri whose proving gate never opens, and a rollout halted by
# a Piri recreated for a change. The pass after a failed one, which recreates
# only the Piris that still have a change to apply. And a machine without
# Postgres, where the deploy refuses to run.
#
# deploy-apps.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for OpenBao, compose and Docker, and stub pdp-gate.sh and
# deploy-rag.sh. Each case sets which Piris are running, which changed, which
# never turn healthy and whose gate never opens. Every compose up, gate, hash
# record and stamp is appended to $STUB_STATE/calls.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the scripts
# under test find theirs. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/deploy-apps-test.XXXXXX")"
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
mkdir -p "$HOST"
cp "$SCRIPTS/deploy-apps.sh" "$HOST/"

# STUB_RUNNING, STUB_CHANGED, STUB_BROKEN and STUB_GATE_FAILS each list Piri
# service names, or ingot for STUB_BROKEN. STUB_CHANGED is a Piri whose image
# differs, or that has no container. Optional: STUB_REDEFINED lists services
# whose definition changed, STUB_RENDERED the files a render changes,
# STUB_UP_FAILS a service compose cannot start, STUB_UNMOUNTED the Piris whose
# volume is missing, and STUB_PULL_FAILS=1 fails the
# pull. The hash helpers are lib.sh's own, on $STUB_STATE.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
listed() { [[ " $1 " == *" $2 "* ]]; }
filone_init() {
  PAYER_ADDRESS=0x1 FILONE_NODE=test FILONE_NODE_DIR="$STUB_STATE" FILONE_SECRETS_DIR="$STUB_STATE"
  FILONE_STATE_DIR="$STUB_STATE"
  FILONE_APPS_DEPLOYED_MARKER="$STUB_STATE/apps-deployed"
}
require_postgres_machine() {
  [ "${STUB_NO_POSTGRES:-0}" -eq 0 ] || die "this machine runs without Postgres"
}
require_active_machine() {
  [ "${STUB_STANDBY:-0}" -eq 0 ] || die "this machine does not hold the active role"
}
take_deploy_lock() { :; }
bao_is_unsealed() { :; }
require_apps_inputs() { :; }
require_configured() { :; }
require_apps_secrets() { :; }
piri_services() { printf '%s\n' piri-0 piri-1 piri-2; }
apps_core_services() { printf '%s\n' ingot piri-0 piri-1 piri-2; }
piri_containers() { printf '%s\n' filone-piri-0 filone-piri-1 filone-piri-2; }
is_mounted() { ! listed "${STUB_UNMOUNTED:-}" "$(basename "$1")"; }
piri_data_dir() { echo "/data/$1"; }
create_volume_dirs() { :; }
bao_get() { echo value; }
bao_has() { :; }
ensure_app_database() { :; }
piri_wallet_hex() { echo hex; }
piri_uses_s3() { return 1; }
mark() {
  local -n flag="$1"
  shift
  if "$@"; then flag=1; fi
}
write_secret_file() { listed "${STUB_RENDERED:-}" "$(basename "$1")"; }
render_template() { listed "${STUB_RENDERED:-}" "$(basename "$2")"; }
compose_apps() {
  case "$1" in
    config) echo '{"services": {"ingot": {"image": "i@sha256:1"}, "piri-0": {"image": "p@sha256:1"},
      "piri-1": {"image": "p@sha256:1"}, "piri-2": {"image": "p@sha256:1"}}}' ;;
    pull) [ "${STUB_PULL_FAILS:-0}" -eq 0 ] ;;
    up)
      echo "$*" >>"$STUB_STATE/calls"
      ! listed "${STUB_UP_FAILS:-}" "${*: -1}"
      ;;
  esac
}
image_differs() { listed "$STUB_CHANGED" "$2"; }
compose_config_hash() {
  if listed "${STUB_REDEFINED:-}" "$2"; then echo "new-hash-$2"; else echo "hash-$2"; fi
}
config_changed() { [ "$2" != "$(cat "$FILONE_STATE_DIR/$1.sha256" 2>/dev/null || true)" ]; }
forget_hash_on_change() {
  local name="$1"
  shift
  "$@" || return
  rm -f "$FILONE_STATE_DIR/$name.sha256"
}
container_running() { listed "$STUB_RUNNING" "${1#filone-}"; }
wait_healthy() {
  local service
  shift 2
  for service in "$@"; do
    ! listed "$STUB_BROKEN" "$service" || die "$service is unhealthy"
  done
}
config_hash_record() {
  echo "record $1" >>"$STUB_STATE/calls"
  printf '%s\n' "$2" >"$FILONE_STATE_DIR/$1.sha256"
}
stamp_deploy_success() { echo "stamp $1" >>"$STUB_STATE/calls"; }
request_openbao_snapshot() { :; }
STUB

cat >"$HOST/pdp-gate.sh" <<'STUB'
#!/usr/bin/env bash
echo "gate $*" >>"$STUB_STATE/calls"
[[ " $STUB_GATE_FAILS " != *" $1 "* ]]
STUB
printf '#!/usr/bin/env bash\n' >"$HOST/deploy-rag.sh"
chmod +x "$HOST"/*.sh

# --- Cases -------------------------------------------------------------------

case_count=0
# deploy <description> <running> <changed> <broken> <gate fails>, each but the
# first a space-separated list. On a machine whose last deploy recorded every
# service, or with FIRST_DEPLOY=1 on one that has recorded none.
deploy() {
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  mkdir -p "$STUB_STATE"
  if [ "${FIRST_DEPLOY:-0}" -eq 0 ]; then
    for service in ingot piri-0 piri-1 piri-2; do
      echo "hash-$service" >"$STUB_STATE/apps-$service.sha256"
    done
  fi
  run_deploy "$@"
}
# The next pass on the machine of the last deploy, with the same arguments.
deploy_again() { run_deploy "$@"; }
run_deploy() {
  current="$1"
  : >"$STUB_STATE/calls"
  export STUB_STATE STUB_RUNNING="$2" STUB_CHANGED="$3" STUB_BROKEN="$4" STUB_GATE_FAILS="$5"
  status=0
  bash "$HOST/deploy-apps.sh" >"$STUB_STATE/output" 2>&1 || status=$?
}
called() { grep -qxE "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }

echo "==> a Piri that never comes up healthy"

deploy "nothing changed, everything stopped, piri-0 broken" "" "" piri-0 ""
check "tries piri-0" called "up -d --no-recreate --no-deps piri-0"
check "starts piri-1" called "up -d --no-recreate --no-deps piri-1"
check "starts piri-2" called "up -d --no-recreate --no-deps piri-2"
check "starts Ingot" called "up -d --no-recreate ingot"
check "fails" test "$status" -ne 0
check "names piri-0 in the failure" said "deployed every app but piri-0, which did not come up healthy"
check "records the Piris that came up" eval 'called "record apps-piri-1" && called "record apps-piri-2"'
check "does not record piri-0" not_called "record apps-piri-0"
check "does not stamp a success" not_called "stamp apps"

deploy "nothing changed, everything stopped, Ingot broken" "" "" ingot ""
check "starts every Piri" eval 'called "up .* piri-0" && called "up .* piri-1" && called "up .* piri-2"'
check "fails" test "$status" -ne 0
check "does not stamp a success" not_called "stamp apps"

echo "==> a rollout"

deploy "every Piri changed, piri-0 broken, piri-1 running, piri-2 stopped" \
  piri-1 "piri-0 piri-1 piri-2" piri-0 ""
check "recreates piri-0" called "up -d --force-recreate --no-deps piri-0"
check "leaves the running piri-1 alone" not_called "up .*piri-1"
check "says why piri-1 was left" said "piri-1: something changed; left running as it is because the rollout halted at piri-0"
check "recreates the stopped piri-2" called "up -d --force-recreate --no-deps piri-2"
check "starts Ingot" called "up -d --no-recreate ingot"
check "fails naming piri-0 and piri-1" said "deployed every app but piri-0 piri-1,"
check "records only piri-2" eval 'called "record apps-piri-2" && not_called "record apps-piri-[01]"'

deploy "piri-0 changed, its gate never opens" "piri-0 piri-1 piri-2" piri-0 "" piri-0
check "does not recreate piri-0" not_called "up .*piri-0"
check "starts piri-1" called "up -d --no-recreate --no-deps piri-1"
check "starts Ingot" called "up -d --no-recreate ingot"
check "fails naming piri-0" said "deployed every app but piri-0,"

deploy "every Piri changed, piri-0's gate never opens, piri-1 running, piri-2 stopped" \
  "piri-0 piri-1" "piri-0 piri-1 piri-2" "" piri-0
check "does not wait on piri-1's gate" not_called "gate piri-1"
check "leaves the running piri-1 alone" not_called "up .*piri-1"
check "recreates the stopped piri-2" called "up -d --force-recreate --no-deps piri-2"
check "starts Ingot" called "up -d --no-recreate ingot"

deploy "every Piri changed, all healthy" "piri-0 piri-1 piri-2" "piri-0 piri-1 piri-2" "" ""
for service in piri-0 piri-1 piri-2; do
  check "gates and recreates $service" \
    eval "called 'gate $service' && called 'up -d --force-recreate --no-deps $service'"
done
check "succeeds" test "$status" -eq 0
check "stamps a success" called "stamp apps"

echo "==> the pass after a failed one"

every_piri="piri-0 piri-1 piri-2"

FIRST_DEPLOY=1 STUB_UP_FAILS=ingot \
  deploy "a first deploy, Ingot does not start" "" "$every_piri" "" ""
check "fails" test "$status" -ne 0
check "records every Piri" \
  eval 'called "record apps-piri-0" && called "record apps-piri-1" && called "record apps-piri-2"'
check "does not record Ingot" not_called "record apps-ingot"
check "does not stamp a success" not_called "stamp apps"
STUB_UP_FAILS=ingot \
  deploy_again "the next pass, Ingot still does not start" "$every_piri" "" "" ""
check "takes no gate" not_called "gate .*"
check "recreates no Piri" not_called "up .*--force-recreate .*piri-.*"
check "tries Ingot again" called "up -d --force-recreate ingot"
check "fails" test "$status" -ne 0
STUB_REDEFINED=piri-1 \
  deploy_again "the pass after, piri-1's definition changed" "$every_piri" "" "" ""
check "gates and recreates piri-1" \
  eval 'called "gate piri-1" && called "up -d --force-recreate --no-deps piri-1"'
check "recreates no other Piri" not_called "up .*--force-recreate .*piri-[02]"
check "records Ingot" called "record apps-ingot"
check "succeeds" test "$status" -eq 0

FIRST_DEPLOY=1 deploy "a first deploy, Ingot unhealthy" "" "$every_piri" ingot ""
deploy_again "the next pass, Ingot healthy" "$every_piri" "" "" ""
check "recreates no Piri" not_called "up .*--force-recreate .*piri-.*"
check "stamps a success" called "stamp apps"

STUB_REDEFINED=piri-0 deploy "piri-0's definition changed, unhealthy" "$every_piri" "" piri-0 ""
STUB_REDEFINED=piri-0 deploy_again "the next pass" "$every_piri" "" "" ""
check "gates and recreates piri-0" \
  eval 'called "gate piri-0" && called "up -d --force-recreate --no-deps piri-0"'

STUB_PULL_FAILS=1 STUB_RENDERED=piri-1.pem \
  deploy "piri-1's key changed, the pull fails" "$every_piri" "" "" ""
deploy_again "the next pass" "$every_piri" "" "" ""
check "gates and recreates piri-1" \
  eval 'called "gate piri-1" && called "up -d --force-recreate --no-deps piri-1"'
check "recreates no other Piri" not_called "up .*--force-recreate .*piri-[02]"

for file in piri-base-config.toml apps.env; do
  STUB_RENDERED="$file" \
    deploy "$file changed, piri-0's gate never opens" "$every_piri" "" "" piri-0
  deploy_again "the next pass" "$every_piri" "" "" ""
  for service in $every_piri; do
    check "gates and recreates $service for $file" \
      eval "called 'gate $service' && called 'up -d --force-recreate --no-deps $service'"
  done
done

STUB_UNMOUNTED=piri-2 STUB_RENDERED=apps.env \
  deploy "apps.env changed, piri-2's volume not mounted" "$every_piri" "" "" ""
deploy_again "the next pass, piri-2's volume back" "$every_piri" "" "" ""
check "gates and recreates piri-2" \
  eval 'called "gate piri-2" && called "up -d --force-recreate --no-deps piri-2"'
check "recreates no other Piri" not_called "up .*--force-recreate .*piri-[01]"

echo "==> a machine without Postgres"

STUB_NO_POSTGRES=1 deploy "FILONE_POSTGRES=false" "" "" "" ""
check "fails" test "$status" -ne 0
check "says why" said "this machine runs without Postgres"
check "starts nothing" not_called "up .*"
check "takes no gate" not_called "gate .*"
check "stamps no success" not_called "stamp apps"

echo "==> a machine without the active role"

STUB_STANDBY=1 deploy "FILONE_ACTIVE_ROLE=true, the target stopped" "" "" "" ""
check "fails" test "$status" -ne 0
check "says why" said "does not hold the active role"
check "starts nothing" not_called "up .*"
check "stamps no success" not_called "stamp apps"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
