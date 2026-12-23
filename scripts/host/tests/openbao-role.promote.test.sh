#!/usr/bin/env bash
# Tests for scripts/host/openbao-role.sh promote, run from any machine with
# bash 4.4 or later and jq:
#
#   scripts/host/tests/openbao-role.promote.test.sh
#
# Covers what it refuses (a machine off the peer link, a sealed OpenBao, an
# entry that is missing or at another address, a leader that answers), the
# peers.json it writes, the restart, the wait for this machine to lead as the
# only voter, and the correction of autopilot's record. Also what the script does
# before any subcommand runs: a missing or unknown subcommand, and --help.
#
# openbao-role.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for the node's configuration and its OpenBao. Stub
# docker, stat, install and sleep commands come first on PATH. Every bao call,
# install and restart is appended to $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/openbao-role-promote-test.XXXXXX")"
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
cp "$SCRIPTS/openbao-role.sh" "$HOST/"

# This box is machine b at a documentation address (RFC 5737). Its OpenBao is
# unsealed unless sealed exists and active once active exists. configuration is
# what the Raft configuration read returns. A write finds a leader while
# leader-answers exists. autopilot is what the promote call meets: a non-voter
# to promote, a voter already, or a policy that denies the call.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=staging/test FILONE_MACHINE=b
  FILONE_MACHINE_DIR="$STUB_STATE/node/machines/b"
  FILONE_CONTROL_DIR="$STUB_STATE/control" FILONE_BAO_CONTAINER=filone-openbao
  FILONE_OPENBAO_CLUSTER_PORT=8201 FILONE_OPENBAO_GATE=/gate/openbao FILONE_NODE_DIR="$STUB_STATE/node"
  OPENBAO_NODE_ID=filone-staging-test-b
  OPENBAO_ADDRESS=192.0.2.20
  [ ! -e "$STUB_STATE/b-off-link" ] || OPENBAO_ADDRESS=""
}
openbao_peer_link() { [ -n "$FILONE_MACHINE_DIR" ] && [ -n "$OPENBAO_ADDRESS" ]; }
bao_is_unsealed() { [ ! -e "$STUB_STATE/sealed" ]; }
bao_is_active() { [ -e "$STUB_STATE/active" ]; }
take_deploy_lock() { echo "take deploy lock" >>"$STUB_STATE/calls"; }
remove_openbao_permit() { echo "remove permit" >>"$STUB_STATE/calls"; }
sync_openbao_permit() { echo "sync permit" >>"$STUB_STATE/calls"; }
# The machine takes its role at run time and may not run OpenBao while
# gate-closed exists; peer-state is what machine a says about itself.
is_active_role_enforced() { [ -e "$STUB_STATE/gate-closed" ]; }
openbao_may_run() { [ ! -e "$STUB_STATE/gate-closed" ]; }
openbao_peers() { echo "a 192.0.2.10"; }
peer_state() { cat "$STUB_STATE/peer-state" 2>/dev/null || true; }
open_gate() { echo "open gate $1" >>"$STUB_STATE/calls"; }
start_openbao() { echo "start openbao" >>"$STUB_STATE/calls"; }
raft_configuration() { cat "$STUB_STATE/configuration"; }
raft_voters() {
  jq -r '[.data.config.servers[] | select(.voter) | .node_id] | join(" ")' <<<"$1"
}
bao() {
  [ -z "${BAO_TOKEN:-}" ] || die "bao ran under another token than the host token"
  echo "bao $* timeout=${BAO_CLIENT_TIMEOUT:-} retries=${BAO_MAX_RETRIES:-}" >>"$STUB_STATE/calls"
  case "$*" in
    "token renew") [ -e "$STUB_STATE/leader-answers" ] ;;
    "operator raft promote filone-staging-test-b")
      case "$(cat "$STUB_STATE/autopilot")" in
        non-voter) echo "Server promoted successfully!" ;;
        voter) echo "Code: 500. Errors: * server is not a non-voter" >&2; return 2 ;;
        denied) echo "Code: 403. Errors: * permission denied" >&2; return 2 ;;
      esac ;;
    *) die "unexpected bao $*" ;;
  esac
}
STUB

# docker restart: OpenBao reads peers.json at its start. It keeps the file for
# the test to read as peers-taken, deletes it, and leads as the only voter under
# the id the file names. While stays-sealed exists it cannot read the file and
# leaves it. A file naming another id than OpenBao runs under is taken, and
# nobody leads. While keeps-configuration exists it leads on the configuration
# it had.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
[ "$1" = restart ] || exit 0
peers="$STUB_STATE/control/openbao/raft/peers.json"
[ -e "$peers" ] || exit 0
[ ! -e "$STUB_STATE/stays-sealed" ] || exit 0
mv "$peers" "$STUB_STATE/peers-taken"
[ ! -e "$STUB_STATE/keeps-configuration" ] || { touch "$STUB_STATE/active"; exit 0; }
id="$(jq -r '.[0].id' "$STUB_STATE/peers-taken")"
address="$(jq -r '.[0].address' "$STUB_STATE/peers-taken")"
printf '{"data": {"config": {"servers": [{"node_id": "%s", "address": "%s", "voter": true}]}}}\n' \
  "$id" "$address" >"$STUB_STATE/configuration"
[ "$id" != "$OPENBAO_RUNS_AS" ] || touch "$STUB_STATE/active"
STUB
# The Raft directory belongs to the image's openbao user.
printf '#!/usr/bin/env bash\necho "100 1000"\n' >"$BIN/stat"
# install ... /dev/stdin <file>: records its arguments and writes the file.
cat >"$BIN/install" <<'STUB'
#!/usr/bin/env bash
echo "install $*" >>"$STUB_STATE/calls"
cat >"${!#}"
STUB
printf '#!/usr/bin/env bash\n:\n' >"$BIN/sleep"
chmod +x "$BIN"/*

configuration() { # configuration <voter of a> <voter of b, or "absent"> [address of b]
  local b=""
  [ "$2" = absent ] ||
    b=", {\"node_id\": \"filone-staging-test-b\", \"address\": \"${3:-192.0.2.20:8201}\", \"voter\": $2}"
  cat >"$STUB_STATE/configuration" <<JSON
{"data": {"config": {"servers": [
  {"node_id": "filone-staging-test", "address": "192.0.2.10:8201", "voter": $1}$b
]}}}
JSON
}

# A standby whose leader is lost: machine a votes, machine b does not, and no
# write finds a leader.
new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  mkdir -p "$STUB_STATE/control/openbao/raft"
  : >"$STUB_STATE/calls"
  echo non-voter >"$STUB_STATE/autopilot"
  configuration true false
}

run_promote() { run_role promote "$@"; }
run_role() { # run_role [argument...]: the script with these arguments alone
  status=0
  PATH="$BIN:$PATH" PROMOTE_TRIES=3 PROMOTE_RETRY_SECONDS=0 \
    OPENBAO_RUNS_AS="${OPENBAO_RUNS_AS-filone-staging-test-b}" \
    bash "$HOST/openbao-role.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
not_said() { ! said "$1"; }
called_nothing() { [ ! -s "$STUB_STATE/calls" ]; }
exited() { [ "$status" -eq "$1" ]; }
wrote_no_peers_file() { not_called "install " && not_called "docker restart"; }
peers_taken() { # peers_taken <expected JSON>
  [ "$(jq -c . "$STUB_STATE/peers-taken" 2>/dev/null)" = "$1" ]
}
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

echo "openbao-role.sh promote"

# --- The subcommand ------------------------------------------------------------

# "promotes" is close to a real subcommand, and is not one.
for arguments in "" "promotes" "demote b"; do
  new_case "the subcommand '$arguments'"
  before=$failures
  # shellcheck disable=SC2086 # split into its words on purpose
  run_role $arguments
  check "exits 2" exited 2
  check "prints the usage" said "scripts/host/openbao-role.sh switchover <letter"
  check "leaves out the rest of the header" not_said "What it does, in order"
  check "calls nothing" called_nothing
  show_output_on_failure "$before"
done

for arguments in "--help" "-h" "promote --help" "switchover --help" "rejoin -h"; do
  new_case "$arguments"
  before=$failures
  # shellcheck disable=SC2086 # split into its words on purpose
  run_role $arguments
  check "succeeds" succeeded
  check "describes promote" said "Makes this machine's OpenBao the leader and only voter"
  check "describes switchover" said "Hands the leadership from this machine's OpenBao"
  check "describes rejoin" said "Rejoins this machine's OpenBao to the node's store"
  check "ends before the code" not_said "set -euo pipefail"
  check "calls nothing" called_nothing
  show_output_on_failure "$before"
done

# --- What it refuses -----------------------------------------------------------

new_case "an argument"
before=$failures
run_promote now
check "exits non-zero" failed
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

new_case "this machine off the peer link"
touch "$STUB_STATE/b-off-link"
before=$failures
run_promote
check "exits non-zero" failed
check "says why" said "this machine is not on the OpenBao peer link"
show_output_on_failure "$before"

new_case "a sealed OpenBao"
touch "$STUB_STATE/sealed"
before=$failures
run_promote
check "exits non-zero" failed
check "says why" said "OpenBao is not running unsealed"
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

new_case "a configuration that does not list this machine"
configuration true absent
before=$failures
run_promote
check "exits non-zero" failed
check "says so" said "does not list filone-staging-test-b"
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

new_case "a configuration that lists this machine at another address"
configuration true false 192.0.2.99:8201
before=$failures
run_promote
check "exits non-zero" failed
check "names both addresses" said "at 192.0.2.99:8201, and"
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

new_case "a leader that answers a write"
touch "$STUB_STATE/leader-answers"
before=$failures
run_promote
check "exits non-zero" failed
check "points at the switchover" said "run 'openbao-role.sh switchover' there"
check "asks once, for 40 seconds, without retries" called "bao token renew timeout=40s retries=0"
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

# --- The promotion -------------------------------------------------------------

new_case "a standby whose leader is lost"
before=$failures
run_promote
check "succeeds" succeeded
check "names this machine as the only voter, at its recorded id and address" \
  peers_taken '[{"id":"filone-staging-test-b","address":"192.0.2.20:8201","non_voter":false}]'
check "gives the file the Raft directory's owner, readable by it alone" \
  called "install -o 100 -g 1000 -m 0600 /dev/stdin $STUB_STATE/control/openbao/raft/peers.json"
check "holds the deploy lock" called "take deploy lock"
check "restarts OpenBao" called "docker restart filone-openbao"
check "takes the permit away before it writes the file, and reads it back at the end" \
  test "$(grep -oE '^(remove permit|install|docker restart|sync permit)' "$STUB_STATE/calls" | tr '\n' ,)" = "remove permit,install,docker restart,sync permit,"
check "starts nothing that runs already" not_called "start openbao"
check "makes this machine a voter in autopilot's record" \
  called "bao operator raft promote filone-staging-test-b"
check "says this machine leads" said "machine b leads the node's OpenBao as its only voter"
show_output_on_failure "$before"

new_case "a voter whose leader is lost part-way through a switchover"
configuration true true
before=$failures
run_promote
check "succeeds" succeeded
check "restarts OpenBao on peers.json" called "docker restart filone-openbao"
show_output_on_failure "$before"

new_case "the only voter, which does not lead"
configuration false true
before=$failures
run_promote
check "succeeds" succeeded
check "restarts OpenBao on peers.json" called "docker restart filone-openbao"
show_output_on_failure "$before"

new_case "a machine that already leads as the only voter"
configuration false true
touch "$STUB_STATE/active"
echo voter >"$STUB_STATE/autopilot"
before=$failures
run_promote
check "succeeds" succeeded
check "changes nothing" wrote_no_peers_file
check "asks for no leader" not_called "bao token renew"
check "accepts that autopilot records a voter already" said "it is one already"
show_output_on_failure "$before"

# --- A promotion that does not take ----------------------------------------------

new_case "an OpenBao that cannot read peers.json"
touch "$STUB_STATE/stays-sealed"
before=$failures
run_promote
check "exits non-zero" failed
check "says the file was not taken" said "OpenBao has not taken"
check "leaves autopilot alone" not_called "raft promote"
show_output_on_failure "$before"

new_case "an OpenBao that runs under another id than the configuration lists"
before=$failures
OPENBAO_RUNS_AS=filone-staging-test-other run_promote
check "exits non-zero" failed
check "says this machine does not lead" said "does not lead as the only voter"
check "leaves autopilot alone" not_called "raft promote"
show_output_on_failure "$before"

new_case "a promotion cut short by a reboot, OpenBao's gate closed"
touch "$STUB_STATE/gate-closed"
before=$failures
run_promote
check "succeeds" succeeded
check "opens the gate, starts OpenBao and goes on" \
  test "$(grep -oE '^(open gate|start openbao|install)' "$STUB_STATE/calls" | tr '\n' ,)" = "open gate,start openbao,install,"
show_output_on_failure "$before"

new_case "OpenBao's gate closed on a machine that was replaced"
touch "$STUB_STATE/gate-closed"
echo promoted >"$STUB_STATE/peer-state"
before=$failures
run_promote
check "exits non-zero" failed
check "names the script that brings the machine back" said "openbao-role.sh rejoin a"
check "starts nothing" not_called "start openbao"
check "changes nothing" wrote_no_peers_file
show_output_on_failure "$before"

new_case "an OpenBao that leads with another voter still listed"
touch "$STUB_STATE/keeps-configuration"
before=$failures
run_promote
check "exits non-zero" failed
check "says this machine does not lead as the only voter" said "does not lead as the only voter"
show_output_on_failure "$before"

new_case "a host policy that predates promotions"
echo denied >"$STUB_STATE/autopilot"
before=$failures
run_promote
check "exits non-zero" failed
check "says this machine leads" said "this machine leads"
check "names the script that writes the policy" said "provision-host-token.sh"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
