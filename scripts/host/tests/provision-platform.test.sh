#!/usr/bin/env bash
# Tests for how scripts/host/provision-platform.sh treats a machine with OpenBao
# peers, run from any machine with bash 4.4 or later:
#
#   scripts/host/tests/provision-platform.test.sh
#
# Covers the options it takes; --joined, which asks only for the Grafana push
# token and starts the platform, and refuses a machine that has not joined, is
# sealed or holds no host token; and the init, which a machine with peers and
# an empty store is refused unless --first-machine says it starts the store.
#
# provision-platform.sh runs from a copy in a temporary directory, next to a
# stub lib.sh that answers for the node's configuration and its OpenBao, and a
# stub deploy-platform.sh. A stub docker command comes first on PATH. Every
# start, init, prompt and deploy is appended to $STUB_STATE/calls.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/provision-platform-test.XXXXXX")"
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
cp "$SCRIPTS/provision-platform.sh" "$HOST/"

# This box is machine b, with a seal token. Machine a is its peer unless
# no-peers exists. The store is initialised once initialised exists, and
# unsealed then unless sealed exists. The host token exists once host-token
# does. Machine b names Grafana endpoints unless no-telemetry exists.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=staging/test FILONE_NODE_DIR="$STUB_STATE/node" FILONE_MACHINE=b
  FILONE_MACHINE_DIR="$STUB_STATE/node/machines/b"
  FILONE_SEAL_TOKEN_FILE="$STUB_STATE/seal-token" FILONE_BAO_TOKEN_FILE="$STUB_STATE/host-token"
  FILONE_BAO_CONTAINER=filone-openbao
  OPENBAO_ADDRESS=192.0.2.20
}
openbao_peer_link() { [ -n "$FILONE_MACHINE_DIR" ] && [ -n "$OPENBAO_ADDRESS" ]; }
openbao_peers() { [ -e "$STUB_STATE/no-peers" ] || echo "a 192.0.2.10"; }
start_openbao() { echo "start openbao" >>"$STUB_STATE/calls"; }
bao_is_initialised() { [ -e "$STUB_STATE/initialised" ]; }
bao_is_unsealed() { [ -e "$STUB_STATE/initialised" ] && [ ! -e "$STUB_STATE/sealed" ]; }
node_ships_telemetry() { [ ! -e "$STUB_STATE/no-telemetry" ]; }
prompt_secret() { echo "prompt $1 $2" >>"$STUB_STATE/calls"; }
STUB

cat >"$HOST/deploy-platform.sh" <<'STUB'
#!/usr/bin/env bash
echo "deploy platform" >>"$STUB_STATE/calls"
STUB
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
STUB
chmod +x "$HOST/deploy-platform.sh" "$BIN/docker"

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  mkdir -p "$STUB_STATE"
  : >"$STUB_STATE/calls"
  touch "$STUB_STATE/seal-token"
}

run_provision() {
  status=0
  PATH="$BIN:$PATH" bash "$HOST/provision-platform.sh" "$@" </dev/null >"$CASE/output" 2>&1 ||
    status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
only_called() { [ "$(cat "$STUB_STATE/calls")" = "$1" ]; }
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

echo "provision-platform.sh"

# --- Options -------------------------------------------------------------------

for args in "--join" "--joined --first-machine"; do
  new_case "options '$args'"
  before=$failures
  # shellcheck disable=SC2086 # split into its words on purpose
  run_provision $args
  check "exits non-zero" failed
  check "starts nothing" not_called "start openbao"
  show_output_on_failure "$before"
done

# --- A joined machine ----------------------------------------------------------

new_case "--joined, ready"
touch "$STUB_STATE/initialised" "$STUB_STATE/host-token"
before=$failures
run_provision --joined
check "succeeds" succeeded
check "starts OpenBao, asks for the push token and starts the platform, and nothing else" \
  only_called "$(printf '%s\n' "start openbao" "prompt external grafana_push_token" "deploy platform")"
check "names the timers to enable" said "filone-reconcile.timer and filone-seal-token-renew.timer"
show_output_on_failure "$before"

new_case "--joined, a machine with no Grafana endpoints"
touch "$STUB_STATE/initialised" "$STUB_STATE/host-token" "$STUB_STATE/no-telemetry"
before=$failures
run_provision --joined
check "succeeds" succeeded
check "asks for no push token" not_called "prompt"
show_output_on_failure "$before"

new_case "--joined, before the join"
before=$failures
run_provision --joined
check "exits non-zero" failed
check "says to join first" said "Run join-openbao.sh first"
check "initialises nothing and deploys nothing" only_called "start openbao"
show_output_on_failure "$before"

new_case "--joined, OpenBao sealed"
touch "$STUB_STATE/initialised" "$STUB_STATE/host-token" "$STUB_STATE/sealed"
before=$failures
run_provision --joined
check "exits non-zero" failed
check "says so" said "OpenBao is sealed"
show_output_on_failure "$before"

new_case "--joined, no host token"
touch "$STUB_STATE/initialised"
before=$failures
run_provision --joined
check "exits non-zero" failed
check "says to mint one" said "Run provision-host-token.sh first"
check "deploys nothing" not_called "deploy platform"
show_output_on_failure "$before"

# --- The init ------------------------------------------------------------------

# Each run below stops at the sealed check after the init, which is as far as
# the init's guard reaches.

new_case "peers and an empty store"
before=$failures
run_provision
check "exits non-zero" failed
check "says to join instead" said "Join theirs with join-openbao.sh"
check "does not initialise" not_called "operator init"
show_output_on_failure "$before"

new_case "peers, an empty store and --first-machine"
touch "$STUB_STATE/sealed"
before=$failures
run_provision --first-machine
check "initialises" called "bao operator init -recovery-shares=1 -recovery-threshold=1"
show_output_on_failure "$before"

new_case "no peers and an empty store"
touch "$STUB_STATE/no-peers" "$STUB_STATE/sealed"
before=$failures
run_provision
check "initialises, as on a node without machines" called "bao operator init"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
