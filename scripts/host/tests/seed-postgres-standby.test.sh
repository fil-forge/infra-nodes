#!/usr/bin/env bash
# Tests for scripts/host/seed-postgres-standby.sh, run from any machine:
#
#   scripts/host/tests/seed-postgres-standby.test.sh
#
# The script copies another machine's Postgres cluster and starts Postgres on
# it, so here it runs against stubs. It is copied beside a stub lib.sh, whose
# functions answer from the case's settings; scripts/host/tests/replication.test.sh
# covers the real ones. A stub docker logs every call, answers the slot read
# and the receiver's status from files, and runs the base backup's in-container
# script against a stub pg_basebackup: a successful one leaves a standby's
# cluster. A stub deploy-platform.sh starts
# Postgres. Nothing outside the temporary directory changes.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/seed-postgres-standby-test.XXXXXX")"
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

BIN="$WORK/bin"
HOST="$WORK/host"
mkdir -p "$BIN" "$HOST"
cp "$SCRIPTS/seed-postgres-standby.sh" "$HOST/"
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
printf '#!/usr/bin/env bash\n' >"$BIN/sleep"

# The settings are the case's: STUB_ROLE, STUB_POSTGRES and STUB_ACTIVE are 1
# or 0, STUB_OWN_ADDRESS and STUB_PRIMARY_ADDRESS the two POSTGRES_ADDRESS
# values, either of them empty when its machine.env has none.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "ERROR: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=test/zone-1 FILONE_MACHINE=b FILONE_MACHINE_DIR="$STUB_STATE/node/machines/b"
  FILONE_NODE_DIR="$STUB_STATE/node" FILONE_CHECKOUT="$STUB_STATE/checkout"
  FILONE_REPLICATION_ROLE=replicator FILONE_POSTGRES_PORT=5432 FILONE_POSTGRES_UID=999
  POSTGRES_ADDRESS="$STUB_OWN_ADDRESS"
}
# while-waiting, when a case leaves one, is what happens on the machine while
# the script waits for the lock.
take_deploy_lock() {
  echo "take deploy lock" >>"$STUB_STATE/calls"
  [ ! -x "$STUB_STATE/while-waiting" ] || "$STUB_STATE/while-waiting"
}
is_active_role_enforced() { [ "$STUB_ROLE" -eq 1 ]; }
machine_runs_postgres() { [ "$STUB_POSTGRES" -eq 1 ]; }
machine_is_active() { [ "$STUB_ACTIVE" -eq 1 ] || [ -e "$STUB_STATE/became-active" ]; }
postgres_peer_link() { [ -n "$POSTGRES_ADDRESS" ]; }
machine_setting() { [ "$2 $3" != "a POSTGRES_ADDRESS" ] || printf '%s' "$STUB_PRIMARY_ADDRESS"; }
is_ipv4() { [[ "$1" =~ ^[0-9.]+$ ]]; }
postgres_host_dir() { echo "$STUB_STATE/postgresql"; }
postgres_tls_dir() { echo "$STUB_STATE/postgres-tls"; }
postgres_seed_marker() { echo "$STUB_STATE/postgresql/seed-in-progress"; }
postgres_cluster_is_standby() {
  [ -e "$STUB_STATE/postgresql/18/docker/standby.signal" ] && [ ! -e "$(postgres_seed_marker)" ]
}
postgres_container() { cat "$STUB_STATE/container" 2>/dev/null || true; }
prepare_postgres_peer_link() { echo "prepare postgres peer link" >>"$STUB_STATE/calls"; }
bao_get() { echo "bao get $1 $2" >>"$STUB_STATE/calls"; echo replication-secret; }
STUB

# `run` with READ_REPLICATION_SLOT is the slot read, with DROP_REPLICATION_SLOT
# the drop of a slot that is lost, and any other `run` the base backup. Whether the password reached it through the environment is
# logged, never the password.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
# On one line: the base backup's command is a script of several.
echo "docker $*" | tr '\n' ' ' >>"$STUB_STATE/calls"
echo >>"$STUB_STATE/calls"
case "$1" in
  run)
    [ -z "${PGPASSWORD:-}" ] || echo "docker run with PGPASSWORD in its environment" >>"$STUB_STATE/calls"
    case "$*" in
      *READ_REPLICATION_SLOT*)
        [ ! -e "$STUB_STATE/slot-read-fails" ] || { echo "psql: error: connection refused" >&2; exit 2; }
        # A slot that passed max_slot_wal_keep_size keeps its type and loses
        # its position.
        if [ -e "$STUB_STATE/slot-invalid" ]; then echo "physical||"
        elif [ -e "$STUB_STATE/slot-exists" ]; then echo "physical|0/3000000|1"
        else echo "||"; fi ;;
      *DROP_REPLICATION_SLOT*) ;;
      *pg_basebackup*)
        # The script the container is given runs here, under sh as in the
        # image, where sh is dash, against a stub install and a stub gosu.
        while [ "$#" -gt 0 ] && [ "$1" != sh ]; do shift; done
        shift 2
        PGDATA="$STUB_STATE/postgresql/18/docker" PATH="$STUB_CONTAINER_BIN:$PATH" sh -c "$@" ;;
      *) exit 2 ;;
    esac ;;
  exec) cat "$STUB_STATE/receiver" 2>/dev/null || true ;;
  *) exit 2 ;;
esac
STUB
# What the container's script calls. gosu stands in for pg_basebackup: it logs
# its arguments, one call a line, and leaves a standby's cluster unless
# base-backup-fails or base-backup-leaves-no-signal is there.
STUB_CONTAINER_BIN="$WORK/container-bin"
export STUB_CONTAINER_BIN
mkdir -p "$STUB_CONTAINER_BIN"
# shellcheck disable=SC2016 # expanded by the stub, not here
printf '#!/bin/sh\nfor last; do :; done\nmkdir -p "$last"\n' >"$STUB_CONTAINER_BIN/install"
cat >"$STUB_CONTAINER_BIN/gosu" <<'STUB'
#!/bin/sh
echo "gosu $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/base-backup-fails" ] || { echo "pg_basebackup: error: connection refused" >&2; exit 1; }
# Whether the marker was there while the copy ran.
[ ! -e "$STUB_STATE/postgresql/seed-in-progress" ] || echo "copying under the marker" >>"$STUB_STATE/calls"
mkdir -p "$PGDATA"
echo 18 >"$PGDATA/PG_VERSION"
[ -e "$STUB_STATE/base-backup-leaves-no-signal" ] || touch "$PGDATA/standby.signal"
# Killed after standby.signal was written and before the copy reached the disk.
[ ! -e "$STUB_STATE/base-backup-killed" ] || exit 137
STUB
# shellcheck disable=SC2016 # expanded by the stub, not here
printf '#!/usr/bin/env bash\necho "sync $*" >>"$STUB_STATE/calls"\n' >"$BIN/sync"
chmod +x "$BIN"/* "$STUB_CONTAINER_BIN"/*

# --- Cases -------------------------------------------------------------------

case_count=0
# setup <description>: machine b of a node under the runtime role, without it,
# on the Postgres peer link with machine a, its Postgres directory there and
# empty, and no Postgres running. A deploy starts Postgres, which streams.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE STUB_ROLE=1 STUB_POSTGRES=1 STUB_ACTIVE=0
  export STUB_OWN_ADDRESS=10.0.0.2 STUB_PRIMARY_ADDRESS=10.0.0.1
  mkdir -p "$STUB_STATE/postgresql/lost+found" "$STUB_STATE/node/platform" \
    "$STUB_STATE/node/machines/b" "$STUB_STATE/checkout/scripts/host"
  : >"$STUB_STATE/calls"
  echo "POSTGRES_IMAGE=postgres:18-test" >"$STUB_STATE/node/platform/versions.env"
  echo streaming >"$STUB_STATE/receiver"
  cat >"$STUB_STATE/checkout/scripts/host/deploy-platform.sh" <<'DEPLOY'
#!/usr/bin/env bash
echo "deploy-platform.sh" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/deploy-fails" ] || exit 1
echo cid-postgres >"$STUB_STATE/container"
DEPLOY
  chmod +x "$STUB_STATE/checkout/scripts/host/deploy-platform.sh"
}
seed() {
  status=0
  PATH="$BIN:$PATH" bash "$HOST/seed-postgres-standby.sh" "$@" >"$STUB_STATE/output" 2>&1 || status=$?
}
succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
called() { grep -qE -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
# before <first> <second>: the first call is recorded before the second.
before() {
  local first second
  first="$(grep -nE -- "$1" "$STUB_STATE/calls" | head -n 1 | cut -d: -f1)"
  second="$(grep -nE -- "$2" "$STUB_STATE/calls" | head -n 1 | cut -d: -f1)"
  [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$STUB_STATE/output"
}

setup "a seed that waited for another seed to finish"
cat >"$STUB_STATE/while-waiting" <<'WAIT'
#!/usr/bin/env bash
mkdir -p "$STUB_STATE/postgresql/18/docker"
echo 18 >"$STUB_STATE/postgresql/18/docker/PG_VERSION"
touch "$STUB_STATE/postgresql/18/docker/standby.signal"
echo cid-postgres >"$STUB_STATE/container"
WAIT
chmod +x "$STUB_STATE/while-waiting"
seed a
check "succeeds" succeeded
check "takes no base backup over the standby that is there" not_called "pg_basebackup"
check "and leaves no marker beside it" [ ! -e "$STUB_STATE/postgresql/seed-in-progress" ]
check "says the cluster is a standby's already" said "holds a standby's cluster already"

setup "a machine that took the active role while the seed waited"
cat >"$STUB_STATE/while-waiting" <<'WAIT'
#!/usr/bin/env bash
touch "$STUB_STATE/became-active"
WAIT
chmod +x "$STUB_STATE/while-waiting"
seed a
check "fails" failed
check "says its Postgres is the primary" said "holds the active role"
check "takes no base backup" not_called "pg_basebackup"

before_count=$failures
setup "an empty machine"
seed a
check "succeeds" succeeded
check "loads the firewall and copies the pins first" before "prepare postgres peer link" "^docker run"
check "holds the deploy lock, so no reconcile pass deploys meanwhile" \
  before "take deploy lock" "^docker run"
check "asks the primary whether its slot is there" called "^docker run .*READ_REPLICATION_SLOT machine_b"
check "copies the primary's cluster" called "^docker run .*pg_basebackup"
check "from the primary's address" called "pg_basebackup.* host=10.0.0.1 port=5432 "
check "as the replication role" called "pg_basebackup.* user=replicator "
check "trusting the peers' pins alone" \
  called "pg_basebackup.* sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt "
check "under this machine's name" called "pg_basebackup.* application_name=machine_b"
check "writing standby.signal and the way back to the primary" called "pg_basebackup.* -R "
check "creating its slot" called "pg_basebackup.* -C -S machine_b"
check "as Postgres's user, with every argument reaching pg_basebackup under the image's sh" \
  called "^gosu postgres pg_basebackup -d host=10.0.0.1 .*application_name=machine_b -D .*/18/docker -R -X stream -c fast -C -S machine_b$"
check "with the image the node pins" called "^docker run .* postgres:18-test "
check "from the host's own address, which the primary admits" called "^docker run .*--network host"
check "under an init, so a signal ends the copy" called "^docker run .*--init .*pg_basebackup"
check "hands the password over in the environment" called "docker run with PGPASSWORD in its environment"
check "and never as an argument" not_called "replication-secret"
check "deploys the platform after the copy" before "pg_basebackup" "deploy-platform.sh"
check "says the standby streams" said "streaming from machine a"
show_output_on_failure "$before_count"

before_count=$failures
setup "a slot left by an earlier seed"
touch "$STUB_STATE/slot-exists"
seed a
check "succeeds" succeeded
check "uses the slot" called "pg_basebackup.* -S machine_b"
check "and does not create it again, which Postgres refuses" not_called "pg_basebackup.* -C "
show_output_on_failure "$before_count"

before_count=$failures
setup "a slot that fell behind its cap and is lost"
touch "$STUB_STATE/slot-invalid"
seed a
check "succeeds" succeeded
check "drops the slot, which no standby can use again" called "^docker run .*DROP_REPLICATION_SLOT machine_b"
check "before the copy" before "DROP_REPLICATION_SLOT" "^gosu"
check "and creates it anew" called "^gosu .* -C -S machine_b$"
show_output_on_failure "$before_count"

before_count=$failures
setup "a primary that does not answer the slot read"
touch "$STUB_STATE/slot-read-fails"
seed a
check "fails" failed
check "says what the primary needs" said "Its last platform deploy adds both"
check "copies nothing" not_called "^gosu"
check "deploys nothing" not_called "deploy-platform.sh"
show_output_on_failure "$before_count"

before_count=$failures
setup "a seeded machine whose Postgres runs, after a deploy that failed later"
mkdir -p "$STUB_STATE/postgresql/18/docker"
touch "$STUB_STATE/postgresql/18/docker/standby.signal" "$STUB_STATE/postgresql/18/docker/PG_VERSION"
echo cid-postgres >"$STUB_STATE/container"
seed a
check "succeeds" succeeded
check "copies nothing" not_called "^docker run"
check "deploys the platform again" called "deploy-platform.sh"
check "says the standby streams" said "streaming from machine a"
show_output_on_failure "$before_count"

before_count=$failures
setup "a machine that is seeded already"
mkdir -p "$STUB_STATE/postgresql/18/docker"
touch "$STUB_STATE/postgresql/18/docker/standby.signal" "$STUB_STATE/postgresql/18/docker/PG_VERSION"
seed a
check "succeeds" succeeded
check "copies nothing" not_called "pg_basebackup"
check "deploys the platform, which starts Postgres" called "deploy-platform.sh"
check "says the standby streams" said "streaming from machine a"
show_output_on_failure "$before_count"

before_count=$failures
setup "a base backup that fails"
touch "$STUB_STATE/base-backup-fails"
seed a
check "fails" failed
check "passes on the error" said "connection refused"
check "deploys nothing" not_called "deploy-platform.sh"
check "leaves no marker, since pg_basebackup removed its copy: the next run takes it again" \
  test ! -e "$STUB_STATE/postgresql/seed-in-progress"
show_output_on_failure "$before_count"

before_count=$failures
setup "a base backup, which writes standby.signal before its copy is on disk"
seed a
check "runs under a marker that says the copy is not finished" called "^copying under the marker$"
check "which is on disk before the copy starts" before "^sync -f .*/seed-in-progress$" "^docker run .*pg_basebackup"
check "and is gone once the copy has returned" test ! -e "$STUB_STATE/postgresql/seed-in-progress"
show_output_on_failure "$before_count"

before_count=$failures
setup "a base backup that is killed after it wrote standby.signal"
touch "$STUB_STATE/base-backup-killed"
seed a
check "fails" failed
check "deploys nothing" not_called "deploy-platform.sh"
check "keeps the marker, so the copy is not taken for a standby's cluster" test -e "$STUB_STATE/postgresql/seed-in-progress"
: >"$STUB_STATE/calls"
rm "$STUB_STATE/base-backup-killed"
seed a
check "the next run refuses the copy" failed
check "says the base backup did not finish" said "holds a base backup that did not finish"
check "copies nothing over it" not_called "^docker run"
check "and deploys nothing" not_called "deploy-platform.sh"
show_output_on_failure "$before_count"

before_count=$failures
setup "a marker left by a run that stopped before it copied anything"
touch "$STUB_STATE/postgresql/seed-in-progress"
seed a
check "succeeds: there is no copy to refuse" succeeded
check "copies the primary's cluster" called "^docker run .*pg_basebackup"
check "and removes the marker" test ! -e "$STUB_STATE/postgresql/seed-in-progress"
show_output_on_failure "$before_count"

before_count=$failures
setup "a base backup that leaves no standby.signal"
touch "$STUB_STATE/base-backup-leaves-no-signal"
seed a
check "fails" failed
check "says the copy would start as a primary" said "left no standby.signal"
check "deploys nothing" not_called "deploy-platform.sh"
show_output_on_failure "$before_count"

before_count=$failures
setup "a standby that does not start streaming"
echo "" >"$STUB_STATE/receiver"
seed a
check "fails" failed
check "says where to look" said "is not streaming from machine a"
show_output_on_failure "$before_count"

before_count=$failures
setup "a platform deploy that fails"
touch "$STUB_STATE/deploy-fails"
seed a
check "fails" failed
check "says the copy is in place" said "The copy is in place"
show_output_on_failure "$before_count"

# description | what the case changes | what the refusal says
while IFS='|' read -r description change refusal; do
  before_count=$failures
  setup "$description"
  eval "$change"
  seed a
  check "fails" failed
  check "says why" said "$refusal"
  check "copies nothing" not_called "^docker run"
  check "deploys nothing" not_called "deploy-platform.sh"
  check "loads no firewall table" not_called "prepare postgres peer link"
  show_output_on_failure "$before_count"
done <<'CASES'
a machine without the runtime role, which would run the apps beside its Postgres|STUB_ROLE=0|FILONE_ACTIVE_ROLE is not true
a machine whose node.conf turns Postgres off|STUB_POSTGRES=0|FILONE_POSTGRES=false
the machine that holds the active role|STUB_ACTIVE=1|holds the active role
a machine that publishes no Postgres|STUB_OWN_ADDRESS=""|machines/b/machine.env sets no POSTGRES_ADDRESS
a primary that publishes no Postgres|STUB_PRIMARY_ADDRESS=""|machines/a/machine.env sets no POSTGRES_ADDRESS
a primary whose address is a name|STUB_PRIMARY_ADDRESS=postgres.example|not an IPv4 address
a machine without its Postgres directory|rm -r "$STUB_STATE/postgresql"|does not exist
a directory that holds another cluster|mkdir -p "$STUB_STATE/postgresql/18/docker"; echo 18 >"$STUB_STATE/postgresql/18/docker/PG_VERSION"|holds data
a machine whose Postgres is running|echo cid-postgres >"$STUB_STATE/container"|Postgres is running
CASES

before_count=$failures
setup "this machine named as the primary"
seed b
check "fails" failed
check "says why" said "this is machine b"
check "copies nothing" not_called "^docker run"
show_output_on_failure "$before_count"

before_count=$failures
setup "--help"
seed --help
check "succeeds" succeeded
check "prints what the script does" said "Make this machine's Postgres a standby"
check "and how to call it" said "scripts/host/seed-postgres-standby.sh <letter of the machine to replicate from>"
check "runs nothing" test ! -s "$STUB_STATE/calls"
show_output_on_failure "$before_count"

before_count=$failures
setup "no machine named"
seed
check "fails" failed
check "says what to pass" said "pass the letter of the machine to replicate from"
show_output_on_failure "$before_count"

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
