#!/usr/bin/env bash
# Tests for the replica mode of scripts/host/deploy-import.sh, run from any
# machine:
#
#   scripts/host/tests/deploy-import.test.sh
#
# Covers the order of a replica deploy (PgBouncer, then the replicas, then the
# load balancer, each healthy before the next starts), the load balancer's
# bind created only after the firewall table, PgBouncer's rendered pool, files
# and the replicas' DSN, an image that keeps its state in memory, a
# replica count out of range, a changed PgBouncer config, one unhealthy
# replica restarted alone, a PgBouncer that never turns healthy, the switch
# back to one process (the load balancer and PgBouncer removed before the
# service starts, and their directories on the tmpfs with them), one unhealthy
# process recreated as before, the bucket list rendered from OpenBao, refused
# when the service would refuse it, and removed when OpenBao has none, and
# settings set back to a placeholder.
#
# deploy-import.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for OpenBao, compose and the rendering, and a stub
# import-firewall.sh. docker, install and chown are stubs first on PATH. Every
# firewall load, compose up and pull, health wait, hash record, render,
# install, chown, restart and container removal is appended to
# $STUB_STATE/calls in the order the script makes it.
#
# Plain bash 4.4 or later.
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

# STUB_REPLICAS is IMPORT_SERVICE_REPLICAS. STUB_BUCKETS is OpenBao's
# import-service#buckets, absent when empty, and STUB_OLD_BUCKETS=1 leaves a
# list an earlier deploy rendered. STUB_RENDERED lists the files
# whose render writes a change. STUB_IN_MEMORY=1 is an image without the
# stateless label. STUB_BROKEN lists services that never turn healthy, and
# STUB_UNHEALTHY containers Docker reports unhealthy. STUB_PLACEHOLDER=1 leaves
# a setting a placeholder.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
listed() { [[ " $1 " == *" $2 "* ]]; }
log() { echo "$*" >>"$STUB_STATE/calls"; }
filone_init() {
  FILONE_NODE=test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_SECRETS_DIR="$STUB_STATE/secrets"
  FILONE_STATE_DIR="$STUB_STATE/state" FILONE_BAO_MOUNT=filone
  IMPORT_SERVICE_PORT=8443 IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=ab
  IMPORT_SERVICE_REPLICAS="$STUB_REPLICAS"
}
take_deploy_lock() { :; }
bao_is_unsealed() { :; }
ESTATE_BUCKETS_BAO_FIELD=buckets
bao_has() { [ "$2" != buckets ] || [ -n "${STUB_BUCKETS:-}" ]; }
bao_get() {
  case "$2" in
    ledger_dsn) echo 'host=db.example dbname=ledger user=import sslmode=verify-full' ;;
    buckets) printf '%s' "$STUB_BUCKETS" ;;
    *) echo value ;;
  esac
}
import_service_placeholders() {
  [ "${STUB_PLACEHOLDER:-0}" != 1 ] || echo IMPORT_SERVICE_LEASE_HOLDER
}
digest="sha256:$(printf 'a%.0s' {1..64})"
apps_pin() {
  case "$1" in
    IMPORT_LB_IMAGE) echo "haproxy:3.2-alpine@$digest" ;;
    IMPORT_PGBOUNCER_IMAGE) echo "registry.example/pgbouncer:1@$digest" ;;
  esac
}
import_service_image() { echo "registry.example/import:v1@$digest"; }
import_recovery_key_is_hex() { :; }
import_service_address() { echo 172.30.0.250; }
import_pgpass_line() { echo line; }
ledger_dsn_has_password() { return 1; }
import_service_replicas() {
  [ -n "$1" ] || return 0
  [[ "$1" =~ ^[0-9]+$ ]] && [ "$1" -ge 2 ] && [ "$1" -le 16 ] || return 1
  echo "$1"
}
import_ledger_fields_export() {
  export LEDGER_HOST=db.example LEDGER_PORT=5432 LEDGER_DBNAME=ledger LEDGER_USER=import \
    LEDGER_CONNECT_TIMEOUT=10 LEDGER_APPLICATION_NAME= LEDGER_CONNECT_QUERY=
}
import_pgbouncer_pool_export() {
  export IMPORT_PGBOUNCER_POOL="pool-for-$1" IMPORT_PGBOUNCER_CLIENTS="clients-for-$1"
}
import_pgbouncer_auth_line() { echo "\"$1\" \"$2\""; }
import_image_is_stateless() {
  log "image-check $1"
  [ "${STUB_IN_MEMORY:-0}" != 1 ]
}
rendered() { listed "${STUB_RENDERED:-}" "$(basename "$1")"; }
write_secret_file() {
  log "write $(basename "$1")"
  printf '%s' "$2" >"$1"
  rendered "$1"
}
render_template() {
  case "$(basename "$2")" in
    pgbouncer.ini)
      log "render pgbouncer.ini pool=$IMPORT_PGBOUNCER_POOL clients=$IMPORT_PGBOUNCER_CLIENTS db=$LEDGER_DBNAME" ;;
    import-service.env)
      log "render import-service.env dsn=$IMPORT_SERVICE_LEDGER_DSN"
      log "render import-service.env buckets_file=$IMPORT_SERVICE_S3_BUCKETS_FILE" ;;
  esac
  touch "$2"
  rendered "$2"
}
import_site_secret_file() { rendered "$3"; }
import_service_remove() { log "remove $1"; }
import_service_remove_replicas() { log "remove replicas"; }
mark() {
  local flag="$1"
  shift
  if "$@"; then eval "$flag=1"; fi
}
compose_apps() {
  local args="$*"
  while [ "${1:-}" = -f ]; do shift 2; done
  case "$1" in
    ps)
      if [ "$3" = import-service ] && [[ "$args" == *import-replicas.yml* ]]; then
        printf '%s\n' id-import-service-1 id-import-service-2
      else
        echo "id-$3"
      fi ;;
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
wait_healthy() {
  local service="$3"
  ! listed "${STUB_BROKEN:-}" "$service" || die "$service is unhealthy"
  log "healthy $service"
}
STUB

# The real health check and restart, shared with reconcile.sh, so a replica is
# found unhealthy and restarted as on a node, against the docker stub below.
sed -n -e '/^unhealthy_containers() {/,/^}/p' -e '/^restart_unhealthy() {/,/^}/p' \
  "$SCRIPTS/lib.sh" >>"$HOST/lib.sh"
# The real check of a bucket list, so a list the service would refuse stops the
# deploy as on a node.
sed -n '/^bucket_list_valid() {/,/^}/p' "$SCRIPTS/lib/estate.sh" >>"$HOST/lib.sh"

# shellcheck disable=SC2016 # the stub's own text, expanded when it runs
printf '#!/usr/bin/env bash\necho firewall >>"$STUB_STATE/calls"\n' >"$HOST/import-firewall.sh"

cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "compose --project-directory") echo import-service ;;
  "network inspect")
    echo "network-inspect" >>"$STUB_STATE/calls"
    case "$*" in *Subnet*) echo 172.30.0.0/16 ;; esac ;;
  "image inspect") exit 0 ;;
  "inspect --type")
    if [[ " ${STUB_UNHEALTHY:-} " == *" ${*: -1} "* ]]; then
      echo "running unhealthy"
    else
      echo "running healthy"
    fi ;;
  "restart "*) echo "restart $2" >>"$STUB_STATE/calls" ;;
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
# deploy <description> <replicas> [recorded hash...]: run the script with the
# named services' current hashes already recorded, as after a deploy.
deploy() {
  current="$1"
  local replicas="$2" name
  shift 2
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  # The load balancer's and PgBouncer's directories, as a replica deploy left
  # them, so a case can see them removed.
  mkdir -p "$STUB_STATE/node" "$STUB_STATE/secrets/import-service" "$STUB_STATE/state" \
    "$STUB_STATE/secrets/import-lb" "$STUB_STATE/secrets/import-pgbouncer"
  touch "$STUB_STATE/secrets/apps.env"
  # A list an earlier deploy rendered.
  [ -z "${STUB_OLD_BUCKETS:-}" ] || touch "$STUB_STATE/secrets/import-service/buckets"
  for name in "$@"; do
    echo "hash-${name#apps-}" >"$STUB_STATE/state/$name.sha256"
  done
  : >"$STUB_STATE/calls"
  export STUB_STATE STUB_REPLICAS="$replicas"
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
REPLICAS_FILE='-f [^ ]*/import-replicas.yml'
ALL=(apps-import-service apps-import-lb apps-import-pgbouncer)

echo "==> replicas"

deploy "two replicas, nothing changed" 2 "${ALL[@]}"
check "succeeds" test "$status" -eq 0
check "asks the image whether it keeps its state in the ledger before starting anything" \
  before '^image-check registry.example/import:v1@' '^compose .* up '
check "sizes PgBouncer's pool by the replica count" \
  called '^render pgbouncer.ini pool=pool-for-2 clients=clients-for-2 db=ledger$'
check "writes PgBouncer's auth file" called '^write userlist.txt$'
check "gives PgBouncer's config and auth file to its user" \
  called '^chown 998:996 [^ ]*/import-pgbouncer/pgbouncer.ini [^ ]*/import-pgbouncer/userlist.txt$'
check "creates the load balancer's bind only after loading the firewall table" \
  before '^firewall$' '^install -d -m 0555 [^ ]*/secrets/import-lb$'
check "points the replicas at PgBouncer, without TLS on the local hop" \
  called '^render import-service.env dsn=host=import-pgbouncer port=6432 dbname=ledger user=import sslmode=disable connect_timeout=10$'
check "derives no fixed address" not_called '^network-inspect$'
check "starts PgBouncer with the replica file" \
  called "^compose .*$REPLICAS_FILE up -d --no-recreate --no-deps import-pgbouncer$"
check "waits for PgBouncer before starting the replicas" \
  before '^healthy import-pgbouncer$' ' up .* import-service$'
check "starts the replicas with the replica file" \
  called "^compose .*$REPLICAS_FILE up -d --no-recreate --no-deps import-service$"
check "waits for the replicas before starting the load balancer" \
  before '^healthy import-service$' ' up .* import-lb$'
check "records the replicas before starting the load balancer" \
  before '^record apps-import-service$' ' up .* import-lb$'
check "starts the load balancer with the replica file" \
  called "^compose .*$REPLICAS_FILE up -d --no-recreate --no-deps import-lb$"
check "records the load balancer once it is healthy" \
  before '^healthy import-lb$' '^record apps-import-lb$'
check "restarts nothing" not_called '^restart '
check "removes nothing" not_called '^remove '
check "leaves no retry" test ! -e "$STUB_STATE/state/import-retry"

export STUB_IN_MEMORY=1
deploy "an image that keeps its state in memory" 2 "${ALL[@]}"
unset STUB_IN_MEMORY
check "fails" test "$status" -ne 0
check "says why" said "keeps its imports in process memory"
check "starts nothing" not_called ' up '
check "leaves the retry" test -e "$STUB_STATE/state/import-retry"

deploy "a replica count out of range" 17 "${ALL[@]}"
check "fails" test "$status" -ne 0
check "says why" said "set a number from 2 to 16"
check "starts nothing" not_called ' up '

export STUB_RENDERED=pgbouncer.ini
deploy "a changed PgBouncer config" 2 "${ALL[@]}"
unset STUB_RENDERED
check "succeeds" test "$status" -eq 0
check "recreates PgBouncer" called 'up -d --force-recreate --no-deps import-pgbouncer$'
check "leaves the replicas, which connect anew for every request" \
  called 'up -d --no-recreate --no-deps import-service$'
check "leaves the load balancer" called 'up -d --no-recreate --no-deps import-lb$'

export STUB_UNHEALTHY=id-import-service-2
deploy "one of two replicas unhealthy, nothing changed" 2 "${ALL[@]}"
unset STUB_UNHEALTHY
check "succeeds" test "$status" -eq 0
check "restarts the unhealthy replica" called '^restart id-import-service-2$'
check "leaves the healthy one" not_called '^restart id-import-service-1$'
check "recreates no replica" not_called 'force-recreate --no-deps import-service$'
check "then brings the service to its replica count" \
  before '^restart id-import-service-2$' 'up -d --no-recreate --no-deps import-service$'

export STUB_BROKEN=import-pgbouncer
deploy "a PgBouncer that never turns healthy" 2 "${ALL[@]}"
unset STUB_BROKEN
check "fails" test "$status" -ne 0
check "starts no replica" not_called ' up .* import-service$'
check "does not record PgBouncer" not_called '^record apps-import-pgbouncer$'
check "leaves the retry" test -e "$STUB_STATE/state/import-retry"

echo "==> one process"

deploy "back to one process" "" "${ALL[@]}"
check "succeeds" test "$status" -eq 0
check "asks the image nothing" not_called '^image-check '
check "derives the fixed address" called '^network-inspect$'
check "renders no PgBouncer config" not_called '^render pgbouncer.ini'
check "gives the service the ledger's own DSN" \
  called '^render import-service.env dsn=host=db.example dbname=ledger user=import sslmode=verify-full$'
check "removes the load balancer before starting the service" \
  before '^remove filone-import-lb$' ' up .* import-service$'
check "removes PgBouncer" called '^remove filone-import-pgbouncer$'
check "forgets the load balancer's hash" test ! -e "$STUB_STATE/state/apps-import-lb.sha256"
check "forgets PgBouncer's hash" test ! -e "$STUB_STATE/state/apps-import-pgbouncer.sha256"
check "removes PgBouncer's files" test ! -e "$STUB_STATE/secrets/import-pgbouncer"
check "removes the load balancer's bind, so a reboot cannot start it" \
  test ! -e "$STUB_STATE/secrets/import-lb"
check "starts the service without the replica file" \
  called '^compose up -d --no-recreate --no-deps import-service$'
check "starts no load balancer" not_called ' up .* import-lb$'

export STUB_UNHEALTHY=id-import-service
deploy "one process, unhealthy, nothing changed" "" apps-import-service
unset STUB_UNHEALTHY
check "succeeds" test "$status" -eq 0
check "recreates it, as before replicas" called '^compose up -d --force-recreate --no-deps import-service$'
check "restarts nothing" not_called '^restart '

echo "==> bucket list"

export STUB_BUCKETS=$'estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo'
deploy "a bucket list in OpenBao" "" apps-import-service
check "succeeds" test "$status" -eq 0
check "renders the list for the service, with a final newline" \
  test "$(cat "$STUB_STATE/secrets/import-service/buckets"; echo .)" = "$STUB_BUCKETS"$'\n.'
check "points the service at it" \
  called '^render import-service.env buckets_file=/run/import/buckets$'
check "gives it to the service's user" called '^chown 10001:10001 .*/import-service/buckets'

export STUB_BUCKETS=$'estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo'
deploy "a bucket list that names a bucket twice" "" apps-import-service
check "fails" test "$status" -ne 0
check "says why" said "line 2 lists estate-p001 again"
check "starts nothing" not_called ' up '
unset STUB_BUCKETS

export STUB_OLD_BUCKETS=1
deploy "no bucket list, after one was rendered" "" apps-import-service
unset STUB_OLD_BUCKETS
check "succeeds" test "$status" -eq 0
check "removes the rendered list" test ! -e "$STUB_STATE/secrets/import-service/buckets"
check "leaves the service's setting empty" called '^render import-service.env buckets_file=$'
check "recreates the service, which read the list at start" \
  called '^compose up -d --force-recreate --no-deps import-service$'

echo "==> placeholders"

export STUB_PLACEHOLDER=1
deploy "a setting back to a placeholder, with replicas" 2 "${ALL[@]}"
unset STUB_PLACEHOLDER
check "succeeds" test "$status" -eq 0
check "says which" said "IMPORT_SERVICE_LEASE_HOLDER"
check "removes the load balancer" called '^remove filone-import-lb$'
check "removes PgBouncer" called '^remove filone-import-pgbouncer$'
check "removes the replicas" called '^remove replicas$'
check "removes PgBouncer's files" test ! -e "$STUB_STATE/secrets/import-pgbouncer"
check "removes the load balancer's bind" test ! -e "$STUB_STATE/secrets/import-lb"
check "starts nothing" not_called ' up '

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
