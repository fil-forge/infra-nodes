#!/usr/bin/env bash
# Tests for scripts/host/switchover-openbao.sh, run from any machine with bash
# 4.4 or later and jq:
#
#   scripts/host/tests/switchover-openbao.test.sh
#
# Covers the arguments and states it refuses, a member recorded at another
# address than its machine's among them, the order of a switchover
# (promote, step down, demote), a run that picks up where an earlier one
# stopped, a leadership this machine takes back, and a step-down after which no
# machine is active.
#
# switchover-openbao.sh runs from a copy in a temporary directory, next to a
# stub lib.sh that answers for the node's configuration and its OpenBao, with a
# stub sleep first on PATH. Every bao call is appended to $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/switchover-openbao-test.XXXXXX")"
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
cp "$SCRIPTS/switchover-openbao.sh" "$HOST/"

# This box is machine a, and machine b is the one to hand over to, both at
# documentation addresses (RFC 5737). The files in $STUB_STATE are the node:
#
#   active        who is the active OpenBao: self, target or nobody
#   votes-a/-b    whether each machine votes: true or false; machine b is not
#                 in the configuration when votes-b is missing
#   step-downs    who is active after each step-down, one line per call; a call
#                 past the last line hands over to the target, and "refused"
#                 is a step-down OpenBao refuses
#   address-a/-b  where the configuration records each machine, when that is not
#                 its own address
#   third-voter   exists when machine c is a third member, which votes
#   stray-member  exists when the configuration lists an id no machine has
#   peer-state    what machine b says about itself: promoted, not-promoted or
#                 nothing without the file
#
# A promote or demote applies at once, unless promote-never-applies or
# demote-never-applies exists. While promote-pending exists, a promote is
# refused as done already and applies all the same, as a second request does
# while autopilot has yet to apply the first.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=staging/test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_MACHINE=a
  FILONE_MACHINE_DIR="$STUB_STATE/node/machines/a" FILONE_BAO_CONTAINER=filone-openbao
  FILONE_OPENBAO_API_PORT=8210 FILONE_OPENBAO_CLUSTER_PORT=8201
  OPENBAO_NODE_ID=filone-staging-test-a
  OPENBAO_ADDRESS=192.0.2.10
  [ ! -e "$STUB_STATE/a-off-link" ] || OPENBAO_ADDRESS=""
}
openbao_peer_link() { [ -n "$FILONE_MACHINE_DIR" ] && [ -n "$OPENBAO_ADDRESS" ]; }
machine_setting() {
  [ "$2" != b ] || [ ! -e "$STUB_STATE/b-off-link" ] || return 0
  case "$2 $3" in
    *" OPENBAO_NODE_ID") echo "filone-staging-test-$2" ;;
    "b OPENBAO_ADDRESS") echo 192.0.2.20 ;;
    "c OPENBAO_ADDRESS") echo 192.0.2.30 ;;
  esac
}
openbao_peers() {
  echo "b 192.0.2.20"
  [ ! -e "$STUB_STATE/third-voter" ] || echo "c 192.0.2.30"
}
recorded_at() { cat "$STUB_STATE/address-$1" 2>/dev/null || echo "$2"; }
peer_state() {
  [ "$*" = "b 192.0.2.20" ] || die "asked for the state of $*"
  cat "$STUB_STATE/peer-state" 2>/dev/null || true
}
take_deploy_lock() { echo "take deploy lock" >>"$STUB_STATE/calls"; }
sync_openbao_permit() { echo "sync permit, machine a votes: $(cat "$STUB_STATE/votes-a")" >>"$STUB_STATE/calls"; }
bao_is_active() { [ "$(cat "$STUB_STATE/active")" = self ]; }
bao_leader_address() {
  case "$(cat "$STUB_STATE/active")" in
    self) echo https://192.0.2.10:8210 ;;
    target) echo https://192.0.2.20:8210 ;;
  esac
}
raft_configuration() {
  [ "${BAO_TOKEN:-}" = root-token ] || { echo "Code: 403. Errors: * permission denied" >&2; return 2; }
  local b="" c=""
  [ ! -e "$STUB_STATE/third-voter" ] ||
    c=', {"node_id": "filone-staging-test-c", "address": "192.0.2.30:8201", "voter": true}'
  [ ! -e "$STUB_STATE/stray-member" ] ||
    c=', {"node_id": "filone-staging-test", "address": "192.0.2.10:8201", "voter": false}'
  [ ! -e "$STUB_STATE/votes-b" ] ||
    b=", {\"node_id\": \"filone-staging-test-b\", \"address\": \"$(recorded_at b 192.0.2.20:8201)\", \"voter\": $(cat "$STUB_STATE/votes-b")}"
  echo "{\"data\": {\"config\": {\"servers\": [
    {\"node_id\": \"filone-staging-test-a\", \"address\": \"$(recorded_at a 192.0.2.10:8201)\", \"voter\": $(cat "$STUB_STATE/votes-a")}$b$c]}}}"
}
raft_voters() {
  jq -r '[.data.config.servers[] | select(.voter) | .node_id] | join(" ")' <<<"$1"
}
bao() {
  [ "${BAO_TOKEN:-}" = root-token ] || die "bao ran without the root token"
  echo "bao $*" >>"$STUB_STATE/calls"
  local votes
  case "$*" in
    "read -format=json sys/storage/raft/autopilot/state")
      local healthy=true
      [ ! -e "$STUB_STATE/target-unhealthy" ] || healthy=false
      echo "{\"data\": {\"servers\": {\"filone-staging-test-b\": {\"healthy\": $healthy}}}}" ;;
    "operator raft promote filone-staging-test-b")
      [ -e "$STUB_STATE/promote-never-applies" ] || echo true >"$STUB_STATE/votes-b"
      [ ! -e "$STUB_STATE/promote-pending" ] ||
        { echo "Code: 500. Errors: * server is not a non-voter" >&2; return 2; } ;;
    "operator raft demote filone-staging-test-"[ab])
      # The file of the machine the id ends in.
      votes="${!#}"
      votes="$STUB_STATE/votes-${votes: -1}"
      [ "$(cat "$votes")" = true ] ||
        { echo "Code: 500. Errors: * server is already a non-voter" >&2; return 2; }
      [ -e "$STUB_STATE/demote-never-applies" ] || echo false >"$votes" ;;
    "operator step-down")
      local next
      next="$(sed -n 1p "$STUB_STATE/step-downs")"
      sed -i.bak 1d "$STUB_STATE/step-downs"
      [ "$next" != refused ] || { echo "Code: 500. Errors: * step-down failed" >&2; return 2; }
      echo "${next:-target}" >"$STUB_STATE/active" ;;
    *) die "unexpected bao $*" ;;
  esac
}
STUB
printf '#!/usr/bin/env bash\n:\n' >"$BIN/sleep"
chmod +x "$BIN"/*

# A node before a switchover: this machine is active and the only voter, and
# machine b is a healthy non-voter.
new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  mkdir -p "$STUB_STATE"
  : >"$STUB_STATE/calls"
  : >"$STUB_STATE/step-downs"
  echo self >"$STUB_STATE/active"
  echo true >"$STUB_STATE/votes-a"
  echo false >"$STUB_STATE/votes-b"
}

# run_switchover [argument...]: with the root token on stdin.
run_switchover() {
  status=0
  PATH="$BIN:$PATH" SWITCHOVER_TRIES=3 SWITCHOVER_RETRY_SECONDS=0 \
    bash "$HOST/switchover-openbao.sh" "$@" <<<"${ROOT_TOKEN-root-token}" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
not_said() { ! said "$1"; }
# The output with its lines joined, for a sentence that spans two.
said_unwrapped() { grep -qF -- "$1" < <(tr -s ' \n' ' ' <"$CASE/output"); }
called() { grep -qxF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! grep -qF -- "$1" "$STUB_STATE/calls"; }
called_times() { [ "$(grep -cxF -- "$2" "$STUB_STATE/calls")" -eq "$1" ]; }
# The calls that change the node, in the order they were made.
changes() { grep -E 'promote|demote|step-down' "$STUB_STATE/calls" | tr '\n' ';'; }
changed() { [ "$(changes)" = "$1" ]; }
voters() { [ "$(cat "$STUB_STATE/votes-a") $(cat "$STUB_STATE/votes-b")" = "$1" ]; }
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  echo "       changes: $(changes)"
}

PROMOTE="bao operator raft promote filone-staging-test-b"
STEP_DOWN="bao operator step-down"
DEMOTE_SELF="bao operator raft demote filone-staging-test-a"
DEMOTE_TARGET="bao operator raft demote filone-staging-test-b"

echo "switchover-openbao.sh"

# --- What it refuses -----------------------------------------------------------

# Each line: the arguments, then what the refusal says.
while IFS='|' read -r args reason; do
  new_case "argument '$args'"
  before=$failures
  # shellcheck disable=SC2086 # split into its words on purpose
  run_switchover $args
  check "exits non-zero" failed
  check "says why" said "$reason"
  check "changes nothing" changed ""
  show_output_on_failure "$before"
done <<'CASES'
|pass the letter of the machine to hand over to
b b|pass the letter of the machine to hand over to
B|the machine to hand over to is 'B'
bc|the machine to hand over to is 'bc'
a|this is machine a
CASES

new_case "this machine off the peer link"
touch "$STUB_STATE/a-off-link"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says why" said "this machine is not on the OpenBao peer link"
show_output_on_failure "$before"

new_case "machine b off the peer link"
touch "$STUB_STATE/b-off-link"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says why" said "machine b is not on the peer link"
show_output_on_failure "$before"

new_case "no root token given"
before=$failures
ROOT_TOKEN="" run_switchover b
check "exits non-zero" failed
check "says so" said "no root token given"
check "changes nothing" changed ""
show_output_on_failure "$before"

new_case "a token OpenBao refuses"
before=$failures
ROOT_TOKEN=another-token run_switchover b
check "exits non-zero" failed
check "says so" said "could not read the Raft configuration with that token"
show_output_on_failure "$before"

new_case "machine b not in the Raft configuration"
rm "$STUB_STATE/votes-b"
before=$failures
run_switchover b
check "exits non-zero" failed
check "points at the join" said "join-openbao.sh on machine b"
check "changes nothing" changed ""
show_output_on_failure "$before"

new_case "this machine recorded at a loopback address"
echo 127.0.0.1:8201 >"$STUB_STATE/address-a"
before=$failures
run_switchover b
check "exits non-zero" failed
check "names the member and both addresses" said "filone-staging-test-a at 127.0.0.1:8201, and
       machines/a/machine.env puts it at 192.0.2.10:8201"
check "says to promote machine b and rejoin this one" said "promote machine b with promote-openbao.sh unless it leads already, and run
       'rejoin-openbao.sh b' here"
check "changes nothing" changed ""
show_output_on_failure "$before"

new_case "machine b recorded at another address"
echo 192.0.2.99:8201 >"$STUB_STATE/address-b"
before=$failures
run_switchover b
check "exits non-zero" failed
check "names the member and both addresses" said "filone-staging-test-b at 192.0.2.99:8201, and
       machines/b/machine.env puts it at 192.0.2.20:8201"
check "says to rejoin machine b to this one" said "'rejoin-openbao.sh a' there"
check "changes nothing" changed ""
show_output_on_failure "$before"

new_case "both machines recorded at other addresses"
echo 127.0.0.1:8201 >"$STUB_STATE/address-a"
echo 192.0.2.99:8201 >"$STUB_STATE/address-b"
before=$failures
run_switchover b
check "exits non-zero" failed
# A promotion of machine b needs its own entry right.
check "names machine b, whose rejoin comes first" said "filone-staging-test-b at 192.0.2.99:8201"
check "leaves the promotion for the next run" eval '! said "promote machine b"'
show_output_on_failure "$before"

new_case "a member no machine has the id of"
touch "$STUB_STATE/stray-member"
before=$failures
run_switchover b
check "exits non-zero" failed
check "names the member" said "filone-staging-test at 192.0.2.10:8201, and no
       machine.env"
check "changes nothing" changed ""
show_output_on_failure "$before"

# A run after the switchover that left two voters and no leader.
new_case "two voters, neither active, and this machine at a loopback address"
echo nobody >"$STUB_STATE/active"
echo true >"$STUB_STATE/votes-b"
echo 127.0.0.1:8201 >"$STUB_STATE/address-a"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says to promote machine b, not to restart" said "promote machine b with promote-openbao.sh"
show_output_on_failure "$before"

new_case "neither machine active"
echo nobody >"$STUB_STATE/active"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says what to restart" eval 'said "neither this machine nor machine b is the active OpenBao" && said "docker restart"'
check "does not name the promotion, since machine b does not vote" not_said "promote-openbao.sh"
check "changes nothing" changed ""
show_output_on_failure "$before"

new_case "neither machine active, and machine b, a voter, does not answer"
echo nobody >"$STUB_STATE/active"
echo true >"$STUB_STATE/votes-b"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says there is no quorum" said_unwrapped "While its OpenBao is down there is no quorum, and no restart here brings a leader back."
check "names the promotion and its condition" said_unwrapped \
  "Once you know that machine b's OpenBao is stopped and stays stopped, run 'scripts/host/promote-openbao.sh' on this machine"
check "says machine b needs a rejoin" said_unwrapped "Machine b then needs a rejoin."
check "advises no restart" not_said "docker restart"
check "changes nothing" changed ""
show_output_on_failure "$before"

# Promoting next to an OpenBao that runs gives the node two stores.
new_case "neither machine active, and machine b, a voter, answers"
echo nobody >"$STUB_STATE/active"
echo true >"$STUB_STATE/votes-b"
echo promoted >"$STUB_STATE/peer-state"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says what to restart" said "docker restart"
check "does not name the promotion" not_said "promote-openbao.sh"
show_output_on_failure "$before"

new_case "machine b not healthy"
touch "$STUB_STATE/target-unhealthy"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says so" said "does not report filone-staging-test-b as healthy"
check "changes nothing" changed ""
show_output_on_failure "$before"

# --- The switchover ------------------------------------------------------------

new_case "a switchover"
before=$failures
run_switchover b
check "succeeds" succeeded
check "promotes machine b, steps down, then demotes this machine" \
  changed "$PROMOTE;$STEP_DOWN;$DEMOTE_SELF;"
check "leaves machine b the only voter" voters "false true"
check "records this machine's permit once it no longer votes" called "sync permit, machine a votes: false"
check "holds the deploy lock" called "take deploy lock"
check "says machine b leads" said "machine b leads the node's OpenBao as its only voter"
show_output_on_failure "$before"

new_case "a promote OpenBao refuses as done already"
touch "$STUB_STATE/promote-pending"
before=$failures
run_switchover b
check "succeeds" succeeded
check "goes on to step down" called "$STEP_DOWN"
show_output_on_failure "$before"

new_case "a promote that never applies"
touch "$STUB_STATE/promote-never-applies"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says machine b is still a non-voter" said "machine b is still a non-voter"
check "does not step down" not_called "step-down"
show_output_on_failure "$before"

# --- A run after one that stopped ----------------------------------------------

new_case "machine b a voter already"
echo true >"$STUB_STATE/votes-b"
before=$failures
run_switchover b
check "succeeds" succeeded
check "steps down and demotes this machine, without another promote" \
  changed "$STEP_DOWN;$DEMOTE_SELF;"
show_output_on_failure "$before"

new_case "machine b active already, and this machine still a voter"
echo target >"$STUB_STATE/active"
echo true >"$STUB_STATE/votes-b"
before=$failures
run_switchover b
check "succeeds" succeeded
check "only demotes this machine" changed "$DEMOTE_SELF;"
check "holds the deploy lock" called "take deploy lock"
show_output_on_failure "$before"

new_case "a switchover that is complete"
echo target >"$STUB_STATE/active"
echo false >"$STUB_STATE/votes-a"
echo true >"$STUB_STATE/votes-b"
before=$failures
run_switchover b
check "succeeds" succeeded
check "changes nothing" changed ""
show_output_on_failure "$before"

# --- A step-down that does not hand over -----------------------------------------

new_case "a leadership this machine takes back once"
echo self >"$STUB_STATE/step-downs"
before=$failures
run_switchover b
check "succeeds" succeeded
check "steps down a second time" changed "$PROMOTE;$STEP_DOWN;$STEP_DOWN;$DEMOTE_SELF;"
show_output_on_failure "$before"

new_case "a leadership this machine takes back every time"
printf 'self\nself\nself\nself\n' >"$STUB_STATE/step-downs"
before=$failures
run_switchover b
check "exits non-zero" failed
check "steps down three times, then makes machine b a non-voter again" \
  changed "$PROMOTE;$STEP_DOWN;$STEP_DOWN;$STEP_DOWN;$DEMOTE_TARGET;"
check "leaves this machine the only voter" voters "true false"
check "says the node is as it was" said "Machine b is a
       non-voter again"
show_output_on_failure "$before"

new_case "a leadership taken back, and a machine b that stays a voter"
printf 'self\nself\nself\n' >"$STUB_STATE/step-downs"
touch "$STUB_STATE/demote-never-applies"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says the node has two voters" said "the node has two voters"
check "names the command that fixes it" said "bao operator raft demote filone-staging-test-b"
show_output_on_failure "$before"

new_case "a step-down OpenBao refuses"
echo refused >"$STUB_STATE/step-downs"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says the node has two voters" said "the node has two voters"
check "says to run it again" said "Run this again"
show_output_on_failure "$before"

new_case "no machine active after the step-down"
echo nobody >"$STUB_STATE/step-downs"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says what to restart" said "no machine became active after the step-down"
check "steps down once and demotes nobody" changed "$PROMOTE;$STEP_DOWN;"
show_output_on_failure "$before"

new_case "a demote of this machine that never applies"
touch "$STUB_STATE/demote-never-applies"
before=$failures
run_switchover b
check "exits non-zero" failed
check "says the node has two voters" said "this machine is still a voter, so the node has two voters"
show_output_on_failure "$before"

new_case "a third member that votes"
touch "$STUB_STATE/third-voter"
before=$failures
run_switchover b
check "exits non-zero" failed
check "names the voters" said "the Raft voters are 'filone-staging-test-b filone-staging-test-c'"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
