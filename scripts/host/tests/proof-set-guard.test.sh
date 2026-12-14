#!/usr/bin/env bash
# Tests for the rule that only provision-apps.sh lets a Piri create a proof
# set, run from any machine:
#
#   scripts/host/tests/proof-set-guard.test.sh
#
# Covers both halves: write_new_proof_set_markers in lib.sh, which
# provision-apps.sh runs before its deploy, and the Piri entrypoint, which
# passes --require-existing-proof-set to every init the marker does not allow.
#
# The entrypoint runs in a container, so each case runs a copy of the staging
# entrypoint with its absolute paths (/data/piri, /keys, /usr/bin/piri,
# /proc/mounts and the rest) moved under a temporary directory. A stub piri
# stands in for the binary: its init writes the arguments it got to
# $STUB_STATE/init-args and acts on a fake database, $STUB_STATE/db-proof-set.
# With a proof set there it writes a config naming it; with none it creates
# proof set 7, unless it got --require-existing-proof-set, and then refuses.
# The prod entrypoint must match staging's apart from comments and its one
# extra flag, which the last case checks.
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
NODES="$(cd "$HERE/../../../nodes" && pwd)"
ENTRYPOINT="$NODES/staging/eu-central-3/apps/config/piri/entrypoint.sh"
PROD_ENTRYPOINT="$NODES/prod/us-east-2/apps/config/piri/entrypoint.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/proof-set-guard-test.XXXXXX")"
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
refuses() { ! "$@"; }

# --- write_new_proof_set_markers -------------------------------------------

# shellcheck source=../lib.sh
. "$SCRIPTS/lib.sh"

# Replaces lib.sh's, which reads compose.yml through docker.
piri_data_dir() { printf '%s' "$WORK/volumes/$1"; }

mkdir -p "$WORK/volumes/piri-0" "$WORK/volumes/piri-1" "$WORK/volumes/piri-2"
printf '[pdp]\nproof_set = 12\n' >"$WORK/volumes/piri-1/piri-config.toml"
printf '[pdp]\n' >"$WORK/volumes/piri-2/piri-config.toml"
current="write_new_proof_set_markers"
write_new_proof_set_markers piri-0 piri-1 piri-2 piri-3 >"$WORK/markers.out" 2>&1
marker_mode() { stat -c %a "$WORK/volumes/$1/allow-new-proof-set"; }
check "allows a Piri with no config" test -f "$WORK/volumes/piri-0/allow-new-proof-set"
check "writes the marker mode 0644" test "$(marker_mode piri-0)" = 644
check "writes it as the running user, root on a node" \
  test "$(stat -c %u "$WORK/volumes/piri-0/allow-new-proof-set")" = "$(id -u)"
check "does not allow a Piri whose config names a proof set" \
  refuses test -e "$WORK/volumes/piri-1/allow-new-proof-set"
check "allows a Piri whose config names no proof set" \
  test -f "$WORK/volumes/piri-2/allow-new-proof-set"
check "skips a Piri whose data directory does not exist" \
  refuses test -e "$WORK/volumes/piri-3"
check "says which Piris it allowed" grep -qF 'piri-0: allowed to create a proof set' "$WORK/markers.out"

current="provision-apps.sh"
provision_order() {
  local markers deploy
  markers="$(grep -n '^write_new_proof_set_markers ' "$SCRIPTS/provision-apps.sh" | cut -d: -f1)"
  deploy="$(grep -n '^if piri_needs_init; then' "$SCRIPTS/provision-apps.sh" | cut -d: -f1)"
  [ -n "$markers" ] && [ -n "$deploy" ] && [ "$markers" -lt "$deploy" ]
}
check "writes the markers before its deploy" provision_order
check "is the only host script that writes them" \
  test "$(grep -l 'write_new_proof_set_markers\|allow-new-proof-set' "$SCRIPTS"/*.sh | xargs -n1 basename | sort | tr '\n' ' ')" = "lib.sh provision-apps.sh "

# --- The entrypoint --------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"
cat >"$BIN/piri" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  version) cat "$STUB_STATE/version" 2>/dev/null; exit 0 ;;
  serve) echo serve >>"$STUB_STATE/calls"; exit 0 ;;
  init) ;;
  *) exit 2 ;;
esac
printf '%s\n' "$0" "$@" >"$STUB_STATE/init-args"
echo init >>"$STUB_STATE/calls"
guarded=""
for arg in "$@"; do [ "$arg" = --require-existing-proof-set ] && guarded=1; done
[ -f "$STUB_STATE/init-fails" ] && { echo "init: chain RPC unreachable" >&2; exit 1; }
if [ -f "$STUB_STATE/db-proof-set" ]; then
  proof_set="$(cat "$STUB_STATE/db-proof-set")"
elif [ -n "$guarded" ]; then
  echo "init: no proof set in the database and --require-existing-proof-set given" >&2
  exit 1
else
  proof_set=7
  echo "$proof_set" >"$STUB_STATE/db-proof-set"
  echo created >>"$STUB_STATE/calls"
fi
printf 'config_version = %s\n[pdp]\nproof_set = %s\nlotus_auth_token = "secret"\n' \
  "$(cat "$STUB_STATE/version" 2>/dev/null || echo 1)" "$proof_set" >piri-config.toml
STUB
chmod +x "$BIN/piri"

# A fresh copy of the entrypoint and its directories for one case. Sets ROOT,
# DATA and STUB_STATE.
new_case() {
  current="$1"
  ROOT="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  DATA="$ROOT/data/piri"
  STUB_STATE="$ROOT/stub"
  export STUB_STATE
  mkdir -p "$ROOT/keys" "$ROOT/config" "$ROOT/run" "$DATA" "$STUB_STATE"
  printf 'key\n' >"$ROOT/keys/piri.pem"
  printf 'wallet\n' >"$ROOT/keys/owner-wallet.hex"
  printf '[server]\nport = 3000\n' >"$ROOT/config/piri-base-config.toml"
  printf 'tmpfs %s tmpfs rw 0 0\n' "$ROOT/run" >"$ROOT/mounts"
  sed -e "s|/usr/bin/piri|$BIN/piri|g" \
      -e "s|/keys/|$ROOT/keys/|g" \
      -e "s|/config/piri-base-config.toml|$ROOT/config/piri-base-config.toml|g" \
      -e "s|DATA_DIR=/data/piri|DATA_DIR=$DATA|" \
      -e "s|TEMP_DIR=/tmp/piri|TEMP_DIR=$ROOT/tmp|" \
      -e "s|INIT_DIR=/run/piri-init|INIT_DIR=$ROOT/run|" \
      -e "s|/proc/mounts|$ROOT/mounts|g" \
      "$ENTRYPOINT" >"$ROOT/entrypoint.sh"
}

# Runs the entrypoint copy; its status is kept in $ROOT/status.
start() {
  local status=0
  (
    cd "$ROOT"
    PIRI_PDP_LOTUS_ENDPOINT=http://lotus.invalid/rpc/v1 \
    PIRI_PDP_LOTUS_AUTH_TOKEN=secret \
    PUBLIC_URL=https://piri-0.example.invalid \
    REGISTRAR_URL=https://registrar.example.invalid \
    PLC_DIRECTORY_URL=https://plc.example.invalid \
    OPERATOR_EMAIL=ops@example.invalid \
    PIRI_DB_POSTGRES_URL=postgres://piri:x@postgres:5432/piri_0 \
      sh "$ROOT/entrypoint.sh"
  ) >"$ROOT/stdout" 2>"$ROOT/stderr" || status=$?
  echo "$status" >"$ROOT/status"
}

succeeded() { test "$(cat "$ROOT/status")" = 0; }
failed() { ! succeeded; }
allowed() { touch "$DATA/allow-new-proof-set"; }
has_marker() { test -e "$DATA/allow-new-proof-set"; }
ran_init() { grep -qx init "$STUB_STATE/calls" 2>/dev/null; }
created() { grep -qx created "$STUB_STATE/calls" 2>/dev/null; }
served() { grep -qx serve "$STUB_STATE/calls" 2>/dev/null; }
guarded() { grep -qx -- --require-existing-proof-set "$STUB_STATE/init-args"; }
config_names() { grep -qx "proof_set = $1" "$DATA/piri-config.toml" 2>/dev/null; }
said() { grep -qF -- "$1" "$ROOT/stdout" "$ROOT/stderr"; }
forget_calls() { rm -f "$STUB_STATE/calls" "$STUB_STATE/init-args"; }

# The inputs hash the entrypoint before the guard computed: the base config and
# init's arguments, which the stub recorded, less the guard. A re-run's timeout
# prefix is not in it, since timeout execs piri.
expected_inputs() {
  { cat "$ROOT/config/piri-base-config.toml"
    grep -vx -- --require-existing-proof-set "$STUB_STATE/init-args"; } |
    sha256sum | cut -d' ' -f1
}

new_case "first start, allowed by provision-apps.sh"
allowed
start
check "succeeds" succeeded
check "runs init without the guard" refuses guarded
check "creates a proof set" created
check "installs a config naming it" config_names 7
check "deletes the marker" refuses has_marker
check "serves" served
check "writes the stamp of the inputs without the guard" \
  test "$(cat "$DATA/piri-init.stamp")" = "$(expected_inputs)"
forget_calls
start
check "the next start finds the config current and skips init" refuses ran_init
check "the next start serves" served

new_case "first start without the marker, empty database"
start
check "fails" failed
check "runs init with the guard" guarded
check "creates no proof set" refuses created
check "installs no config" refuses test -e "$DATA/piri-config.toml"
check "does not serve" refuses served
check "points at provision-apps.sh" said "A new Piri's first start is provision-apps.sh"

new_case "first start on a standby after a failover"
# An empty data directory against the promoted database, which names the proof
# set the active machine was proving.
echo 5 >"$STUB_STATE/db-proof-set"
start
check "succeeds" succeeded
check "runs init with the guard" guarded
check "creates no proof set" refuses created
check "installs a config naming the existing one" config_names 5
check "writes the stamp of the inputs without the guard" \
  test "$(cat "$DATA/piri-init.stamp")" = "$(expected_inputs)"

new_case "first init allowed, and it fails"
allowed
touch "$STUB_STATE/init-fails"
start
check "fails" failed
check "keeps the marker, so rerunning provision-apps.sh retries" has_marker
rm "$STUB_STATE/init-fails"
forget_calls
start
check "the retry runs init without the guard" refuses guarded
check "the retry creates the proof set" created
check "the retry deletes the marker" refuses has_marker

new_case "marker next to a config that names a proof set"
echo 7 >"$STUB_STATE/db-proof-set"
start # standby-style first start writes the config and stamp
forget_calls
allowed
start
check "succeeds" succeeded
check "deletes the marker" refuses has_marker
check "warns about it" said "deleting $DATA/allow-new-proof-set"
check "does not run init for it" refuses ran_init

new_case "re-run after init's inputs changed, with a stale marker"
echo 7 >"$STUB_STATE/db-proof-set"
start
forget_calls
printf '[server]\nport = 3001\n' >"$ROOT/config/piri-base-config.toml"
allowed
start
check "succeeds" succeeded
check "runs init with the guard" guarded
check "deletes the marker" refuses has_marker
check "keeps the proof set" config_names 7
check "writes the stamp of the inputs without the guard" \
  test "$(cat "$DATA/piri-init.stamp")" = "$(expected_inputs)"

new_case "re-run against a database that lost the proof set"
echo 7 >"$STUB_STATE/db-proof-set"
start
forget_calls
rm "$STUB_STATE/db-proof-set"
printf '[server]\nport = 3001\n' >"$ROOT/config/piri-base-config.toml"
start
check "runs init with the guard" guarded
check "creates no proof set" refuses created
check "leaves the config naming the old one" config_names 7

new_case "failed re-run records the attempt without the guard"
echo 7 >"$STUB_STATE/db-proof-set"
start
forget_calls
echo 2 >"$STUB_STATE/version" # the binary now writes config version 2
touch "$STUB_STATE/init-fails"
start
check "serves the existing config" served
check "runs init with the guard" guarded
check "records the inputs without the guard in piri-init.failed" \
  grep -qx "inputs=$(expected_inputs)" "$DATA/piri-init.failed"

current="the prod entrypoint"
# Comments differ, and prod passes --db-type=postgres to init.
code_of() { grep -vE '^[[:space:]]*#' "$1" | grep -vxE '[[:space:]]+--db-type=postgres [\]'; }
check "matches staging's code apart from --db-type" \
  cmp -s <(code_of "$ENTRYPOINT") <(code_of "$PROD_ENTRYPOINT")

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
