#!/usr/bin/env bash
# Tests for scripts/host/deploy-compat.sh, run from any machine:
#
#   scripts/host/tests/deploy-compat.test.sh
#
# Covers the project switched off (a running server drained, then stopped and
# removed, and its deploy forgotten), a setting left a placeholder, a first
# deploy (secrets rendered from OpenBao, the private image pulled, both
# PgBouncers healthy before the server starts, the server pointed at them), a
# pass with nothing changed, a new server pin (the running server drained before
# it is recreated), and a drain that fails (the server restarted, not recreated, and the
# retry marker kept). For the routers: the server deployed without them while
# they are unconfigured, their secrets, pull and start after the server once
# they are, addresses that clash, a new certificate, and routers left from
# before removed once they are unconfigured.
#
# deploy-compat.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for OpenBao, compose and the rendering. docker, install
# and chown are stubs first on PATH. Every render, write, pull, drain, stop,
# removal, compose up, health wait and hash record is appended to
# $STUB_STATE/calls in the order the script makes it.
#
# Plain bash 4.4 or later.
set -euo pipefail

for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/deploy-compat-test.XXXXXX")"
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
cp "$SCRIPTS/deploy-compat.sh" "$HOST/"

# STUB_ENABLED is COMPAT_ENABLED. STUB_PLACEHOLDER=1 leaves a setting a
# placeholder. STUB_RUNNING=1 has the server running, with containers in the
# project. STUB_IMAGE_MISSING=1 has the host lack the server's image.
# STUB_NEW_PIN=1 has the server's running image differ from its pin.
# STUB_DRAIN_FAILS=1 has the drain exit 2. STUB_RENDERED lists the files whose
# render writes a change. STUB_ROUTERS=1 configures the routers;
# STUB_BAD_ADDRESSES=1 has their addresses refused. STUB_ROUTERS_LEFT=1 has
# router containers in the project. STUB_SERVER_UNHEALTHY=1 fails the server's
# health wait. STUB_NO_ROUTER_ROLE=1 leaves the routers' role's password out of
# OpenBao.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
listed() { [[ " $1 " == *" $2 "* ]]; }
log() { echo "$*" >>"$STUB_STATE/calls"; }
filone_init() {
  FILONE_NODE=test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_SECRETS_DIR="$STUB_STATE/secrets"
  FILONE_STATE_DIR="$STUB_STATE/state" FILONE_REVISIONS_DIR="$STUB_STATE/state/revisions"
  FILONE_BAO_MOUNT=filone IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=ab
  COMPAT_ENABLED="$STUB_ENABLED" COMPAT_SUBNET=10.9.0.0/24
  COMPAT_STORAGE_PUBLIC_ADDRESS=192.0.2.10 COMPAT_FETCH_PUBLIC_ADDRESS=192.0.2.11
  CADDY_BIND_ADDRESS=192.0.2.1
}
COMPAT_ROUTERS=(compat-router-storage compat-router-fetch)
compat_router_placeholders() { [ "${STUB_ROUTERS:-0}" = 1 ] || echo COMPAT_ROUTER_IMAGE; }
compat_public_addresses_valid() {
  [ "${STUB_BAD_ADDRESSES:-0}" != 1 ] || { echo "both are $1"; return 1; }
}
take_deploy_lock() { :; }
bao_is_unsealed() { :; }
is_mount_root() { [ "${STUB_DATA_UNMOUNTED:-0}" != 1 ]; }
ESTATE_BUCKETS_BAO_FIELD=buckets
bao_has() { [ "$2" = db_password_router ] && [ "${STUB_NO_ROUTER_ROLE:-0}" != 1 ]; }
bao_get() {
  log "bao $1#$2"
  case "$2" in
    ledger_dsn) echo 'host=ledger.example dbname=pandora user=pandora_storage_server sslmode=verify-full' ;;
    accounts_dsn) echo 'host=accounts.example dbname=pandora' ;;
    db_password_storage_server) echo storage-password ;;
    db_password_router) echo router-password ;;
    *) echo value ;;
  esac
}
compat_defined() { :; }
compat_enabled() { [ "${COMPAT_ENABLED:-}" = true ]; }
compat_placeholders() { [ "${STUB_PLACEHOLDER:-0}" != 1 ] || echo COMPAT_DATA_CENTER_NAME; }
digest="sha256:$(printf 'a%.0s' {1..64})"
compat_pin() {
  case "$1" in
    COMPAT_SERVER_IMAGE) echo "registry.example/fork-server:v1@$digest" ;;
    COMPAT_PGBOUNCER_IMAGE) echo "registry.example/pgbouncer:1@$digest" ;;
    COMPAT_ROUTER_IMAGE) echo "registry.example/ist1-router:v1@$digest" ;;
  esac
}
compat_containers() { [ "${STUB_RUNNING:-0}" != 1 ] || printf '%s\n' id-server id-pgbouncer; }
container_running() { [ "$1" = filone-compat-server ] && [ "${STUB_RUNNING:-0}" = 1 ]; }
import_recovery_key_is_hex() { :; }
compat_addresses() { printf '%s\n' 10.9.0.254 10.9.0.253; }
import_pgpass_line() { echo line; }
ledger_dsn_has_password() { return 1; }
import_ledger_fields_export() {
  export LEDGER_HOST=ledger.example LEDGER_PORT=5432 LEDGER_DBNAME=pandora \
    LEDGER_USER=pandora_storage_server LEDGER_CONNECT_TIMEOUT=10 LEDGER_APPLICATION_NAME= \
    LEDGER_CONNECT_QUERY=
}
accounts_fields_export() {
  export ACCOUNTS_HOST=accounts.example ACCOUNTS_PORT=5432 ACCOUNTS_DBNAME=pandora ACCOUNTS_CONNECT_TIMEOUT=10
}
import_pgbouncer_auth_line() { echo "\"$1\" \"$2\""; }
rendered() { listed "${STUB_RENDERED:-}" "$(basename "$1")"; }
write_secret_file() {
  log "write $(basename "$(dirname "$1")")/$(basename "$1")"
  printf '%s' "$2" >"$1"
  rendered "$1"
}
render_template() {
  case "$(basename "$2")" in
    compat.env) log "render compat.env ledger=$COMPAT_LEDGER_DSN" ;;
    pgbouncer.ini) log "render $(basename "$(dirname "$2")")/pgbouncer.ini" ;;
  esac
  touch "$2"
  rendered "$2"
}
import_site_secret_file() {
  log "site-secret $1"
  rendered "$2"
}
mark() {
  local flag="$1"
  shift
  if "$@"; then eval "$flag=1"; fi
}
compose_compat() {
  case "$1" in
    # Both routers at once is the removal's listing; one service is deploy_one's.
    ps)
      if [ "$#" -gt 3 ]; then
        [ "${STUB_ROUTERS_LEFT:-0}" != 1 ] || printf '%s\n' id-router-storage id-router-fetch
      else
        echo "id-$3"
      fi ;;
    up) log "compose $*"; log "addresses ${COMPAT_SERVER_ADDRESS:-} ${COMPAT_PGBOUNCER_ADDRESS:-}" ;;
    pull | rm) log "compose $*" ;;
  esac
}
image_differs() { [ "$2" = compat-server ] && [ "${STUB_NEW_PIN:-0}" = 1 ]; }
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
unhealthy_containers() { :; }
wait_healthy() {
  [ "$3" != compat-server ] || [ "${STUB_SERVER_UNHEALTHY:-0}" != 1 ] || die "compat-server is unhealthy"
  log "healthy $3"
}
stamp_deploy_success() { log "stamp $1"; }
STUB

cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
log() { echo "$*" >>"$STUB_STATE/calls"; }
case "$1" in
  image) [ "${STUB_IMAGE_MISSING:-0}" != 1 ] ;;
  login) cat >/dev/null; log "login $2" ;;
  pull) log "pull ${*: -1}" ;;
  exec)
    log "drain $2"
    [ "${STUB_DRAIN_FAILS:-0}" != 1 ] || exit 2 ;;
  stop | rm | restart) log "$*" ;;
  network)
    case "$2" in
      inspect)
        [ "${STUB_RUNNING:-0}" = 1 ] || exit 1
        [ "$3" != -f ] || echo "${STUB_NETWORK_SUBNET:-$COMPAT_SUBNET}" ;;
      rm) log "network rm $3" ;;
    esac ;;
  *) echo "unexpected docker $*" >&2; exit 2 ;;
esac
STUB
# shellcheck disable=SC2016 # the stub's own text, expanded when it runs
printf '#!/usr/bin/env bash\necho "install $*" >>"$STUB_STATE/calls"\n[ "$1" != -d ] || mkdir -p "${@: -1}" 2>/dev/null || true\n' >"$BIN/install"
# shellcheck disable=SC2016 # the stub's own text, expanded when it runs
printf '#!/usr/bin/env bash\necho "chown $*" >>"$STUB_STATE/calls"\n' >"$BIN/chown"
chmod +x "$HOST"/*.sh "$BIN"/*

# --- Cases -------------------------------------------------------------------

case_count=0
# deploy <description> <enabled> [recorded hash...]: run the script with the
# named services' current hashes already recorded, as after a deploy.
deploy() {
  current="$1"
  local enabled="$2" name
  shift 2
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  # A router directory left from an earlier deploy, which a deploy without the
  # routers removes.
  mkdir -p "$STUB_STATE/node" "$STUB_STATE/secrets/compat/server" "$STUB_STATE/secrets/compat/router" \
    "$STUB_STATE/state/revisions" \
    "$STUB_STATE/state/deploys" "$STUB_STATE/data"
  export COMPAT_DATA_DIR="$STUB_STATE/data"
  # What an earlier deploy recorded, so a case can see it forgotten.
  echo rev >"$STUB_STATE/state/revisions/compat"
  echo 1 >"$STUB_STATE/state/deploys/compat"
  for name in "$@"; do
    echo "hash-${name#compat-}" >"$STUB_STATE/state/$name.sha256"
  done
  : >"$STUB_STATE/calls"
  export STUB_STATE STUB_ENABLED="$enabled"
  status=0
  PATH="$BIN:$PATH" bash "$HOST/deploy-compat.sh" >"$STUB_STATE/output" 2>&1 || status=$?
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
lacks() { ! grep -qF -- "$1" "$2"; } # lacks <text> <file>
ALL=(compat-compat-pgbouncer compat-compat-ledger-pgbouncer compat-compat-server)
ROUTERS=(compat-compat-router-storage compat-compat-router-fetch)

echo "==> switched off"

export STUB_RUNNING=1
deploy "switched off with the server running" "" "${ALL[@]}"
unset STUB_RUNNING
check "succeeds" test "$status" -eq 0
check "says why" said "COMPAT_ENABLED is not true"
check "drains the server before stopping it" before '^drain filone-compat-server$' '^stop '
check "stops the server with time for its commits" called '^stop -t 960 filone-compat-server$'
check "removes the project's containers" called '^rm -f id-server id-pgbouncer$'
check "removes the project's network" called '^network rm filone-compat$'
check "removes the rendered secrets" test ! -e "$STUB_STATE/secrets/compat"
check "forgets the deploy" test ! -e "$STUB_STATE/state/revisions/compat"
check "forgets the deploy's timestamp" test ! -e "$STUB_STATE/state/deploys/compat"
check "reads no secret" not_called '^bao '
check "starts nothing" not_called ' up '

export STUB_RUNNING=1 STUB_DRAIN_FAILS=1
deploy "switched off, and the drain fails" "" "${ALL[@]}"
unset STUB_RUNNING STUB_DRAIN_FAILS
check "fails" test "$status" -ne 0
check "leaves the server running" not_called '^stop '
check "warns as the observability doc's query expects" said "WARNING: the compatibility server could not be switched off"
check "restarts it, so its daemons serve again" called '^restart -t 960 filone-compat-server$'
check "removes nothing" not_called '^rm '

echo "==> placeholders"

export STUB_PLACEHOLDER=1
deploy "a setting still a placeholder" true
unset STUB_PLACEHOLDER
check "succeeds" test "$status" -eq 0
check "says which" said "COMPAT_DATA_CENTER_NAME"
check "reads no secret" not_called '^bao '
check "starts nothing" not_called ' up '
check "leaves no retry" test ! -e "$STUB_STATE/state/compat-retry"

echo "==> first deploy"

export STUB_IMAGE_MISSING=1
deploy "nothing deployed yet" true
unset STUB_IMAGE_MISSING
check "succeeds" test "$status" -eq 0
check "takes the site secret from the import service" \
  called '^site-secret filone/import-service#site_secret$'
check "points the server at the ledger's PgBouncer, without TLS on the local hop" \
  called '^render compat.env ledger=host=compat-ledger-pgbouncer port=6432 dbname=pandora user=pandora_storage_server sslmode=disable connect_timeout=10$'
check "renders the account database's PgBouncer" called '^render pgbouncer/pgbouncer.ini$'
check "renders the ledger's PgBouncer" called '^render ledger-pgbouncer/pgbouncer.ini$'
check "writes both of the account database's roles into its PgBouncer's auth file" \
  called '^write pgbouncer/userlist.txt$'
check "pulls the private image with a login" before '^login registry.example$' '^pull registry.example/fork-server:v1@'
check "waits for the account database's PgBouncer before starting the server" \
  before '^healthy compat-pgbouncer$' ' up .* compat-server$'
check "waits for the ledger's PgBouncer before starting the server" \
  before '^healthy compat-ledger-pgbouncer$' ' up .* compat-server$'
check "drains nothing, with no server running" not_called '^drain '
check "records the server once it is healthy" before '^healthy compat-server$' '^record compat-compat-server$'
check "stamps the deploy" called '^stamp compat$'
check "leaves no retry" test ! -e "$STUB_STATE/state/compat-retry"
check "gives the data directory to the shards' user before starting the server" \
  before '^chown 10001:10001 .*/data$' ' up .* compat-server$'
check "starts the services on the fixed addresses from COMPAT_SUBNET" \
  called '^addresses 10.9.0.254 10.9.0.253$'
check "says the routers are not configured" said "the server runs without them"
check "reads none of the routers' secrets" not_called '^bao compat#router_'
check "starts no router" not_called 'compat-router'
check "leaves no router secrets" test ! -e "$STUB_STATE/secrets/compat/router"

export STUB_ROUTERS=1 STUB_IMAGE_MISSING=1
deploy "nothing deployed yet, the routers configured" true
unset STUB_ROUTERS STUB_IMAGE_MISSING
check "succeeds" test "$status" -eq 0
check "renders the routers' certificate" called '^write router/cert.pem$'
check "renders its key" called '^write router/key.pem$'
check "renders the database password their lookups use" called '^write router/db-password$'
check "gives them their read-only role's password" \
  grep -qx router-password "$STUB_STATE/secrets/compat/router/db-password"
check "has PgBouncer let their role in" \
  grep -qx '"ist1_router_reader" "router-password"' "$STUB_STATE/secrets/compat/pgbouncer/userlist.txt"
check "gives the routers' files to their user" called '^chown 10001:10001 .*/router/cert.pem'
check "logs in once for both private images" test "$(grep -c '^login ' "$STUB_STATE/calls")" -eq 1
check "pulls the routers' image" called '^pull registry.example/ist1-router:v1@'
check "starts the storage router once the server is healthy" \
  before '^healthy compat-server$' ' up .* compat-router-storage$'
check "starts the fetch router once the server is healthy" \
  before '^healthy compat-server$' ' up .* compat-router-fetch$'
check "records both routers once they are healthy" \
  before '^healthy compat-router-fetch$' '^record compat-compat-router-fetch$'
check "stamps the deploy after the routers" before '^healthy compat-router-fetch$' '^stamp compat$'

export STUB_ROUTERS=1 STUB_BAD_ADDRESSES=1
deploy "the routers' addresses refused" true
unset STUB_ROUTERS STUB_BAD_ADDRESSES
check "fails" test "$status" -ne 0
check "says why" said "the routers' addresses in nodes/test/node.env: both are 192.0.2.10"
check "reads no secret" not_called '^bao '
check "starts nothing" not_called ' up '
check "keeps the retry" test -e "$STUB_STATE/state/compat-retry"

export STUB_ROUTERS=1 STUB_NO_ROUTER_ROLE=1
deploy "the routers configured, their role's password not in OpenBao" true
unset STUB_ROUTERS STUB_NO_ROUTER_ROLE
check "fails" test "$status" -ne 0
check "says which field is missing" said "compat#db_password_router"
check "starts nothing" not_called ' up '
check "renders no router secret" not_called '^write router/'

export STUB_NO_ROUTER_ROLE=1
deploy "no routers, their role's password not in OpenBao" true
unset STUB_NO_ROUTER_ROLE
check "succeeds" test "$status" -eq 0
check "leaves their role out of PgBouncer" \
  lacks ist1_router_reader "$STUB_STATE/secrets/compat/pgbouncer/userlist.txt"
check "keeps the server's roles in PgBouncer" \
  grep -qx '"pandora_storage_server" "storage-password"' "$STUB_STATE/secrets/compat/pgbouncer/userlist.txt"

export STUB_RUNNING=1 STUB_NETWORK_SUBNET=10.8.0.0/24
deploy "the network left on another subnet" true "${ALL[@]}"
unset STUB_RUNNING STUB_NETWORK_SUBNET
check "fails" test "$status" -ne 0
check "says which subnet the network has" said "has the subnet 10.8.0.0/24"
check "drains nothing" not_called '^drain '
check "starts nothing" not_called ' up '
check "keeps the retry" test -e "$STUB_STATE/state/compat-retry"

export STUB_DATA_UNMOUNTED=1
deploy "the data directory not mounted" true
unset STUB_DATA_UNMOUNTED
check "fails" test "$status" -ne 0
check "says why" said "is not a mount point"
check "starts nothing" not_called ' up '
check "keeps the retry" test -e "$STUB_STATE/state/compat-retry"

echo "==> later deploys"

export STUB_RUNNING=1
deploy "nothing changed" true "${ALL[@]}"
unset STUB_RUNNING
check "succeeds" test "$status" -eq 0
check "pulls nothing" not_called '^login '
check "drains nothing" not_called '^drain '
check "recreates nothing" not_called '--force-recreate'
check "starts the server as it is" called '^compose up -d --no-recreate --no-deps compat-server$'

export STUB_RUNNING=1 STUB_NEW_PIN=1
deploy "a new server pin" true "${ALL[@]}"
unset STUB_RUNNING STUB_NEW_PIN
check "succeeds" test "$status" -eq 0
check "drains the running server before recreating it" \
  before '^drain filone-compat-server$' '^compose up -d --force-recreate --no-deps compat-server$'
check "leaves the PgBouncers as they are" \
  called '^compose up -d --no-recreate --no-deps compat-pgbouncer$'

export STUB_RUNNING=1 STUB_ROUTERS=1 STUB_RENDERED=cert.pem
deploy "a new router certificate" true "${ALL[@]}" "${ROUTERS[@]}"
unset STUB_RUNNING STUB_ROUTERS STUB_RENDERED
check "succeeds" test "$status" -eq 0
check "recreates the storage router" called '^compose up -d --force-recreate --no-deps compat-router-storage$'
check "recreates the fetch router" called '^compose up -d --force-recreate --no-deps compat-router-fetch$'
check "leaves the server as it is" called '^compose up -d --no-recreate --no-deps compat-server$'
check "drains nothing" not_called '^drain '

export STUB_RUNNING=1 STUB_ROUTERS=1 STUB_RENDERED=cert.pem STUB_SERVER_UNHEALTHY=1
deploy "a new router certificate, and the server unhealthy" true "${ALL[@]}" "${ROUTERS[@]}"
unset STUB_RUNNING STUB_ROUTERS STUB_RENDERED STUB_SERVER_UNHEALTHY
check "fails" test "$status" -ne 0
check "starts no router" not_called ' up .* compat-router-'
check "leaves the storage router marked changed for the next pass" \
  test ! -e "$STUB_STATE/state/compat-compat-router-storage.sha256"
check "and the fetch router" test ! -e "$STUB_STATE/state/compat-compat-router-fetch.sha256"

export STUB_RUNNING=1 STUB_ROUTERS_LEFT=1
deploy "routers left, no longer configured" true "${ALL[@]}" "${ROUTERS[@]}"
unset STUB_RUNNING STUB_ROUTERS_LEFT
check "succeeds" test "$status" -eq 0
check "removes both routers" called '^compose rm --stop --force compat-router-storage compat-router-fetch$'
check "forgets their deploys" test ! -e "$STUB_STATE/state/compat-compat-router-storage.sha256"
check "removes their secrets" test ! -e "$STUB_STATE/secrets/compat/router"
check "leaves the server as it is" called '^compose up -d --no-recreate --no-deps compat-server$'

export STUB_RUNNING=1 STUB_NEW_PIN=1 STUB_DRAIN_FAILS=1
deploy "a new server pin, and the drain fails" true "${ALL[@]}"
unset STUB_RUNNING STUB_NEW_PIN STUB_DRAIN_FAILS
check "fails" test "$status" -ne 0
check "says why" said "the drain failed"
check "does not recreate the server" not_called '--force-recreate --no-deps compat-server$'
check "restarts it, so its daemons serve again" called '^restart -t 960 filone-compat-server$'
check "keeps the retry" test -e "$STUB_STATE/state/compat-retry"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
