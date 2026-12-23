#!/usr/bin/env bash
# Tests for scripts/host/active-role.sh, run from any machine:
#
#   scripts/host/tests/active-role.test.sh
#
# The claim opens the apps gate only on a disk that shows a primary's Postgres
# cluster, on a machine whose node.conf sets FILONE_ACTIVE_ROLE=true. The
# release closes the gate before it stops the apps, Ingot first. resume starts
# the target only where the claim would succeed, which it does not while the
# node's other machine leads OpenBao, and once this machine's OpenBao has a
# leader.
#
# Stub docker answers `compose config` with the case's platform definition and
# `ps` with the case's app containers; stub systemctl reports the target as
# running when the case says so. Every call goes to $STUB_STATE/calls, and stub
# rm and docker record when the gate was open. The script and lib.sh are copied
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
  compose) cat "$STUB_STATE/platform.json" ;;
  ps) cat "$STUB_STATE/app-containers" 2>/dev/null || true ;;
  inspect)
    case "$3" in
      '{{.State.Running}}') if listed "$4" stopped; then echo false; else echo true; fi ;;
      *) ! listed "$4" gated || echo "$GATE" ;;
    esac
    ;;
  stop)
    if [ -e "$GATE" ]; then echo "gate open at stop of $2" >>"$STUB_STATE/calls"; fi
    echo "$2"
    ;;
  rm) echo "$2" ;;
  exec)
    # This machine's own sys/leader: no leader for the first bao-elects-after
    # questions, then one.
    asked="$(cat "$STUB_STATE/bao-asked" 2>/dev/null || echo 0)"
    echo $((asked + 1)) >"$STUB_STATE/bao-asked"
    [ "$asked" -lt "$(cat "$STUB_STATE/bao-elects-after" 2>/dev/null || echo 0)" ] || echo https://leader
    ;;
  *) exit 2 ;;
esac
STUB
printf '#!/usr/bin/env bash\n' >"$BIN/sleep"
# The peer's sys/leader: the text of peer-answer, or no answer without it. Only
# a call that pins the peer's committed certificate gets one.
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl ${*: -1}" >>"$STUB_STATE/calls"
[[ " $* " == *" --cacert "*"/machines/b/openbao.crt "* ]] || exit 60
cat "$STUB_STATE/peer-answer" 2>/dev/null || exit 7
STUB
cat >"$BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$1" in
  is-active) [ -e "$STUB_STATE/target-running" ] ;;
  *) exit 0 ;;
esac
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
  CLUSTER="$ROOT/var/lib/postgresql/18/docker"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/opt/fil-one/nodes/$NODE" "$ROOT/mnt/fil-one/control" \
    "$CLUSTER" "$SRC" "$STUB_STATE"
  : >"$STUB_STATE/calls"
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
# Machine b's OpenBao answers <answer>, or nothing without one.
with_peer() { # with_peer [answer]
  local letter dir
  for letter in a b; do
    dir="$ROOT/opt/fil-one/nodes/$NODE/machines/$letter"
    mkdir -p "$dir"
    printf 'OPENBAO_NODE_ID=%s\nOPENBAO_ADDRESS=192.0.2.%s\n' "$letter" "$([ "$letter" = a ] && echo 1 || echo 2)" >"$dir/machine.env"
    echo certificate >"$dir/openbao.crt"
  done
  echo FILONE_MACHINE=a >>"$ROOT/etc/fil-one/node.conf"
  [ "$#" -eq 0 ] || printf '%s\n' "$1" >"$STUB_STATE/peer-answer"
}

run_role() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" GATE="$GATE" \
    bash "$SRC/active-role.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qxF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! grep -qF -- "$1" "$STUB_STATE/calls"; }
gate_open() { [ -e "$GATE" ]; }
gate_closed() { [ ! -e "$GATE" ]; }

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

# --- claim -------------------------------------------------------------------

before=$failures
new_case "claim on a primary's cluster"
run_role claim
check "succeeds" succeeded
check "opens the apps gate" gate_open
check "starts reconcile without waiting for it" called "systemctl start --no-block filone-reconcile.service"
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
  check "starts nothing" not_called "systemctl start"
  show_output_on_failure "$before"
done <<'CASES'
the switch left out|-|:|FILONE_ACTIVE_ROLE is not true
the switch false|false|:|FILONE_ACTIVE_ROLE is not true
on a machine without Postgres|true|echo FILONE_POSTGRES=false >>"$ROOT/etc/fil-one/node.conf"|runs without Postgres
on a replica's cluster|true|: >"$CLUSTER/standby.signal"|holds standby.signal, so it is a replica
with no cluster|true|rm "$CLUSTER/PG_VERSION"|expected one Postgres cluster
CASES

# --- release -----------------------------------------------------------------

before=$failures
new_case "release with gated apps running"
mkdir -p "$(dirname "$GATE")"
: >"$GATE"
printf 'filone-apps-piri-0-1\nfilone-ingot\nfilone-apps-piri-1-1\n' | tee "$STUB_STATE/app-containers" >"$STUB_STATE/gated"
run_role release
check "succeeds" succeeded
check "closes the apps gate" gate_closed
check "closes it before it stops anything" not_called "gate open at stop"
check "stops Ingot first" test "$(grep '^docker stop' "$STUB_STATE/calls" | head -1)" = "docker stop filone-ingot"
check "stops every app" test "$(grep -c '^docker stop' "$STUB_STATE/calls")" -eq 3
check "keeps the gated containers" not_called "docker rm"
show_output_on_failure "$before"

before=$failures
new_case "release with containers deployed before the switch"
printf 'filone-ingot\nfilone-apps-piri-0-1\n' >"$STUB_STATE/app-containers"
echo filone-apps-piri-0-1 >"$STUB_STATE/stopped"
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
new_case "release with no control volume and nothing running" false
rm -rf "$ROOT/mnt/fil-one/control"
run_role release
check "succeeds" succeeded
check "stops nothing" not_called "docker stop"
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

before=$failures
new_case "resume while the peer's OpenBao leads"
with_peer '{"is_self":true}'
run_role resume
check "fails" failed
check "says why" said "machine b's OpenBao leads the node, so machine b was promoted"
check "starts nothing" not_called "systemctl start"
run_role claim
check "the claim refuses too" failed
check "and leaves the apps gate closed" gate_closed
run_role status
check "status says it may not take the role" said "may not take it: machine b's OpenBao leads"
show_output_on_failure "$before"

before=$failures
new_case "resume while the peer's OpenBao follows"
with_peer '{"is_self":false,"leader_address":"https://192.0.2.1:8210"}'
run_role resume
check "succeeds" succeeded
check "asks the peer on its peer port" called "curl https://192.0.2.2:8210/v1/sys/leader"
check "starts the target" called "systemctl start filone-active.target"
show_output_on_failure "$before"

# description | what the peer answers, or - for nothing
while IFS='|' read -r description answer; do
  before=$failures
  new_case "resume while the peer $description"
  if [ "$answer" = - ]; then with_peer; else with_peer "$answer"; fi
  run_role resume
  check "succeeds, since the operator decides" succeeded
  check "says the peer gave no answer" said "machine b's OpenBao does not say whether it leads"
  show_output_on_failure "$before"
done <<'CASES'
is unreachable|-
answers something else|{"errors":["sealed"]}
CASES

before=$failures
new_case "resume before this machine's OpenBao has a leader"
echo 3 >"$STUB_STATE/bao-elects-after"
run_role resume
check "succeeds" succeeded
check "starts the target only once it has one" \
  test "$(grep -c '^docker exec' <(sed '/^systemctl start filone-active.target$/q' "$STUB_STATE/calls"))" -eq 4
show_output_on_failure "$before"

before=$failures
new_case "resume with an OpenBao that finds no leader"
echo 1000 >"$STUB_STATE/bao-elects-after"
run_role resume
check "fails" failed
check "says why" said "has no leader"
check "starts nothing" not_called "systemctl start"
show_output_on_failure "$before"

before=$failures
new_case "resume with OpenBao not running"
echo filone-openbao >"$STUB_STATE/stopped"
run_role resume
check "succeeds, since reconcile starts OpenBao" succeeded
check "does not wait for it" not_called "docker exec"
show_output_on_failure "$before"

before=$failures
new_case "resume while the target runs"
: >"$STUB_STATE/target-running"
run_role resume
check "succeeds" succeeded
check "says the machine holds the role" said "already holds the active role"
check "starts nothing" not_called "systemctl start"
show_output_on_failure "$before"

# --- status ------------------------------------------------------------------

before=$failures
new_case "status on a standby"
: >"$CLUSTER/standby.signal"
run_role status
check "succeeds" succeeded
check "says the machine does not hold the role" said "does not hold the active role"
check "says why it may not take it" said "may not take it: the Postgres cluster"
check "says the gate is closed" said "apps gate: closed"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
