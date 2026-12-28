#!/usr/bin/env bash
# Tests for scripts/host/rejoin-openbao.sh, run from any machine with bash 4.4
# or later and jq:
#
#   scripts/host/tests/rejoin-openbao.test.sh
#
# Covers what it refuses (a bad argument, this machine, a machine off the peer
# link, a node id without the letter, an OpenBao that leads here, a machine to
# join that is off the link, has no pin or does not lead), the rejoin itself,
# an empty store, a re-run on a machine that follows the leader already, and a
# join that fails.
#
# rejoin-openbao.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for the node's configuration and its OpenBao, and a stub
# join-openbao.sh. Stub docker, curl and date commands come first on PATH. Every
# pause, stop, move, leader check and join is appended to $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/rejoin-openbao-test.XXXXXX")"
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
cp "$SCRIPTS/rejoin-openbao.sh" "$HOST/"

# This box is machine a at a documentation address (RFC 5737), off the peer
# link while a-off-link exists, and machine b is on it unless b-off-link
# exists. node-id overrides this machine's node id. Its OpenBao container runs
# while running exists and leads while active exists. A timer is enabled unless
# off-<timer> exists, which disabling it creates. The timer functions are
# lib/openbao.sh's own.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=staging/test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_MACHINE=a
  FILONE_MACHINE_DIR="$STUB_STATE/node/machines/a"
  FILONE_CONTROL_DIR="$STUB_STATE/control" FILONE_BAO_CONTAINER=filone-openbao
  FILONE_OPENBAO_API_PORT=8210 FILONE_SNAPSHOT_TIMER=filone-openbao-snapshot.timer
  OPENBAO_NODE_ID="$(cat "$STUB_STATE/node-id" 2>/dev/null || echo filone-staging-test-a)"
  OPENBAO_ADDRESS=192.0.2.10
  [ ! -e "$STUB_STATE/a-off-link" ] || OPENBAO_ADDRESS=""
}
openbao_peer_link() { [ -n "$FILONE_MACHINE_DIR" ] && [ -n "$OPENBAO_ADDRESS" ]; }
openbao_peers() { [ -e "$STUB_STATE/b-off-link" ] || echo "b 192.0.2.20"; }
bao_is_active() { [ -e "$STUB_STATE/active" ]; }
# The leader this machine's OpenBao follows, which is machine b while follows-b
# exists.
bao_leader_address() {
  [ -e "$STUB_STATE/running" ] && [ -e "$STUB_STATE/follows-b" ] || return 0
  echo "https://192.0.2.20:8210"
}
container_running() { [ -e "$STUB_STATE/running" ]; }
remove_openbao_permit() { echo "remove permit" >>"$STUB_STATE/calls"; }
take_deploy_lock() { :; }
FILONE_SNAPSHOT_SERVICE=filone-openbao-snapshot.service
move_bao_store_aside() {
  [ ! -e "$STUB_STATE/running" ] || die "moved the store of a running OpenBao"
  echo "move store aside to $1" >>"$STUB_STATE/calls"
  mv "$FILONE_CONTROL_DIR/openbao" "$1"
  mkdir "$FILONE_CONTROL_DIR/openbao"
}
STUB

sed -n '/^disabled_node_timers() {/,/^}/p; /^pause_node_timers() {/,/^}/p; /^pause_timer() {/,/^}/p' \
  "$SCRIPTS/lib/openbao.sh" >>"$HOST/lib.sh"
cat >"$BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  is-enabled) [ ! -e "$STUB_STATE/off-${!#}" ] ;;
  disable) echo "systemctl $*" >>"$STUB_STATE/calls"; touch "$STUB_STATE/off-${!#}" ;;
esac
STUB

# join-openbao.sh: records its arguments, fails while join-fails exists, and
# prints the Next line a new machine gets.
cat >"$HOST/join-openbao.sh" <<'STUB'
#!/usr/bin/env bash
echo "join $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/join-fails" ] || exit 1
echo "Next: provision-host-token.sh, then provision-platform.sh --joined."
STUB
# docker stop clears running.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  stop) echo "docker $*" >>"$STUB_STATE/calls"; rm -f "$STUB_STATE/running" ;;
esac
STUB
# Machine b's sys/leader: it leads unless b-not-leader exists, and is down while
# b-down exists.
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/b-down" ] || { echo "curl: (28) Connection timed out" >&2; exit 28; }
if [ -e "$STUB_STATE/b-not-leader" ]; then echo '{"is_self": false}'; else echo '{"is_self": true}'; fi
STUB
printf '#!/usr/bin/env bash\necho 20261218T120000Z\n' >"$BIN/date"
chmod +x "$HOST/join-openbao.sh" "$BIN"/*

# The machine that led before: its OpenBao runs on its old store and does not
# lead, and machine b leads.
new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  mkdir -p "$STUB_STATE/node/machines/b" "$STUB_STATE/control/openbao/raft"
  echo "pinned certificate" >"$STUB_STATE/node/machines/b/openbao.crt"
  echo "old data" >"$STUB_STATE/control/openbao/raft/raft.db"
  touch "$STUB_STATE/running" "$STUB_STATE/off-filone-seal-token-renew.timer"
  : >"$STUB_STATE/calls"
}

run_rejoin() {
  status=0
  PATH="$BIN:$PATH" bash "$HOST/rejoin-openbao.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

ASIDE=openbao-before-rejoin-20261218T120000Z

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
not_said() { ! said "$1"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
changed_nothing() {
  not_called "systemctl disable" && not_called "docker stop" && not_called "move store" &&
    not_called "join b" && [ -e "$STUB_STATE/control/openbao/raft/raft.db" ]
}
moved_old_store() {
  [ -e "$STUB_STATE/control/$ASIDE/raft/raft.db" ] &&
    [ -d "$STUB_STATE/control/openbao" ] && [ ! -e "$STUB_STATE/control/openbao/raft" ]
}
in_order() { # in_order <call>...: each call is recorded after the one before
  local line=0 next
  for call in "$@"; do
    next="$(grep -nF -- "$call" "$STUB_STATE/calls" | head -1 | cut -d: -f1)"
    [ -n "$next" ] && [ "$next" -gt "$line" ] || return 1
    line="$next"
  done
}
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

echo "rejoin-openbao.sh"

# --- What it refuses -----------------------------------------------------------

# <argument>|<what the refusal says>. No argument at all is the first.
for refusal in "|pass the letter of the machine to join" "B|pass its letter" \
  "bb|pass its letter" "a|this is machine a"; do
  argument="${refusal%%|*}"
  new_case "the argument '$argument'"
  before=$failures
  if [ -z "$argument" ]; then run_rejoin; else run_rejoin "$argument"; fi
  check "exits non-zero" failed
  check "says why" said "${refusal#*|}"
  check "changes nothing" changed_nothing
  show_output_on_failure "$before"
done

new_case "this machine off the peer link"
touch "$STUB_STATE/a-off-link"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says why" said "this machine is not on the OpenBao peer link"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "a node id that predates the letters"
echo filone-staging-test >"$STUB_STATE/node-id"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says to commit the lettered id first" said "in machines/a/machine.env"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "an OpenBao that leads on this machine"
touch "$STUB_STATE/active"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says what to stop if machine b was promoted" said "docker stop filone-openbao"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "a machine to join off the peer link"
touch "$STUB_STATE/b-off-link"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says why" said "machine b is not on the peer link"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "a machine to join without a committed certificate"
rm "$STUB_STATE/node/machines/b/openbao.crt"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says why" said "machine b has no committed certificate"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "a machine to join that does not lead"
touch "$STUB_STATE/b-not-leader"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says why" said "does not answer as the leader"
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "a machine to join that does not answer"
touch "$STUB_STATE/b-down"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "changes nothing" changed_nothing
show_output_on_failure "$before"

# --- The rejoin ----------------------------------------------------------------

new_case "the machine that led before"
before=$failures
run_rejoin b
check "succeeds" succeeded
check "asks machine b on its pin, briefly, whether it leads" \
  called "curl -sS --max-time 10 --cacert $STUB_STATE/node/machines/b/openbao.crt https://192.0.2.20:8210/v1/sys/leader"
check "pauses the timers, stops OpenBao, moves the store, then joins" \
  in_order "systemctl disable --now filone-reconcile.timer" "docker stop filone-openbao" "remove permit" "move store aside to $STUB_STATE/control/$ASIDE" "join b"
check "keeps the old store whole, and leaves an empty one" moved_old_store
check "names the timers for the operator to enable, without the snapshot timer" \
  said "Not enabled on this machine: filone-reconcile.timer filone-seal-token-renew.timer."
check "says reconcile sets the snapshot timer" said "Reconcile enables filone-openbao-snapshot.timer on the machine that leads; leave it off here."
check "does not tell the operator to enable the snapshot timer" not_said "enable --now filone-openbao-snapshot.timer"
check "says where the old store is" said "The old store is in $STUB_STATE/control/$ASIDE"
check "says the join's Next line is for a new machine" said "That Next line is for a new machine"
check "says the host token is needed only if it lapsed" said "only if its host token lapsed"
show_output_on_failure "$before"

new_case "an empty store and a stopped OpenBao"
rm -r "$STUB_STATE/control/openbao/raft" "$STUB_STATE/running"
before=$failures
run_rejoin b
check "succeeds" succeeded
check "stops nothing" not_called "docker stop"
check "moves nothing" not_called "move store"
check "joins machine b" called "join b"
check "names no old store" not_said "The old store is in"
show_output_on_failure "$before"

new_case "a machine that follows machine b already"
touch "$STUB_STATE/follows-b"
before=$failures
run_rejoin b
check "succeeds" succeeded
check "pauses no timer" not_called "systemctl disable"
check "stops nothing" not_called "docker stop"
check "keeps the store" not_called "move store"
check "runs the join again for its membership check" called "join b"
show_output_on_failure "$before"

new_case "a second run after a join that failed, on a machine that now follows machine b"
touch "$STUB_STATE/join-fails"
before=$failures
run_rejoin b
check "the first run fails" failed
rm "$STUB_STATE/join-fails"
touch "$STUB_STATE/running" "$STUB_STATE/follows-b"
run_rejoin b
check "the second run succeeds" succeeded
check "the second run names the timers still disabled" \
  said "Not enabled on this machine: filone-reconcile.timer filone-seal-token-renew.timer."
check "and how to enable them" said "  systemctl enable --now filone-reconcile.timer"
show_output_on_failure "$before"

new_case "a second run after a join that never happened"
touch "$STUB_STATE/join-fails"
before=$failures
run_rejoin b
check "the first run fails" failed
rm "$STUB_STATE/join-fails"
rm -r "$STUB_STATE/control/$ASIDE"
run_rejoin b
check "the second run succeeds" succeeded
check "the second run disables nothing more" said "  none was enabled"
check "the second run names the timers still disabled" \
  said "Not enabled on this machine: filone-reconcile.timer filone-seal-token-renew.timer."
show_output_on_failure "$before"

new_case "a timer that was off before the rejoin"
touch "$STUB_STATE/follows-b"
before=$failures
run_rejoin b
check "succeeds" succeeded
check "names it alone" said "Not enabled on this machine: filone-seal-token-renew.timer."
check "says it may have been off before" said "one may have been off before it"
check "does not name a timer that is enabled" not_said "filone-reconcile.timer"
show_output_on_failure "$before"

new_case "timers that are all enabled at the end"
rm "$STUB_STATE/off-filone-seal-token-renew.timer"
touch "$STUB_STATE/follows-b"
before=$failures
run_rejoin b
check "succeeds" succeeded
check "says nothing of timers" not_said "timer"
show_output_on_failure "$before"

new_case "a join that fails"
touch "$STUB_STATE/join-fails"
before=$failures
run_rejoin b
check "exits non-zero" failed
check "says where the old store is" said "The old store is in $STUB_STATE/control/$ASIDE"
check "keeps the old store whole" moved_old_store
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
