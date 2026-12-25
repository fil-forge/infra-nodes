#!/usr/bin/env bash
# Tests for scripts/host/active-role.sh, run from any machine:
#
#   scripts/host/tests/active-role.test.sh
#
# The claim takes the role only on a disk that shows a primary's Postgres cluster
# and no non-voter's permit, on a machine whose node.conf sets
# FILONE_ACTIVE_ROLE=true, and while no other machine was promoted. It starts
# OpenBao, then opens the apps gate. The release closes the gates before it stops
# what is behind them, and leaves a non-voter's OpenBao running. reclaim takes
# the role without an operator only when every other machine says it was not
# promoted. boot opens OpenBao's gate for a non-voter alone.
#
# Stub docker answers `compose config` with the case's platform definition and
# `ps` with the case's app containers; stub systemctl reports the target as
# running when the case says so. Every call goes to $STUB_STATE/calls, and stub
# rm and docker record when the gate was open. Stub docker also records a stop
# made once the role gauge is at 0. The script and lib.sh are copied
# into a temporary directory with /etc/fil-one, /run/fil-one and /mnt/fil-one
# moved under the case's own root.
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
REAL_INSTALL="$(command -v install)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/active-role-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1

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
mkdir -p "$BIN"
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
# is_mounted compares a directory's device with the root's.
cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB
# The apps project's containers are the lines of app-containers. Each runs
# unless it is a line of stopped, and binds the apps gate only if it is a line
# of gated. A stop records whether the apps gate was still there.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
listed() { grep -qxF "$1" "$STUB_STATE/$2" 2>/dev/null; }
case "$1" in
  compose)
    if [[ " $* " == *" up -d openbao "* ]]; then
      [ -e "$BAO_GATE" ] || { echo "bind source path does not exist: $BAO_GATE" >&2; exit 1; }
      sed -i.bak /filone-openbao/d "$STUB_STATE/stopped" 2>/dev/null || true
      echo filone-openbao >>"$STUB_STATE/gated"
    else
      cat "$STUB_STATE/platform.json"
    fi
    ;;
  ps) cat "$STUB_STATE/app-containers" 2>/dev/null || true ;;
  inspect)
    case "$3" in
      '{{.State.Running}}') if listed "$4" stopped; then echo false; else echo true; fi ;;
      *) ! listed "$4" gated || { echo "$GATE"; echo "$BAO_GATE"; } ;;
    esac
    ;;
  stop)
    if [ -e "$GATE" ]; then echo "gate open at stop of $2" >>"$STUB_STATE/calls"; fi
    if grep -qx 'filone_active_role 0' "$STUB_STATE/../root/mnt/fil-one/control/state/metrics/role.prom" 2>/dev/null; then
      echo "gauge at 0 at stop of $2" >>"$STUB_STATE/calls"
    fi
    echo "$2"
    ;;
  rm) echo "$2" ;;
  exec)
    # This machine's own OpenBao. Its Raft configuration is own-configuration,
    # unreadable without that file. It has no leader for the first
    # bao-elects-after questions, then one.
    case "$*" in
      *raft/configuration*) cat "$STUB_STATE/own-configuration" 2>/dev/null || exit 2 ;;
      *sys/leader*)
        asked="$(cat "$STUB_STATE/bao-asked" 2>/dev/null || echo 0)"
        echo $((asked + 1)) >"$STUB_STATE/bao-asked"
        [ "$asked" -lt "$(cat "$STUB_STATE/bao-elects-after" 2>/dev/null || echo 0)" ] || echo https://leader
        ;;
    esac
    ;;
  *) exit 2 ;;
esac
STUB
printf '#!/usr/bin/env bash\n' >"$BIN/sleep"
# The other machine's OpenBao: sys/leader answers peer-answer, or nothing without
# it. The Raft configuration answers peer-votes, true or false, to a call that
# brings this machine's host token. Only a call that pins the peer's committed
# certificate gets either.
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" | sed -E 's#/dev/fd/[0-9]+#/dev/fd/N#' >>"$STUB_STATE/curl-lines"
echo "curl ${*: -1}" >>"$STUB_STATE/calls"
[[ " $* " == *" --cacert "*"/machines/b/openbao.crt "* ]] || exit 60
if [[ "${*: -1}" == */sys/storage/raft/configuration ]]; then
  header=""
  while [ "$#" -gt 1 ]; do [ "$1" != -H ] || header="$(cat "${2#@}")"; shift; done
  [ "$header" = "X-Vault-Token: host-token" ] || { echo '{"errors":["permission denied"]}'; exit 0; }
  [ -e "$STUB_STATE/peer-votes" ] || { echo '{"errors":["sealed"]}'; exit 0; }
  printf '{"data":{"config":{"servers":[{"node_id":"a","voter":true},{"node_id":"b","voter":%s}]}}}\n' "$(cat "$STUB_STATE/peer-votes")"
else
  cat "$STUB_STATE/peer-answer" 2>/dev/null || exit 7
fi
STUB
# The real install, without the root ownership a test run cannot set.
cat >"$BIN/install" <<STUB
#!/usr/bin/env bash
args=()
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o | -g) shift 2 ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "\${args[@]}"
STUB
# Stopping the blob sync records whether the apps gate was open by then.
cat >"$BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$*" in
  is-active*) [ -e "$STUB_STATE/target-running" ] ;;
  "stop filone-blob-sync.service")
    if [ -e "$GATE" ]; then echo "gate open at stop of the blob sync" >>"$STUB_STATE/calls"; fi ;;
  *) exit 0 ;;
esac
STUB
# flock <-w seconds> <descriptor>, as util-linux's, which macOS lacks. The lock
# is on the caller's open file, so it lasts as long as the caller.
cat >"$BIN/flock" <<'STUB'
#!/usr/bin/env python3
import fcntl, sys, time
deadline = time.monotonic() + float(sys.argv[2])
while True:
    try:
        fcntl.flock(int(sys.argv[3]), fcntl.LOCK_EX | fcntl.LOCK_NB)
        sys.exit(0)
    except BlockingIOError:
        if time.monotonic() >= deadline:
            sys.exit(1)
        time.sleep(0.05)
STUB
printf '#!/usr/bin/env bash\n' >"$BIN/sync"
# Root writes to a file whose mode is 0400; a test run is not root.
printf '#!/usr/bin/env bash\n' >"$BIN/chmod"
printf '#!/usr/bin/env bash\nexit 0\n' >"$BIN/nft"
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

# A case's machine: the node's own directory, a node.conf that sets
# FILONE_ACTIVE_ROLE to <switch> (- leaves it out), and a primary's Postgres
# cluster in the directory the platform definition binds.
new_case() { # new_case <description> [switch]
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  STUB_STATE="$CASE/state"
  GATE="$ROOT/run/fil-one/gate/apps"
  BAO_GATE="$ROOT/run/fil-one/gate/openbao"
  PERMIT="$ROOT/mnt/fil-one/control/openbao-non-voter"
  STOOD_DOWN="$ROOT/mnt/fil-one/control/active-role-stood-down"
  CLUSTER="$ROOT/var/lib/postgresql/18/docker"
  PROM="$ROOT/mnt/fil-one/control/state/metrics/role.prom"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/opt/fil-one/nodes/$NODE" "$ROOT/mnt/fil-one/control" \
    "$CLUSTER" "$SRC" "$STUB_STATE"
  : >"$STUB_STATE/calls"
  echo filone-openbao >"$STUB_STATE/gated"
  echo seal-token >"$ROOT/etc/fil-one/seal-token"
  echo host-token >"$ROOT/etc/fil-one/bao-token"
  echo 18 >"$CLUSTER/PG_VERSION"
  printf 'FILONE_NODE=%s\nREGION_LABEL=zone-1\n' "$NODE" >"$ROOT/opt/fil-one/nodes/$NODE/node.env"
  printf '{"services":{"postgres":{"volumes":[{"type":"bind","source":"%s","target":"/var/lib/postgresql"}]}}}\n' \
    "$ROOT/var/lib/postgresql" >"$STUB_STATE/platform.json"
  printf 'FILONE_NODE=%s\nFILONE_CHECKOUT=%s\n' "$NODE" "$ROOT/opt/fil-one" >"$ROOT/etc/fil-one/node.conf"
  [ "${2:-true}" = - ] || printf 'FILONE_ACTIVE_ROLE=%s\n' "${2:-true}" >>"$ROOT/etc/fil-one/node.conf"
  cp -R "$SCRIPTS/active-role.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/active-role.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/fil-one#$ROOT/mnt/fil-one#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

# The node gains machines a and b on the OpenBao peer link, and this box is a.
# Machine b's OpenBao answers sys/leader with <answer>, or nothing without one,
# and says whether it votes when given.
with_peer() { # with_peer [answer] [true|false]
  local letter dir
  for letter in a b; do
    dir="$ROOT/opt/fil-one/nodes/$NODE/machines/$letter"
    mkdir -p "$dir"
    printf 'OPENBAO_NODE_ID=%s\nOPENBAO_ADDRESS=192.0.2.%s\n' "$letter" "$([ "$letter" = a ] && echo 1 || echo 2)" >"$dir/machine.env"
    echo certificate >"$dir/openbao.crt"
  done
  mkdir -p "$ROOT/opt/fil-one/scripts/host" "$ROOT/mnt/fil-one/control/openbao-tls"
  printf '#!/usr/bin/env bash\n' >"$ROOT/opt/fil-one/scripts/host/openbao-firewall.sh"
  chmod +x "$ROOT/opt/fil-one/scripts/host/openbao-firewall.sh"
  echo pem | tee "$ROOT/mnt/fil-one/control/openbao-tls/"{openbao.key,openbao.crt,peers.crt} >/dev/null
  echo FILONE_MACHINE=a >>"$ROOT/etc/fil-one/node.conf"
  [ -z "${1:-}" ] || printf '%s\n' "$1" >"$STUB_STATE/peer-answer"
  [ -z "${2:-}" ] || printf '%s\n' "$2" >"$STUB_STATE/peer-votes"
}
# What this machine's own OpenBao says about whether it votes.
own_vote() { # own_vote <true|false>
  printf '{"data":{"config":{"servers":[{"node_id":"a","voter":%s}]}}}\n' "$1" >"$STUB_STATE/own-configuration"
}
# As after a boot: OpenBao is stopped and its gate closed.
openbao_stopped() { echo filone-openbao >"$STUB_STATE/stopped"; }

LEADS='{"is_self":true}'
FOLLOWS='{"is_self":false,"leader_address":"https://192.0.2.1:8210"}'
# What the only voter answers while it elects itself after a restart, and what a
# restarted non-voter answers while its leader is gone.
NO_LEADER='{"is_self":false}'

# With ACTIVE_ROLE_COMMAND set, the cases run against that command, which takes
# this machine's root directory from FILONE_TEST_ROOT. appliancectl/main_test.go
# runs appliancectl's port of the script against them this way.
run_role() {
  status=0
  local command=(bash "$SRC/active-role.sh")
  [ -z "${ACTIVE_ROLE_COMMAND:-}" ] || command=(env FILONE_TEST_ROOT="$ROOT" "$ACTIVE_ROLE_COMMAND")
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" GATE="$GATE" BAO_GATE="$BAO_GATE" \
    "${command[@]}" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qxF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! grep -qF -- "$1" "$STUB_STATE/calls"; }
gate_open() { [ -e "$GATE" ]; }
gate_closed() { [ ! -e "$GATE" ]; }
bao_gate_open() { [ -e "$BAO_GATE" ]; }
bao_gate_closed() { [ ! -e "$BAO_GATE" ]; }
role_gauge() { # role_gauge <value>: the whole file, as it is written
  printf '%s\n' \
    "# HELP filone_active_role Whether this machine holds the node's active role and runs the apps." \
    '# TYPE filone_active_role gauge' "filone_active_role $1"
}
gauge_is() { role_gauge "$1" | cmp -s - "$PROM"; }
stale_gauge() { # stale_gauge <value>
  mkdir -p "$(dirname "$PROM")"
  role_gauge "$1" >"$PROM"
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

# --- claim -------------------------------------------------------------------

before=$failures
new_case "claim on a primary's cluster"
run_role claim
check "succeeds" succeeded
check "opens both gates" eval 'gate_open && bao_gate_open'
check "leaves a running OpenBao alone" not_called "up -d openbao"
check "starts reconcile without waiting for it" called "systemctl start --no-block filone-reconcile.service"
check "records the claim" test -s "$ROOT/mnt/fil-one/control/active-role-claimed"
check "stops a blob sync pass" called "systemctl stop filone-blob-sync.service"
check "before it opens the apps gate" not_called "gate open at stop of the blob sync"
check "publishes the role gauge at 1" gauge_is 1
show_output_on_failure "$before"

before=$failures
new_case "claim while a blob sync pass holds its lock"
mkdir -p "$ROOT/run/fil-one"
python3 -c 'import fcntl, sys, time
lock = open(sys.argv[1], "w")
fcntl.flock(lock, fcntl.LOCK_EX)
open(sys.argv[2], "w").close()
time.sleep(60)' "$ROOT/run/fil-one/blob-sync.lock" "$STUB_STATE/lock-held" &
holder=$!
until [ -e "$STUB_STATE/lock-held" ]; do sleep 0.05; done
FILONE_BLOB_SYNC_LOCK_WAIT=0.2 run_role claim
kill "$holder"
check "fails" failed
check "says what holds it" said "blob sync"
check "leaves the apps gate closed" gate_closed
check "records no claim" test ! -e "$ROOT/mnt/fil-one/control/active-role-claimed"
show_output_on_failure "$before"

before=$failures
new_case "claim that cannot open the apps gate"
mkdir -p "$GATE" # a directory in the gate file's place
run_role claim
check "fails" failed
check "publishes no role gauge" test ! -e "$PROM"
show_output_on_failure "$before"

# description | FILONE_ACTIVE_ROLE, or - for unset | what the case changes | what the refusal says
while IFS='|' read -r description switch change refused; do
  before=$failures
  new_case "claim refused, $description" "$switch"
  eval "$change"
  run_role claim
  check "fails" failed
  check "says '$refused'" said "$refused"
  check "leaves the apps gate closed" gate_closed
  check "records no claim" test ! -e "$ROOT/mnt/fil-one/control/active-role-claimed"
  check "starts nothing" not_called "systemctl start"
  show_output_on_failure "$before"
done <<'CASES'
the switch left out|-|:|FILONE_ACTIVE_ROLE is not true
the switch false|false|:|FILONE_ACTIVE_ROLE is not true
on a machine without Postgres|true|echo FILONE_POSTGRES=false >>"$ROOT/etc/fil-one/node.conf"|runs without Postgres
on a replica's cluster|true|: >"$CLUSTER/standby.signal"|holds standby.signal, so it is a replica
with no cluster|true|rm "$CLUSTER/PG_VERSION"|expected one Postgres cluster
on a non-voter|true|: >"$PERMIT"|this machine's OpenBao is a non-voter
on a machine an operator stood down|true|: >"$STOOD_DOWN"|an operator stood this machine down
CASES

before=$failures
new_case "claim after a boot, OpenBao stopped"
openbao_stopped
echo 3 >"$STUB_STATE/bao-elects-after"
run_role claim
check "succeeds" succeeded
check "starts OpenBao, waits for its leader, then starts reconcile" \
  test "$(grep -oE 'up -d openbao|sys/leader|start --no-block' "$STUB_STATE/calls" | uniq | tr '\n' ,)" = "up -d openbao,sys/leader,start --no-block,"
check "asks until it has one" test "$(grep -c 'sys/leader' "$STUB_STATE/calls")" -eq 4
show_output_on_failure "$before"

before=$failures
new_case "claim with an OpenBao that finds no leader"
echo 1000 >"$STUB_STATE/bao-elects-after"
run_role claim
check "fails" failed
check "says why" said "has no leader"
check "leaves the apps gate closed" gate_closed
show_output_on_failure "$before"

before=$failures
new_case "claim with an OpenBao container that has no gate"
: >"$STUB_STATE/gated"
run_role claim
check "succeeds" succeeded
check "recreates it with the gate" grep -q "up -d openbao" "$STUB_STATE/calls"
show_output_on_failure "$before"

before=$failures
new_case "claim after a switchover, with the permit it had as a non-voter"
with_peer "$FOLLOWS" false
: >"$PERMIT"
own_vote true
run_role claim
check "succeeds" succeeded
check "takes the permit away" test ! -e "$PERMIT"
show_output_on_failure "$before"

# --- release -----------------------------------------------------------------

before=$failures
new_case "release with gated apps running"
mkdir -p "$(dirname "$GATE")"
: >"$GATE"
printf 'filone-apps-piri-0-1\nfilone-ingot\nfilone-apps-piri-1-1\n' | tee "$STUB_STATE/app-containers" >>"$STUB_STATE/gated"
: >"$BAO_GATE"
stale_gauge 1
run_role release
check "succeeds" succeeded
check "closes the apps gate" gate_closed
check "publishes the role gauge at 0" gauge_is 0
check "lowers the gauge only after Ingot stops" not_called "gauge at 0 at stop of filone-ingot"
check "lowers the gauge only after the Piris stop" not_called "gauge at 0 at stop of filone-apps"
check "closes it before it stops anything" not_called "gate open at stop"
check "stops Ingot first" test "$(grep '^docker stop' "$STUB_STATE/calls" | head -1)" = "docker stop filone-ingot"
check "stops every app, then OpenBao" \
  test "$(grep '^docker stop' "$STUB_STATE/calls" | tail -1), $(grep -c '^docker stop' "$STUB_STATE/calls")" = "docker stop filone-openbao, 4"
check "closes OpenBao's gate" bao_gate_closed
check "keeps the gated containers" not_called "docker rm"
show_output_on_failure "$before"

before=$failures
new_case "release with containers deployed before the switch"
printf 'filone-ingot\nfilone-apps-piri-0-1\n' >"$STUB_STATE/app-containers"
printf 'filone-apps-piri-0-1\nfilone-openbao\n' >"$STUB_STATE/stopped"
: >"$STUB_STATE/gated"
run_role release
check "succeeds" succeeded
check "stops only the running one" test "$(grep '^docker stop' "$STUB_STATE/calls")" = "docker stop filone-ingot"
check "removes both, since neither binds the gate" \
  test "$(grep '^docker rm' "$STUB_STATE/calls" | sort | tr '\n' ,)" = "docker rm filone-apps-piri-0-1,docker rm filone-ingot,"
check "removes Ingot only after stopping it" \
  test "$(grep -n 'docker stop filone-ingot' "$STUB_STATE/calls" | cut -d: -f1)" \
  -lt "$(grep -n 'docker rm filone-ingot' "$STUB_STATE/calls" | cut -d: -f1)"
show_output_on_failure "$before"

before=$failures
new_case "release on a non-voter, as in a switchover"
mkdir -p "$(dirname "$GATE")"
: >"$GATE"
: >"$BAO_GATE"
: >"$PERMIT"
run_role release
check "succeeds" succeeded
check "closes the apps gate" gate_closed
check "leaves OpenBao running behind an open gate" eval 'bao_gate_open && not_called "docker stop"'
show_output_on_failure "$before"

before=$failures
new_case "release with no control volume"
rm -rf "$ROOT/mnt/fil-one/control"
run_role release
check "succeeds" succeeded
check "stops OpenBao, since nothing says it is a non-voter" called "docker stop filone-openbao"
show_output_on_failure "$before"

before=$failures
new_case "release with the role off" false
stale_gauge 1
run_role release
check "succeeds" succeeded
check "publishes no role gauge" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "release with no node.conf"
rm "$ROOT/etc/fil-one/node.conf"
echo filone-ingot >"$STUB_STATE/app-containers"
run_role release
check "succeeds" succeeded
check "stops the apps" called "docker stop filone-ingot"
check "says the gauge was not written" said "could not write the role gauge"
show_output_on_failure "$before"

before=$failures
new_case "release where the role gauge cannot be written"
mkdir -p "$ROOT/mnt/fil-one/control/state"
: >"$ROOT/mnt/fil-one/control/state/metrics" # a file in the directory's place
echo filone-ingot >"$STUB_STATE/app-containers"
run_role release
check "succeeds" succeeded
check "stops the apps" called "docker stop filone-ingot"
check "says the gauge was not written" said "could not write the role gauge"
show_output_on_failure "$before"

# --- resume ------------------------------------------------------------------

before=$failures
new_case "resume on a primary's cluster"
run_role resume
check "succeeds" succeeded
check "starts the target" called "systemctl start filone-active.target"
show_output_on_failure "$before"

before=$failures
new_case "resume on a replica's cluster"
: >"$CLUSTER/standby.signal"
run_role resume
check "fails" failed
check "says why" said "holds standby.signal"
check "starts nothing" not_called "systemctl start"
show_output_on_failure "$before"

# description | what sys/leader answers | whether the peer votes
while IFS='|' read -r description answer votes; do
  before=$failures
  new_case "resume while the peer $description"
  with_peer "$answer" "$votes"
  run_role resume
  check "fails" failed
  check "says why" said "machine b's OpenBao leads the node, so machine b was promoted"
  check "starts nothing" not_called "systemctl start"
  run_role claim
  check "the claim refuses too, and leaves the apps gate closed" eval 'failed && gate_closed'
  run_role status
  check "status says it may not take the role" said "may not take it: machine b's OpenBao leads"
  show_output_on_failure "$before"
done <<CASES
leads|$LEADS|
votes, and has yet to elect itself after a restart|$NO_LEADER|true
CASES

before=$failures
new_case "resume while the peer was not promoted"
with_peer "$FOLLOWS" false
run_role resume
check "succeeds" succeeded
check "starts the target" called "systemctl start filone-active.target"
check "prints no note" eval '! said NOTE'
check "keeps the host token off curl's command line" test "$(grep -c host-token "$STUB_STATE/curl-lines")" -eq 0
show_output_on_failure "$before"

# description | what sys/leader answers | whether the peer votes
while IFS='|' read -r description answer votes; do
  before=$failures
  new_case "resume while the peer $description"
  with_peer "$answer" "$votes"
  run_role resume
  check "succeeds, since the operator decides" succeeded
  check "says the peer gave no answer" said "machine b's OpenBao does not say whether it leads"
  show_output_on_failure "$before"
done <<CASES
is unreachable||
answers something else|{"errors":["sealed"]}|
does not say whether it votes|$NO_LEADER|
CASES

before=$failures
new_case "resume after stand-down"
: >"$STOOD_DOWN"
run_role resume
check "succeeds" succeeded
check "removes the record" test ! -e "$STOOD_DOWN"
check "starts the target" called "systemctl start filone-active.target"
show_output_on_failure "$before"

before=$failures
new_case "resume while the target runs"
: >"$STUB_STATE/target-running"
run_role resume
check "succeeds" succeeded
check "says the machine holds the role" said "already holds the active role"
check "starts nothing" not_called "systemctl start"
show_output_on_failure "$before"

# --- reclaim ---------------------------------------------------------------

# description | sys/leader | votes | what the case changes | whether it takes the role | what it says
while IFS='|' read -r description answer votes change takes says; do
  before=$failures
  new_case "reclaim, $description"
  with_peer "$answer" "$votes"
  openbao_stopped
  eval "$change"
  run_role reclaim
  check "succeeds" succeeded
  if [ "$takes" = yes ]; then
    check "starts the target" called "systemctl start filone-active.target"
  else
    check "starts nothing" not_called "systemctl start"
  fi
  [ -z "$says" ] || check "says '$says'" said "$says"
  show_output_on_failure "$before"
done <<CASES
the peer follows|$FOLLOWS|false|:|yes|takes the active role back
the peer restarted and has no leader|$NO_LEADER|false|:|yes|takes the active role back
the peer leads|$LEADS||:|no|machine b was promoted
the peer votes and has yet to elect itself|$NO_LEADER|true|:|no|machine b was promoted
the peer is unreachable|||:|no|does not say whether it was promoted
the peer does not say whether it votes|$NO_LEADER||:|no|does not say whether it was promoted
without a host token to ask with|$FOLLOWS|false|rm "\$ROOT/etc/fil-one/bao-token"|no|does not say whether it was promoted
an operator stood the machine down|$FOLLOWS|false|: >"\$STOOD_DOWN"|no|an operator stood this machine down
on a replica's cluster|$FOLLOWS|false|: >"\$CLUSTER/standby.signal"|no|holds standby.signal
on a non-voter|$FOLLOWS|false|: >"\$PERMIT"|no|is a non-voter
while the target runs|$LEADS||: >"\$STUB_STATE/target-running"|no|
CASES

before=$failures
new_case "reclaim, a node with one machine"
run_role reclaim
check "starts the target" called "systemctl start filone-active.target"
show_output_on_failure "$before"

before=$failures
new_case "reclaim, the role off" false
run_role reclaim
check "succeeds" succeeded
check "starts nothing" not_called "systemctl start"
show_output_on_failure "$before"

# --- stand-down ----------------------------------------------------------------

before=$failures
new_case "stand-down"
: >"$STUB_STATE/target-running"
run_role stand-down
check "succeeds" succeeded
check "leaves a record" test -s "$STOOD_DOWN"
check "stops the target, and waits for the release" called "systemctl stop filone-active.target filone-claim.service"
show_output_on_failure "$before"

# --- boot ------------------------------------------------------------------------

# description | FILONE_ACTIVE_ROLE | what the case changes | OpenBao's gate after
while IFS='|' read -r description switch change gate; do
  before=$failures
  new_case "boot, $description" "$switch"
  eval "$change"
  run_role boot
  check "succeeds" succeeded
  check "OpenBao's gate is $gate" "bao_gate_$gate"
  check "the apps gate is closed" gate_closed
  show_output_on_failure "$before"
done <<'CASES'
a non-voter|true|: >"$PERMIT"|open
a machine that led|true|:|closed
the role off|false|: >"$PERMIT"|closed
CASES

# --- status ------------------------------------------------------------------

before=$failures
new_case "status on a standby"
: >"$CLUSTER/standby.signal"
run_role status
check "succeeds" succeeded
check "says the machine does not hold the role" said "does not hold the active role"
check "says why it may not take it" said "may not take it: the Postgres cluster"
check "says the gate is closed" said "apps gate: closed"
check "says OpenBao's gate is closed" said "OpenBao gate: closed"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
