#!/usr/bin/env bash
# Tests for scripts/host/join-openbao.sh, run from any machine with bash 4.4 or
# later and jq:
#
#   scripts/host/tests/join-openbao.test.sh
#
# Covers the arguments it refuses, the seal token it claims only when missing,
# the leader it checks from the host before joining, the join itself, an
# OpenBao that never unseals, and the membership check: a non-voter passes, a
# voter or an unlisted machine fails.
#
# join-openbao.sh runs from a copy in a temporary directory, next to a stub
# lib.sh that answers for the node's configuration and its OpenBao. Stub
# docker, openssl, timeout and sleep commands come first on PATH. Every claim,
# start and join is appended to $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/join-openbao-test.XXXXXX")"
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
cp "$SCRIPTS/join-openbao.sh" "$HOST/"

# This box is machine b at a documentation address (RFC 5737), and machine a
# is on the peer link unless a-off-link exists. The store is initialised once
# initialised exists, which the join creates; it unseals unless never-unseals
# exists. configuration is what the Raft configuration read returns.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=staging/test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_MACHINE=b
  FILONE_MACHINE_DIR="$STUB_STATE/node/machines/b"
  FILONE_SEAL_TOKEN_FILE="$STUB_STATE/seal-token" FILONE_BAO_CONTAINER=filone-openbao
  FILONE_OPENBAO_API_PORT=8210 FILONE_OPENBAO_GATE=/gate/openbao
  OPENBAO_NODE_ID=filone-staging-test-b
  OPENBAO_ADDRESS=192.0.2.20
  [ ! -e "$STUB_STATE/b-off-link" ] || OPENBAO_ADDRESS=""
}
openbao_peer_link() { [ -n "$FILONE_MACHINE_DIR" ] && [ -n "$OPENBAO_ADDRESS" ]; }
openbao_peers() { [ -e "$STUB_STATE/a-off-link" ] || echo "a 192.0.2.10"; }
central_seal_addr() { echo https://central.example.invalid; }
claim_seal_token() { echo "claim seal token" >>"$STUB_STATE/calls"; touch "$FILONE_SEAL_TOKEN_FILE"; }
start_openbao() { echo "start openbao" >>"$STUB_STATE/calls"; }
# The machine takes its role at run time while enforced exists. Its OpenBao may
# not run while closed exists, and its store holds data while holds-data does.
is_active_role_enforced() { [ -e "$STUB_STATE/enforced" ]; }
openbao_may_run() { [ ! -e "$STUB_STATE/closed" ]; }
bao_store_holds_data() { [ -e "$STUB_STATE/holds-data" ]; }
open_gate() { echo "open gate $1" >>"$STUB_STATE/calls"; }
sync_openbao_permit() { echo "sync permit, token ${BAO_TOKEN:+set}" >>"$STUB_STATE/calls"; }
bao_is_initialised() { [ -e "$STUB_STATE/initialised" ]; }
bao_is_unsealed() { [ -e "$STUB_STATE/initialised" ] && [ ! -e "$STUB_STATE/never-unseals" ]; }
bao() {
  [ "${BAO_TOKEN:-}" = root-token ] || die "bao ran without the root token"
  [ "$*" = "read -format=json sys/storage/raft/configuration" ] || die "unexpected bao $*"
  # Refuses the token for the first refusals calls, as the bao CLI reports it.
  local left
  left="$(cat "$STUB_STATE/refusals" 2>/dev/null || echo 0)"
  if [ "$left" -gt 0 ]; then
    echo $((left - 1)) >"$STUB_STATE/refusals"
    printf 'Error reading %s: Error making API request.\n\nCode: 403. Errors:\n\n* permission denied\n' "$3" >&2
    return 2
  fi
  cat "$STUB_STATE/configuration"
}
STUB

# docker exec ... bao operator raft join: records the call and initialises the
# store, unless join-fails exists.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/join-fails" ] || exit 2
touch "$STUB_STATE/initialised"
STUB
# Machine a's listener: unreachable while leader-down exists, serving another
# certificate while wrong-certificate exists.
cat >"$BIN/openssl" <<'STUB'
#!/usr/bin/env bash
echo "openssl $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/leader-down" ] || { echo "connect: Connection timed out" >&2; exit 1; }
if [ -e "$STUB_STATE/wrong-certificate" ]; then
  echo "Verify return code: 18 (self-signed certificate)"
else
  echo "Verify return code: 0 (ok)"
fi
STUB
printf '#!/usr/bin/env bash\nshift\nexec "$@"\n' >"$BIN/timeout"
printf '#!/usr/bin/env bash\n:\n' >"$BIN/sleep"
chmod +x "$BIN"/*

configuration() { # configuration <voter of b, or "absent">
  local b=""
  [ "$1" = absent ] ||
    b=", {\"node_id\": \"filone-staging-test-b\", \"address\": \"192.0.2.20:8201\", \"voter\": $1}"
  cat >"$STUB_STATE/configuration" <<JSON
{"data": {"config": {"servers": [
  {"node_id": "filone-staging-test", "address": "192.0.2.10:8201", "leader": true, "voter": true}$b
]}}}
JSON
}

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  mkdir -p "$STUB_STATE/node/machines/a"
  echo "pinned certificate" >"$STUB_STATE/node/machines/a/openbao.crt"
  : >"$STUB_STATE/calls"
  configuration false
}

# run_join [argument...]: with the root token on stdin.
run_join() {
  status=0
  PATH="$BIN:$PATH" JOIN_UNSEAL_TRIES=3 JOIN_MEMBERSHIP_TRIES=3 JOIN_RETRY_SECONDS=0 \
    bash "$HOST/join-openbao.sh" "$@" <<<"${ROOT_TOKEN-root-token}" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
joined_with() { grep -qxF -- "$1" "$STUB_STATE/calls"; }
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

echo "join-openbao.sh"

# --- Arguments -----------------------------------------------------------------

for args in "" "a a" "A" "ab" "b"; do
  new_case "argument '$args'"
  before=$failures
  # shellcheck disable=SC2086 # split into its words on purpose
  run_join $args
  check "exits non-zero" failed
  check "starts nothing" not_called "start openbao"
  show_output_on_failure "$before"
done

new_case "this machine off the peer link"
touch "$STUB_STATE/b-off-link"
before=$failures
run_join a
check "exits non-zero" failed
check "says why" said "this machine is not on the OpenBao peer link"
show_output_on_failure "$before"

new_case "machine a off the peer link"
touch "$STUB_STATE/a-off-link"
before=$failures
run_join a
check "exits non-zero" failed
check "says why" said "machine a is not on the peer link"
show_output_on_failure "$before"

new_case "machine a with no committed certificate"
rm "$STUB_STATE/node/machines/a/openbao.crt"
before=$failures
run_join a
check "exits non-zero" failed
check "says which file is missing" said "machine a has no committed certificate"
check "starts nothing" not_called "start openbao"
show_output_on_failure "$before"

# --- The join ------------------------------------------------------------------

new_case "a first run"
before=$failures
run_join a
check "succeeds" succeeded
check "claims the seal token" called "claim seal token"
check "checks machine a's certificate against its pin" \
  called "openssl s_client -connect 192.0.2.10:8210 -CAfile $STUB_STATE/node/machines/a/openbao.crt -verify_ip 192.0.2.10"
check "joins machine a as a non-voter, trusting the pins alone" \
  joined_with "docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 filone-openbao bao operator raft join -non-voter -leader-ca-cert=@/etc/openbao/tls/peers.crt https://192.0.2.10:8210"
check "says it joined as a non-voter" said "machine b joined as a non-voter"
check "records the permit while the root token can read the membership" \
  called "sync permit, token set"
check "opens no gate" not_called "open gate"
show_output_on_failure "$before"

new_case "a gated OpenBao on an empty store"
touch "$STUB_STATE/enforced" "$STUB_STATE/closed"
before=$failures
run_join a
check "succeeds" succeeded
check "opens the gate before it starts OpenBao" \
  test "$(grep -E '^(open gate|start openbao)' "$STUB_STATE/calls" | tr '\n' ,)" = "open gate /gate/openbao,start openbao,"
show_output_on_failure "$before"

new_case "a gated OpenBao on a store that may be a replaced leader's"
touch "$STUB_STATE/enforced" "$STUB_STATE/closed" "$STUB_STATE/holds-data"
before=$failures
run_join a
check "exits non-zero" failed
check "names the script that moves the store aside" said "rejoin-openbao.sh moves it aside"
check "opens no gate" not_called "open gate"
check "starts nothing" not_called "start openbao"
show_output_on_failure "$before"

new_case "a second run"
touch "$STUB_STATE/seal-token" "$STUB_STATE/initialised"
before=$failures
run_join a
check "succeeds" succeeded
check "claims no seal token" not_called "claim seal token"
check "does not join again" not_called "raft join"
show_output_on_failure "$before"

new_case "machine a unreachable"
touch "$STUB_STATE/leader-down"
before=$failures
run_join a
check "exits non-zero" failed
check "points at machine a's firewall" said "check that machine a has"
check "does not join" not_called "raft join"
show_output_on_failure "$before"

new_case "machine a serving another certificate"
touch "$STUB_STATE/wrong-certificate"
before=$failures
run_join a
check "exits non-zero" failed
check "says the certificate is not the pin" said "does not serve the certificate committed"
check "does not join" not_called "raft join"
show_output_on_failure "$before"

new_case "the join refused"
touch "$STUB_STATE/join-fails"
before=$failures
run_join a
check "exits non-zero" failed
check "says so" said "the join failed"
show_output_on_failure "$before"

new_case "OpenBao never unsealing after the join"
touch "$STUB_STATE/never-unseals"
before=$failures
run_join a
check "exits non-zero" failed
check "names the seal token" said "did not unseal"
show_output_on_failure "$before"

# --- The membership check ------------------------------------------------------

new_case "machine b listed as a voter"
configuration true
before=$failures
run_join a
check "exits non-zero" failed
check "says how to remove it on machine a" said "bao operator raft remove-peer filone-staging-test-b"
show_output_on_failure "$before"

new_case "machine b not listed"
configuration absent
before=$failures
run_join a
check "exits non-zero" failed
check "says so" said "does not list filone-staging-test-b"
show_output_on_failure "$before"

new_case "a root token OpenBao refuses, right after the join"
echo 1000 >"$STUB_STATE/refusals"
before=$failures
run_join a
check "exits non-zero" failed
check "says the token was refused, and with which error" \
  eval 'said "could not read the Raft configuration with that token: Error reading" && said "permission denied"'
check "does not print the token" eval '! said root-token'
check "does not say this machine is not listed" eval '! said "does not list"'
show_output_on_failure "$before"

new_case "a root token OpenBao refuses, on a machine that joined before"
touch "$STUB_STATE/seal-token" "$STUB_STATE/initialised"
echo 1000 >"$STUB_STATE/refusals"
before=$failures
run_join a
check "exits non-zero" failed
check "says the token was refused, and with which error" \
  eval 'said "could not read the Raft configuration with that token: Error reading" && said "permission denied"'
check "does not print the token" eval '! said root-token'
check "does not say this machine is not listed" eval '! said "does not list"'
show_output_on_failure "$before"

new_case "a machine that is not listed, after reads that failed"
configuration absent
echo 2 >"$STUB_STATE/refusals"
before=$failures
run_join a
check "exits non-zero" failed
check "says it is not listed" said "does not list filone-staging-test-b"
show_output_on_failure "$before"

new_case "a root token refused until the store has replicated"
echo 2 >"$STUB_STATE/refusals"
before=$failures
run_join a
check "succeeds" succeeded
show_output_on_failure "$before"

new_case "no root token given"
before=$failures
ROOT_TOKEN="" run_join a
check "exits non-zero" failed
check "says so" said "no root token given"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
