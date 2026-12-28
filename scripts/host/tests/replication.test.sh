#!/usr/bin/env bash
# Tests for Postgres on the peer link, scripts/host/lib/replication.sh, run
# from any machine:
#
#   scripts/host/tests/replication.test.sh
#
# Covers what a machine does so that the node's standby can replicate from its
# Postgres: the firewall table loaded before the port is published, the key
# and certificate copied for Postgres's user, the replication role's password,
# and the pg_hba.conf lines that admit the node's machines. And which machines
# run Postgres at all once the active role is runtime state: the one that holds
# it, and one whose cluster is a standby's.
#
# lib.sh is sourced into this shell, and each case runs against a directory of
# its own. Stub docker, install and timeout come first on PATH: docker answers `ps` and
# `compose config` from files, runs the pg_hba.conf edit against the case's own
# pg_hba.conf, and logs every call. bao is replaced by a function that keeps the fields of one
# path as files. Nothing outside the temporary directory changes, and nothing
# needs root.
#
# Plain bash 4.4 or later.
#
# SC2034: the variables setup and the cases assign are lib.sh's, read by the
# functions under test.
# shellcheck disable=SC2034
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
REAL_INSTALL="$(command -v install)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/replication-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# Private addresses, where the machines replicate.
POSTGRES_A=10.0.0.1
POSTGRES_B=10.0.0.2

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
not() { ! "$@"; }

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"

# `exec ... sh -c <script>` with a `kill -HUP` is the reload, which fails while
# reload-fails is there. Any other is the pg_hba.conf edit: it runs here, with
# PGDATA the case's own directory.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case "$1" in
  compose) cat "$STUB_STATE/platform.json" ;;
  ps) cat "$STUB_STATE/container" 2>/dev/null || true ;;
  exec)
    while [ "$#" -gt 0 ] && [ "$1" != sh ]; do shift; done
    [ "${1:-}" = sh ] || exit 2
    case "$3" in
      *"kill -HUP"*) [ ! -e "$STUB_STATE/reload-fails" ] ;;
      *) PGDATA="$STUB_STATE/pgdata" sh "$2" "$3" ;;
    esac ;;
  *) exit 2 ;;
esac
STUB
# The real install, without the ownership a test run cannot set. The call is
# logged with it.
cat >"$BIN/install" <<STUB
#!/usr/bin/env bash
echo "install \$*" >>"\$STUB_STATE/calls"
args=()
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o | -g) shift 2 ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "\${args[@]}"
STUB
# The watcher's timer is enabled while timer-enabled is there.
cat >"$BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$1" in
  is-enabled) [ -e "$STUB_STATE/timer-enabled" ] ;;
  is-active) [ -e "$STUB_STATE/timer-enabled" ] && [ ! -e "$STUB_STATE/timer-stopped" ] ;;
  start) [ ! -e "$STUB_STATE/start-fails" ] ;;
  enable) [ ! -e "$STUB_STATE/enable-fails" ] && touch "$STUB_STATE/timer-enabled" ;;
  disable) rm -f "$STUB_STATE/timer-enabled" ;;
esac
STUB
# `timeout -s KILL <seconds> <command>`, as lib/walg.sh's postgres_docker calls
# it, without the limit: macOS has no timeout.
printf '#!/usr/bin/env bash\nshift 3\nexec "$@"\n' >"$BIN/timeout"
chmod +x "$BIN"/*
PATH="$BIN:$PATH"

# shellcheck source=../lib.sh
. "$SCRIPTS/lib.sh"

# OpenBao's secrets at one path, a file per field under the case's bao/.
bao() {
  echo "bao $*" >>"$STUB_STATE/calls"
  local field="" arg
  for arg in "$@"; do case "$arg" in -field=*) field="${arg#-field=}" ;; esac; done
  case "$1 $2" in
    "kv get")
      [ -d "$STUB_STATE/bao" ] || return 2
      [ -n "$field" ] || return 0
      [ -e "$STUB_STATE/bao/$field" ] || return 2
      cat "$STUB_STATE/bao/$field"
      ;;
    "kv patch" | "kv put")
      [ "$2" = patch ] || rm -rf "$STUB_STATE/bao"
      mkdir -p "$STUB_STATE/bao"
      python3 -c '
import json, os, sys
for field, value in json.load(sys.stdin).items():
    open(os.path.join(sys.argv[1], field), "w").write(value)
' "$STUB_STATE/bao"
      ;;
    *) return 2 ;;
  esac
}
mark_openbao_written() { :; }
sync_systemd_units() { echo "sync systemd units" >>"$STUB_STATE/calls"; }

# --- Cases -------------------------------------------------------------------

case_count=0
# setup <description>: machine a of a node whose machines a and b are both on
# the Postgres peer link, holding the active role, with OpenBao's key,
# certificate and peer pins in place and Postgres running.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE
  FILONE_NODE=test/zone-1
  FILONE_CHECKOUT="$STUB_STATE/checkout"
  FILONE_NODE_DIR="$FILONE_CHECKOUT/nodes/$FILONE_NODE"
  FILONE_MACHINE=a
  FILONE_MACHINE_DIR="$FILONE_NODE_DIR/machines/a"
  FILONE_CONTROL_DIR="$STUB_STATE/control"
  FILONE_BAO_MOUNT=filone
  POSTGRES_ADDRESS="$POSTGRES_A"
  ACTIVE=1
  mkdir -p "$FILONE_NODE_DIR/machines/a" "$FILONE_NODE_DIR/machines/b" \
    "$FILONE_CONTROL_DIR/openbao-tls" "$STUB_STATE/pgdata" "$FILONE_CHECKOUT/scripts/host" \
    "$STUB_STATE/bao"
  : >"$STUB_STATE/calls"
  echo "POSTGRES_ADDRESS=$POSTGRES_A" >"$FILONE_NODE_DIR/machines/a/machine.env"
  echo "POSTGRES_ADDRESS=$POSTGRES_B" >"$FILONE_NODE_DIR/machines/b/machine.env"
  echo key-a >"$FILONE_CONTROL_DIR/openbao-tls/openbao.key"
  echo certificate-a >"$FILONE_CONTROL_DIR/openbao-tls/openbao.crt"
  echo certificate-b >"$FILONE_CONTROL_DIR/openbao-tls/peers.crt"
  echo cid-postgres >"$STUB_STATE/container"
  echo "host all all all scram-sha-256" >"$STUB_STATE/pgdata/pg_hba.conf"
  printf '%s' admin-secret >"$STUB_STATE/bao/admin_password"
  # A primary's cluster, where the platform's compose.yml binds it.
  mkdir -p "$STUB_STATE/postgresql/18/docker" "$FILONE_NODE_DIR/platform"
  echo 18 >"$STUB_STATE/postgresql/18/docker/PG_VERSION"
  cat >"$STUB_STATE/platform.json" <<JSON
{"services": {"postgres": {"volumes": [
  {"type": "bind", "source": "/run/fil-one/walg", "target": "/etc/wal-g"},
  {"type": "bind", "source": "$STUB_STATE/postgresql", "target": "/var/lib/postgresql"}]}}}
JSON
  unset FILONE_ACTIVE_ROLE FILONE_POSTGRES
  printf '#!/usr/bin/env bash\necho "openbao-firewall.sh $*" >>"%s"\n[ ! -e "%s" ]\n' \
    "$STUB_STATE/calls" "$STUB_STATE/firewall-fails" >"$FILONE_CHECKOUT/scripts/host/openbao-firewall.sh"
  chmod +x "$FILONE_CHECKOUT/scripts/host/openbao-firewall.sh"
}
machine_is_active() { [ "$ACTIVE" -eq 1 ]; }
# run <function> <args...>: in a subshell, as the scripts call it, keeping its
# status and output.
run() {
  status=0
  ("$@") >"$STUB_STATE/output" 2>&1 || status=$?
}
succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
called() { grep -qE -- "$1" "$STUB_STATE/calls"; }
count_calls() { [ "$(grep -cE -- "$1" "$STUB_STATE/calls")" -eq "$2" ]; }
holds() { [ "$(cat "$1" 2>/dev/null)" = "$2" ]; }
tls="control/postgres-tls"
# The reload: a signal sent from inside the container.
reload="^docker exec cid-postgres sh -c kill -HUP"
hba_line() { grep -qxF -- "$1" "$STUB_STATE/pgdata/pg_hba.conf"; }
hba_lines() { [ "$(wc -l <"$STUB_STATE/pgdata/pg_hba.conf")" -eq "$1" ]; }

setup "the key and certificate for Postgres"
run install_postgres_tls
check "succeeds" succeeded
check "copies the key" holds "$STUB_STATE/$tls/server.key" key-a
check "gives the key to Postgres's user alone" called "^install -m 0600 -o 999 -g 999 .*/openbao.key "
check "copies the certificate" holds "$STUB_STATE/$tls/server.crt" certificate-a
check "copies the peers' pins" holds "$STUB_STATE/$tls/peers.crt" certificate-b
check "reloads Postgres, which reads them again" called "$reload"
# Docker takes any `docker kill` for a stop by hand, and restart: unless-stopped
# then leaves a Postgres that crashes down.
check "with a signal Docker does not take for a stop by hand" not called "^docker kill"
: >"$STUB_STATE/calls"
run install_postgres_tls
check "a second run copies nothing" not called "^install -m"
check "and reloads nothing" not called "$reload"

setup "a rotated certificate"
run install_postgres_tls
: >"$STUB_STATE/calls"
echo certificate-a-new >"$FILONE_CONTROL_DIR/openbao-tls/openbao.crt"
run install_postgres_tls
check "is copied" holds "$STUB_STATE/$tls/server.crt" certificate-a-new
check "and Postgres reloads" called "$reload"

setup "a certificate copied while Postgres cannot be reloaded"
touch "$STUB_STATE/reload-fails"
run install_postgres_tls
check "fails" failed
check "says Postgres serves the old one" said "still serves the key and certificate it started with"
rm "$STUB_STATE/reload-fails"
: >"$STUB_STATE/calls"
run install_postgres_tls
check "the next run reloads, though it copies nothing" called "$reload"
check "and succeeds" succeeded
: >"$STUB_STATE/calls"
run install_postgres_tls
check "after which no run reloads" not called "$reload"

setup "a run killed between a copy and its reload"
run install_postgres_tls
echo certificate-a-new >"$FILONE_CONTROL_DIR/openbao-tls/openbao.crt"
# Ends the run as a kill would, once the copy is in place.
# shellcheck disable=SC2329 # called by install_postgres_tls, in run's subshell
mv() {
  command mv "$@"
  exit 137
}
run install_postgres_tls
unset -f mv
check "leaves the copy in place" holds "$STUB_STATE/$tls/server.crt" certificate-a-new
: >"$STUB_STATE/calls"
run install_postgres_tls
check "and the next run reloads, though it copies nothing" called "$reload"
check "and succeeds" succeeded

setup "the key and certificate before Postgres has started"
rm "$STUB_STATE/container"
run install_postgres_tls
check "are copied" holds "$STUB_STATE/$tls/server.key" key-a
check "with no reload" not called "$reload"
check "succeeds" succeeded

setup "a machine with no key on the OpenBao peer link"
rm "$FILONE_CONTROL_DIR/openbao-tls/openbao.key"
run install_postgres_tls
check "fails" failed
check "says how to make one" said "Run openbao-peer-cert.sh init"
check "copies nothing" not called "^install -m"

setup "a machine whose peers' pins are not installed"
rm "$FILONE_CONTROL_DIR/openbao-tls/peers.crt"
run install_postgres_tls
check "fails" failed
check "says how to install them" said "Run openbao-peer-cert.sh install"

setup "a machine that publishes no Postgres"
POSTGRES_ADDRESS=""
run install_postgres_tls
check "copies no key" not called "^install"
run ensure_postgres_replication_access
check "edits no pg_hba.conf" hba_lines 1
run prepare_postgres_peer_link
check "loads no firewall table" not called "openbao-firewall.sh"
run replication_password
check "has no replication password" holds "$STUB_STATE/output" ""
check "and reads none" not called "^bao"

setup "the pg_hba.conf of the active machine"
run ensure_postgres_replication_access
check "succeeds" succeeded
check "admits the other machine to replicate, over TLS only" \
  hba_line "hostssl replication replicator $POSTGRES_B/32 scram-sha-256"
check "admits this machine, which is the standby after a failover" \
  hba_line "hostssl replication replicator $POSTGRES_A/32 scram-sha-256"
check "keeps the lines it found" hba_line "host all all all scram-sha-256"
check "reloads Postgres" called "$reload"
: >"$STUB_STATE/calls"
run ensure_postgres_replication_access
check "a second run adds nothing" hba_lines 3
check "and reloads all the same, in case an earlier reload failed" called "$reload"

setup "the pg_hba.conf of a machine without the active role"
ACTIVE=0
run ensure_postgres_replication_access
check "is left alone: it came with the copy of the primary's cluster" hba_lines 1
check "succeeds" succeeded

setup "pg_hba.conf with Postgres stopped"
rm "$STUB_STATE/container"
run ensure_postgres_replication_access
check "fails" failed
check "says why" said "Postgres is not running"

setup "a machine whose POSTGRES_ADDRESS is not an IPv4 address"
echo "POSTGRES_ADDRESS=postgres.example" >"$FILONE_NODE_DIR/machines/b/machine.env" # a name, not an address
run ensure_postgres_replication_access
check "fails" failed
check "names it" said "POSTGRES_ADDRESS in machines/b/machine.env is 'postgres.example', not an IPv4 address"
check "edits nothing" hba_lines 1

setup "pg_hba.conf edited while Postgres cannot be reloaded"
touch "$STUB_STATE/reload-fails"
run ensure_postgres_replication_access
check "fails" failed
check "says the new lines are not in force" said "did not reload"

setup "the replication password, the first time"
run replication_password
check "succeeds" succeeded
check "is 64 hex digits" grep -qxE '[0-9a-f]{64}' "$STUB_STATE/output"
# The last line: the note that it was written comes first, on stderr.
check "is stored in OpenBao" holds "$STUB_STATE/bao/replication_password" "$(tail -n 1 "$STUB_STATE/output")"
check "beside the passwords already there" holds "$STUB_STATE/bao/admin_password" admin-secret

setup "the replication password, once stored"
printf '%s' stored-secret >"$STUB_STATE/bao/replication_password"
run replication_password
check "is read" holds "$STUB_STATE/output" stored-secret
check "and not written again" not called "^bao kv (put|patch)"

setup "the peer link, before Postgres is published"
run prepare_postgres_peer_link
check "succeeds" succeeded
check "loads the firewall table this checkout describes" called "^openbao-firewall.sh $"
check "copies the key" holds "$STUB_STATE/$tls/server.key" key-a
check "the firewall first" test "$(grep -nE '^openbao-firewall.sh' "$STUB_STATE/calls" | cut -d: -f1)" \
  -lt "$(grep -nE '^install -m 0600' "$STUB_STATE/calls" | cut -d: -f1)"

setup "a firewall table that does not load"
touch "$STUB_STATE/firewall-fails"
run prepare_postgres_peer_link
check "fails" failed
check "says the port would be open" said "would be open to every address"

# description | FILONE_ACTIVE_ROLE, or - for unset | FILONE_POSTGRES, or - | holds the role | the cluster | included
while IFS='|' read -r description role postgres active cluster expected; do
  setup "platform_includes_postgres, $description"
  [ "$role" = - ] || FILONE_ACTIVE_ROLE="$role"
  [ "$postgres" = - ] || FILONE_POSTGRES="$postgres"
  ACTIVE="$active"
  case "$cluster" in
    standby) touch "$STUB_STATE/postgresql/18/docker/standby.signal" ;;
    unfinished) touch "$STUB_STATE/postgresql/18/docker/standby.signal" "$STUB_STATE/postgresql/seed-in-progress" ;;
    none) rm -r "$STUB_STATE/postgresql/18" ;;
  esac
  run platform_includes_postgres
  check "returns $expected" test "$status" -eq "$expected"
done <<'CASES'
no runtime role, as every machine ran before|-|-|1|primary|0
no runtime role, FILONE_POSTGRES=false|-|false|0|primary|1
the machine that holds the active role|true|-|1|primary|0
a machine without the role whose cluster is a standby's|true|-|0|standby|0
a machine without the role whose cluster is a primary's, as after a failover|true|-|0|primary|1
a machine without the role whose base backup was cut short, standby.signal written|true|-|0|unfinished|1
a machine without the role and without a cluster, before it is seeded|true|-|0|none|1
FILONE_POSTGRES=false under the runtime role|true|false|0|standby|1
CASES

setup "platform_project_args, a machine without the role that is not seeded yet"
FILONE_ACTIVE_ROLE=true ACTIVE=0
rm -r "$STUB_STATE/postgresql/18"
(platform_project_args && printf '%s\n' "${FILONE_PLATFORM_ARGS[@]}") >"$STUB_STATE/args" 2>&1
check "leaves Postgres out of the project" grep -qxF "$FILONE_NODE_DIR/platform/without-postgres.yml" "$STUB_STATE/args"

setup "platform_project_args, a seeded standby"
FILONE_ACTIVE_ROLE=true ACTIVE=0
touch "$STUB_STATE/postgresql/18/docker/standby.signal"
(platform_project_args && printf '%s\n' "${FILONE_PLATFORM_ARGS[@]}") >"$STUB_STATE/args" 2>&1
check "runs Postgres" not grep -qF without-postgres.yml "$STUB_STATE/args"

setup "postgres_peer_names, a node of two machines"
run postgres_peer_names
check "names the other machine as its standby is named" holds "$STUB_STATE/output" machine_b

setup "postgres_peer_names, a third machine that publishes no Postgres"
mkdir -p "$FILONE_NODE_DIR/machines/c"
echo "OPENBAO_ADDRESS=192.0.2.30" >"$FILONE_NODE_DIR/machines/c/machine.env"
run postgres_peer_names
check "leaves it out" holds "$STUB_STATE/output" machine_b

setup "postgres_peer_names, alone on the link"
rm "$FILONE_NODE_DIR/machines/b/machine.env"
run postgres_peer_names
check "names no one" holds "$STUB_STATE/output" ""

timer=filone-postgres-sync.timer
setup "the watcher's timer, on a machine that publishes and runs Postgres"
run sync_postgres_sync_timer
check "succeeds" succeeded
check "installs the checkout's units first" called "^sync systemd units$"
check "enables and starts it" called "^systemctl enable --now $timer$"
check "says so" said "$timer enabled"
: >"$STUB_STATE/calls"
run sync_postgres_sync_timer
check "a second run changes nothing" not called "systemctl (enable|disable)|sync systemd units"

setup "the watcher's timer, when it cannot be enabled"
touch "$STUB_STATE/enable-fails"
run sync_postgres_sync_timer
check "warns" said "WARNING: could not enable $timer"
check "and does not fail its caller" succeeded

setup "the watcher's timer, on a machine without the active role whose old primary still runs"
FILONE_ACTIVE_ROLE=true ACTIVE=0
run sync_postgres_sync_timer
check "is enabled all the same: its commits would wait on a standby that is away" \
  called "^systemctl enable --now $timer$"

setup "the watcher's timer, on a machine whose node.conf turns Postgres off"
touch "$STUB_STATE/timer-enabled"
FILONE_POSTGRES=false
run sync_postgres_sync_timer
check "disables it" called "^systemctl disable --now $timer$"
check "says why" said "publishes no Postgres to a peer"
check "after one last run, which clears a setting that would keep commits waiting" \
  test "$(grep -n "^systemctl start filone-postgres-sync.service$" "$STUB_STATE/calls" | cut -d: -f1)" \
  -lt "$(grep -n "^systemctl disable --now $timer$" "$STUB_STATE/calls" | cut -d: -f1)"

setup "the watcher's timer, when its last run fails on a machine that stops watching"
touch "$STUB_STATE/timer-enabled" "$STUB_STATE/start-fails"
FILONE_POSTGRES=false
run sync_postgres_sync_timer
check "warns that the setting may still be there" said "WARNING: the watcher's last run failed"
check "keeps the timer, so the next pass tries again" not called "systemctl disable"
check "and does not fail its caller" succeeded

setup "the watcher's timer, on a machine that stops watching while its stopped Postgres names a standby"
touch "$STUB_STATE/timer-enabled"
FILONE_POSTGRES=false
rm "$STUB_STATE/container"
echo "synchronous_standby_names = 'machine_b'" >"$STUB_STATE/postgresql/18/docker/postgresql.auto.conf"
run sync_postgres_sync_timer
check "keeps the timer: a run has to find Postgres up to clear the name" not called "systemctl disable"
check "says why" said "still names a standby"
check "and does not fail its caller" succeeded

setup "the watcher's timer, on a machine that stops watching while its stopped Postgres names no standby"
touch "$STUB_STATE/timer-enabled"
FILONE_POSTGRES=false
rm "$STUB_STATE/container"
echo "max_wal_size = '2GB'" >"$STUB_STATE/postgresql/18/docker/postgresql.auto.conf"
run sync_postgres_sync_timer
check "disables it" called "^systemctl disable --now $timer$"

setup "the watcher's timer, enabled and stopped by hand"
touch "$STUB_STATE/timer-enabled" "$STUB_STATE/timer-stopped"
run sync_postgres_sync_timer
check "is started again" called "^systemctl enable --now $timer$"

setup "the watcher's timer, on a machine that publishes no Postgres"
POSTGRES_ADDRESS=""
run sync_postgres_sync_timer
check "enables nothing" not called "systemctl enable"
check "installs nothing" not called "sync systemd units"

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
