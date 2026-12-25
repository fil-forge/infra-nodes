#!/usr/bin/env bash
# Tests for how scripts/host/deploy-platform.sh applies a change to Alloy, run
# from any machine with bash 4.4 or later:
#
#   scripts/host/tests/deploy-platform.test.sh
#
# Covers a change to Alloy's config file alone, which is reloaded into the
# running Alloy with no gate, no stopped apps and no recreate; a change to
# Alloy's definition, which still recreates it behind the gate with the apps
# stopped; a reload Alloy refuses, which fails the deploy after the rest of
# the platform has deployed, without recording Alloy's hash; and staging's move
# to PostgreSQL 18 refused while the apps hold data, which fails the deploy
# before it changes anything. Also that the Postgres WAL archive's config is
# rendered before Postgres is recreated and again once the apps are back, and
# its base backups are synced after the deploy stamps success. And a machine
# without Postgres, which reads no Postgres password and applies a change with
# no gate and no app stopped.
#
# deploy-platform.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for OpenBao, compose and Docker, and a stub pdp-gate.sh.
# Each case sets which services changed, whether Alloy's change is to its
# config file alone, and whether Alloy refuses the reload. Every compose up,
# gate, app stop and start, reload, hash record and stamp is appended to
# $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/deploy-platform-test.XXXXXX")"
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
cp "$SCRIPTS/deploy-platform.sh" "$HOST/"

# STUB_CHANGED lists the platform services whose hash differs from the
# recorded one. STUB_ALLOY_CONFIG_ONLY, STUB_RELOAD_FAILS and
# STUB_POSTGRES_18_REFUSED and STUB_NO_POSTGRES are 1 or 0, as are
# STUB_PEER_LINK, STUB_PEER_LINK_NOT_READY and STUB_BAO_NOT_ACTIVE.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
listed() { [[ " $1 " == *" $2 "* ]]; }
filone_init() {
  FILONE_NODE=test FILONE_NODE_DIR="$STUB_STATE" FILONE_SECRETS_DIR="$STUB_STATE"
  FILONE_STATE_DIR="$STUB_STATE"
}
take_deploy_lock() { :; }
openbao_may_run() { [ "${IDLE:-0}" -eq 0 ]; }
ensure_openbao_gate() { echo "ensure openbao gate" >>"$STUB_STATE/calls"; }
require_reset_for_postgres_18() {
  echo "postgres 18 check" >>"$STUB_STATE/calls"
  [ "$STUB_POSTGRES_18_REFUSED" -eq 0 ] ||
    die "Postgres moves to the PostgreSQL 18 cluster in /var/lib/fil-one/postgresql, which holds none of the apps' data"
}
create_volume_dirs() { echo "create volume dirs" >>"$STUB_STATE/calls"; }
write_openbao_env() { echo "write openbao env" >>"$STUB_STATE/calls"; }
node_ships_telemetry() { :; }
require_configured() { :; }
bao_is_unsealed() { :; }
renew_bao_token() { :; }
renew_ingot_regionkey_token() { echo "renew region key token" >>"$STUB_STATE/calls"; }
bao_get() { echo "bao get $1 $2" >>"$STUB_STATE/calls"; echo value; }
machine_runs_postgres() { [ "$STUB_NO_POSTGRES" -eq 0 ]; }
machine_is_active() { [ "$STUB_NO_POSTGRES" -eq 0 ] && [ "${STUB_STANDBY:-0}" -eq 0 ]; }
prepare_postgres_peer_link() { echo "prepare postgres peer link" >>"$STUB_STATE/calls"; }
replication_password() { echo "replication password" >>"$STUB_STATE/calls"; echo value; }
ensure_postgres_replication_access() {
  echo "postgres replication access" >>"$STUB_STATE/calls"
  [ "${STUB_REPLICATION_ACCESS_FAILS:-0}" -eq 0 ] || die "could not edit Postgres's pg_hba.conf"
}
openbao_peer_link() { [ "$STUB_PEER_LINK" -eq 1 ]; }
require_openbao_peer_link_ready() {
  echo "peer link ready check" >>"$STUB_STATE/calls"
  [ "$STUB_PEER_LINK_NOT_READY" -eq 0 ] ||
    die "the nftables table that limits OpenBao's published ports to the peers is not loaded"
}
wait_for_bao_active() {
  echo "wait for bao active" >>"$STUB_STATE/calls"
  [ "$STUB_BAO_NOT_ACTIVE" -eq 0 ]
}
render_template() { return 1; }
mark() {
  local -n flag="$1"
  shift
  if "$@"; then flag=1; fi
}
compose_platform() {
  case "$1" in
    config) [ "$2" = --services ] && printf '%s\n' openbao postgres caddy alloy ;;
    up | pull) echo "$*" >>"$STUB_STATE/calls" ;;
  esac
}
image_differs() { return 1; }
compose_config_hash() { echo "hash-$2${3:+-$3}"; }
config_changed() { listed "$STUB_CHANGED" "${1#platform-}"; }
caddy_only_caddyfile_changed() { return 1; }
reload_caddy() { echo "reload caddy" >>"$STUB_STATE/calls"; }
alloy_only_config_changed() { [ "$STUB_ALLOY_CONFIG_ONLY" -eq 1 ]; }
reload_alloy() {
  echo "reload alloy" >>"$STUB_STATE/calls"
  if [ "$STUB_RELOAD_FAILS" -eq 1 ]; then
    echo 'ERROR: Alloy did not load the new config: unrecognized block name "bogus"' >&2
    return 1
  fi
}
piri_containers() { printf '%s\n' filone-piri-0; }
stop_apps() {
  echo "stop apps" >>"$STUB_STATE/calls"
  FILONE_STOPPED_APPS="filone-piri-0 filone-ingot"
}
start_apps() { echo "start apps" >>"$STUB_STATE/calls"; }
wait_healthy() { :; }
config_hash_record() { echo "record $1 $2" >>"$STUB_STATE/calls"; }
stamp_deploy_success() { echo "stamp $1" >>"$STUB_STATE/calls"; }
request_openbao_snapshot() { :; }
refresh_walg_config() { echo "refresh walg config" >>"$STUB_STATE/calls"; }
sync_postgres_backups() { echo "sync postgres backups" >>"$STUB_STATE/calls"; }
sync_postgres_sync_timer() { echo "sync postgres sync timer" >>"$STUB_STATE/calls"; }
STUB

cat >"$HOST/pdp-gate.sh" <<'STUB'
#!/usr/bin/env bash
echo "gate $*" >>"$STUB_STATE/calls"
STUB
chmod +x "$HOST"/*.sh

# --- Cases -------------------------------------------------------------------

case_count=0
# deploy <description> <changed> <alloy config only> <reload fails>
# [<postgres 18 refused>] [<no postgres>]
deploy() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  mkdir -p "$STUB_STATE"
  : >"$STUB_STATE/calls"
  export STUB_STATE STUB_CHANGED="$2" STUB_ALLOY_CONFIG_ONLY="$3" STUB_RELOAD_FAILS="$4" \
    STUB_POSTGRES_18_REFUSED="${5:-0}" STUB_NO_POSTGRES="${6:-0}" \
    STUB_PEER_LINK="${PEER_LINK:-0}" STUB_PEER_LINK_NOT_READY="${PEER_LINK_NOT_READY:-0}" \
    STUB_BAO_NOT_ACTIVE="${BAO_NOT_ACTIVE:-0}"
  status=0
  bash "$HOST/deploy-platform.sh" >"$STUB_STATE/output" 2>&1 || status=$?
}
called() { grep -qxE "$1" "$STUB_STATE/calls"; }
# before <first> <second>: the first call is recorded before the second.
before() {
  local first second
  first="$(grep -nxE "$1" "$STUB_STATE/calls" | head -n 1 | cut -d: -f1)"
  second="$(grep -nxE "$2" "$STUB_STATE/calls" | head -n 1 | cut -d: -f1)"
  [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}
# again_after <first> <second>: the second call is recorded again after the first.
again_after() {
  local first last
  first="$(grep -nxE "$1" "$STUB_STATE/calls" | head -n 1 | cut -d: -f1)"
  last="$(grep -nxE "$2" "$STUB_STATE/calls" | tail -n 1 | cut -d: -f1)"
  [ -n "$first" ] && [ -n "$last" ] && [ "$first" -lt "$last" ]
}
# last_before <first> <second>: the last first call is recorded before the last second.
last_before() {
  local first second
  first="$(grep -nxE "$1" "$STUB_STATE/calls" | tail -n 1 | cut -d: -f1)"
  second="$(grep -nxE "$2" "$STUB_STATE/calls" | tail -n 1 | cut -d: -f1)"
  [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}
not_called() { ! called "$1"; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }

deploy "only Alloy's config file changed" alloy 1 0
check "reloads Alloy" called "reload alloy"
check "takes no gate" not_called "gate .*"
check "stops no app" not_called "stop apps"
check "recreates nothing" not_called "up -d --force-recreate.*"
check "records Alloy's hash" called "record platform-alloy hash-alloy"
check "records Alloy's definition" called "record platform-alloy-definition hash-alloy-definition"
check "stamps success" called "stamp platform"
check "syncs the Postgres base backups after it stamps" \
  before "stamp platform" "sync postgres backups"
check "and the replication watcher's timer" before "stamp platform" "sync postgres sync timer"
check "succeeds" test "$status" -eq 0

deploy "Alloy's definition changed" alloy 0 0
check "does not reload Alloy" not_called "reload alloy"
check "takes the gate" called "gate piri-0"
check "stops the apps" called "stop apps"
check "recreates Alloy" called "up -d --force-recreate alloy"
check "starts the apps again" called "start apps"
check "records Alloy's hash" called "record platform-alloy hash-alloy"
check "succeeds" test "$status" -eq 0

deploy "Alloy refuses its new config, Postgres also changed" "alloy postgres" 1 1
check "tries the reload" called "reload alloy"
check "does not recreate Alloy" not_called "up -d --force-recreate.*alloy.*"
check "still recreates Postgres" called "up -d --force-recreate postgres"
check "records Postgres's hash" called "record platform-postgres hash-postgres"
check "renders WAL-G's config before it recreates Postgres" \
  before "refresh walg config" "up -d --force-recreate postgres"
check "does not record Alloy's hash" not_called "record platform-alloy .*"
check "does not record Alloy's definition" not_called "record platform-alloy-definition .*"
check "stamps no success" not_called "stamp platform"
check "fails" test "$status" -ne 0
check "passes on Alloy's error" said 'unrecognized block name "bogus"'

deploy "the move to PostgreSQL 18 waits for an app reset" postgres 0 0 1
check "asks whether Postgres may move" called "postgres 18 check"
check "reads no secret and creates no directory" \
  not_called "(write openbao env|create volume dirs)"
check "pulls nothing" not_called "pull .*"
check "starts nothing" not_called "up .*"
check "takes no gate" not_called "gate .*"
check "stops no app" not_called "stop apps"
check "records no hash" not_called "record .*"
check "stamps no success" not_called "stamp platform"
check "fails" test "$status" -ne 0
check "says why" said "which holds none of the apps' data"

deploy "Postgres changed, the move to PostgreSQL 18 allowed" postgres 0 0 0
check "asks whether Postgres may move" called "postgres 18 check"
check "recreates Postgres behind the gate" called "gate piri-0"
check "recreates Postgres" called "up -d --force-recreate postgres"
check "renders WAL-G's config again once the apps are back" \
  again_after "start apps" "refresh walg config"
check "renders it before it syncs the base backups, which read it" \
  last_before "refresh walg config" "sync postgres backups"
check "succeeds" test "$status" -eq 0

deploy "Postgres changed, on a node whose standby replicates from it" postgres 0 0 0
check "loads the firewall and copies the key before it starts anything" \
  before "prepare postgres peer link" "up -d --no-recreate openbao"
check "reads the replication password, for postgres-init" called "replication password"
check "admits the node's machines to replicate once Postgres is back" \
  before "up -d --force-recreate postgres" "postgres replication access"
check "after the apps are back, so a failure leaves none stopped" \
  before "start apps" "postgres replication access"
check "succeeds" test "$status" -eq 0

export STUB_REPLICATION_ACCESS_FAILS=1
deploy "Postgres changed, and its pg_hba.conf cannot be edited" postgres 0 0 0
check "records Postgres's hash, so the next pass does not recreate it" \
  called "record platform-postgres hash-postgres"
check "stamps no success" not_called "stamp platform"
check "fails" test "$status" -ne 0
check "says why" said "could not edit Postgres's pg_hba.conf"
export STUB_REPLICATION_ACCESS_FAILS=0

deploy "a machine without Postgres, OpenBao changed" openbao 0 0 0 1
check "reads no Postgres password" not_called "bao get postgres .*"
check "nor the replication password" not_called "replication password"
check "prepares no Postgres peer link" not_called "prepare postgres peer link"
check "edits no pg_hba.conf" not_called "postgres replication access"
check "renews no region-key token, which only Ingot needs" not_called "renew region key token"
check "reads the Grafana push token" called "bao get external grafana_push_token"
check "takes no gate" not_called "gate .*"
check "stops no app" not_called "stop apps"
check "recreates OpenBao" called "up -d --force-recreate openbao"
check "records OpenBao's hash" called "record platform-openbao hash-openbao"
check "stamps success" called "stamp platform"
check "succeeds" test "$status" -eq 0

export STUB_STANDBY=1
deploy "a standby, Postgres changed" postgres 0 0
check "takes no gate: no Piri proves here" not_called "gate .*"
check "stops no app" not_called "stop apps"
check "recreates Postgres" called "up -d --force-recreate postgres"
check "renews no region-key token, which only Ingot needs" not_called "renew region key token"
check "reads the admin password" called "bao get postgres admin_password"
check "succeeds" test "$status" -eq 0
export STUB_STANDBY=0

deploy "a machine with Postgres, nothing changed" "" 0 0
check "reads the admin password" called "bao get postgres admin_password"
check "renews the region-key token" called "renew region key token"
check "succeeds" test "$status" -eq 0

PEER_LINK=1
deploy "on the peer link, OpenBao changed" openbao 0 0
check "checks the peer link before it starts OpenBao" \
  before "peer link ready check" "up -d --no-recreate openbao"
check "recreates OpenBao" called "up -d --force-recreate openbao"
check "waits for OpenBao to be active before it starts the apps" \
  before "wait for bao active" "start apps"
check "and after it recreates OpenBao" \
  before "up -d --force-recreate openbao" "wait for bao active"
check "succeeds" test "$status" -eq 0

deploy "on the peer link, only Postgres changed" postgres 0 0
check "does not wait for OpenBao" not_called "wait for bao active"
check "succeeds" test "$status" -eq 0

PEER_LINK_NOT_READY=1
deploy "on the peer link without the firewall table" openbao 0 0
check "starts nothing" not_called "up .*"
check "takes no gate" not_called "gate .*"
check "stops no app" not_called "stop apps"
check "fails" test "$status" -ne 0
check "says why" said "is not loaded"
PEER_LINK_NOT_READY=0

BAO_NOT_ACTIVE=1
deploy "on the peer link, OpenBao does not become active" openbao 0 0
check "starts the apps again" called "start apps"
check "records no hash" not_called "record .*"
check "fails" test "$status" -ne 0
check "says why" said "has not become active within 90 seconds"
BAO_NOT_ACTIVE=0
PEER_LINK=0

export IDLE=1
deploy "an idle machine" openbao 0 0
check "fails" test "$status" -ne 0
check "says why" said "this machine is idle"
check "starts nothing" not_called "up .*"
check "stops no app" not_called "stop apps"
IDLE=0

deploy "off the peer link, OpenBao changed" openbao 0 0
check "opens OpenBao's gate before it starts OpenBao" \
  before "ensure openbao gate" "up -d --no-recreate openbao"
check "does not wait for OpenBao to be active" not_called "wait for bao active"
check "succeeds" test "$status" -eq 0

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "all passed"
