#!/usr/bin/env bash
# Tests for scripts/host/entry-point.sh, run from any machine:
#
#   scripts/host/tests/entry-point.test.sh
#
# The script runs as root on the machine whose host Caddy is the node's entry
# point, connects to the other machine's Caddy and reads the status document
# through the entry point. Here a stub curl stands in for both. A request with
# --resolve is the certificate check, which fails for a hostname with a
# bad-cert-<hostname> file in the case's state directory. Any other request is
# the status document, answered as the host Caddy would: by machine b while
# the flag file exists and by machine a otherwise, unless a file answers-as
# names the machine, or entry-down fails the request. A stub docker lists the
# apps project's services. The script and lib.sh are copied into a temporary
# directory with /etc/fil-one, /run/fil-one and /mnt moved under the case's
# own root, and stub id, stat and install commands stand in for root, a
# mounted control volume and root ownership. Nothing outside the temporary
# directory changes.
#
# Plain bash 4.4 or later, plus jq, which the script needs itself.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/entry-point-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1
SUFFIX=zone-1.example.test
INGOT=s3.zone-1.example.test
# Documentation addresses (RFC 5737).
ADDRESS_A=192.0.2.10
ADDRESS_B=198.51.100.20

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
cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB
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
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == compose*"config --no-interpolate --services" ]] ||
  { echo "unexpected docker $*" >&2; exit 2; }
printf '%s\n' ingot piri-0 piri-1 rag-engine
STUB
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$STUB_STATE/calls"
url="${*: -1}"
host="${url#https://}"
host="${host%%/*}"
if [[ " $* " == *" --resolve "* ]]; then
  [ ! -e "$STUB_STATE/bad-cert-$host" ] ||
    { echo "curl: (60) SSL certificate problem: unable to get local issuer certificate" >&2; exit 60; }
  exit 0
fi
# The run is terminated while it waits for the status document.
[ ! -e "$STUB_STATE/interrupt" ] || { kill -TERM "$PPID"; exit 7; }
[ ! -e "$STUB_STATE/entry-down" ] ||
  { echo "curl: (7) Failed to connect to $host port 443" >&2; exit 7; }
if [ -e "$STUB_STATE/answers-as" ]; then
  machine="$(cat "$STUB_STATE/answers-as")"
elif [ -e "$STUB_FLAG" ]; then
  machine=b
else
  machine=a
fi
printf '{"node": "test/zone-1", "machine": "%s"}\n' "$machine"
STUB
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  STUB_STATE="$CASE/state"
  CHECKOUT="$ROOT/opt/fil-one"
  NODE_DIR="$CHECKOUT/nodes/$NODE"
  CONTROL="$ROOT/mnt/control"
  METRICS="$CONTROL/state/metrics"
  PROM="$METRICS/entry_point.prom"
  FLAG_DIR="$ROOT/etc/fil-one/entry-point"
  FLAG="$FLAG_DIR/b"
  mkdir -p "$ROOT/etc/fil-one" "$CONTROL" "$SRC" "$STUB_STATE" \
    "$NODE_DIR/machines/a" "$NODE_DIR/machines/b"
  : >"$STUB_STATE/calls"
  cat >"$NODE_DIR/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/control
PIRI_HOSTNAME_SUFFIX=$SUFFIX
INGOT_HOSTNAME=$INGOT
ENV
  echo "OPENBAO_ADDRESS=$ADDRESS_A" >"$NODE_DIR/machines/a/machine.env"
  echo "OPENBAO_ADDRESS=$ADDRESS_B" >"$NODE_DIR/machines/b/machine.env"
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_MACHINE=a
FILONE_HOST_CADDY=true
CONF
  cp -R "$SCRIPTS/entry-point.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/entry-point.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$NODE_DIR/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_entry_point() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" STUB_FLAG="$FLAG" \
    bash "$SRC/entry-point.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
mode_is() { [ -n "$(find "$1" -prune -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }
# The certificate checks made, as "<hostname>:443:<address>", space-separated.
certificate_checks() {
  sed -n 's/.* --resolve \([^ ]*\) .*/\1/p' "$STUB_STATE/calls" | tr '\n' ' ' | sed 's/ $//'
}
# The gauge's samples, space-separated, without the HELP and TYPE lines.
gauge() { grep -v '^#' "$PROM" | tr '\n' ' ' | sed 's/ $//'; }
well_formed() {
  [ "$(grep -c '^# HELP filone_entry_point_target ' "$PROM")" -eq 1 ] &&
    [ "$(grep -c '^# TYPE filone_entry_point_target gauge$' "$PROM")" -eq 1 ]
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "to b, which serves a valid certificate for every hostname"
run_entry_point b
check "succeeds" succeeded
check "checks every hostname at b's address first" \
  test "$(certificate_checks)" = "piri-0.$SUFFIX:443:$ADDRESS_B piri-1.$SUFFIX:443:$ADDRESS_B $INGOT:443:$ADDRESS_B"
check "creates the flag file" test -f "$FLAG"
check "which any user can read" mode_is "$FLAG" 644
check "in a directory any user can enter" mode_is "$FLAG_DIR" 755
check "reads the status document through the entry point" \
  called "https://piri-0.$SUFFIX/.well-known/filone-node-status.json"
check "says where the entry point routes" said "the entry point routes clients to machine b"
check "reports b as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 0 filone_entry_point_target{target="b"} 1'
check "writes entry_point.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses" well_formed
check "leaves no temporary file behind" no_temp_files
run_entry_point b
check "a second run succeeds" succeeded
show_output_on_failure "$before"

before=$failures
new_case "back to a"
run_entry_point b
: >"$STUB_STATE/calls"
run_entry_point a
check "succeeds" succeeded
check "removes the flag file" test ! -e "$FLAG"
check "checks no certificate" test -z "$(certificate_checks)"
check "says where the entry point routes" said "the entry point routes clients to machine a"
check "reports a as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 1 filone_entry_point_target{target="b"} 0'
show_output_on_failure "$before"

before=$failures
new_case "to b, which serves no valid certificate for one hostname"
touch "$STUB_STATE/bad-cert-piri-1.$SUFFIX"
run_entry_point b
check "fails" failed
check "names the hostname" said "piri-1.$SUFFIX"
check "says the target did not change" said "the entry point still routes clients to machine a"
check "creates no flag file" test ! -e "$FLAG"
check "checks the hostnames after it too" called "--resolve $INGOT:443:$ADDRESS_B"
show_output_on_failure "$before"

before=$failures
new_case "to b, when the entry point goes on answering as a"
echo a >"$STUB_STATE/answers-as"
run_entry_point b
check "fails" failed
check "says which machine answered" said "machine a answered"
check "removes the flag file again" test ! -e "$FLAG"
check "reports a as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 1 filone_entry_point_target{target="b"} 0'
show_output_on_failure "$before"

before=$failures
new_case "to b, when the status document cannot be read"
touch "$STUB_STATE/entry-down"
run_entry_point b
check "fails" failed
check "says so" said "could not read the status document"
check "removes the flag file again" test ! -e "$FLAG"
show_output_on_failure "$before"

before=$failures
new_case "to b, when the run is terminated before the switch is confirmed"
touch "$STUB_STATE/interrupt"
run_entry_point b
check "fails" failed
check "removes the flag file again" test ! -e "$FLAG"
check "reports a as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 1 filone_entry_point_target{target="b"} 0'
show_output_on_failure "$before"

before=$failures
new_case "to b, which is already the target, when the status document cannot be read"
run_entry_point b
touch "$STUB_STATE/entry-down"
run_entry_point b
check "fails" failed
check "says so" said "could not read the status document"
check "leaves the flag file in place" test -f "$FLAG"
check "still reports b as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 0 filone_entry_point_target{target="b"} 1'
show_output_on_failure "$before"

before=$failures
new_case "status"
run_entry_point status
check "succeeds with no flag directory" succeeded
check "names a as the target" said "the entry point routes clients to machine a"
check "reports a as the target" \
  test "$(gauge)" = 'filone_entry_point_target{target="a"} 1 filone_entry_point_target{target="b"} 0'
run_entry_point b
run_entry_point status
check "names b after a switch" said "the entry point routes clients to machine b"
echo a >"$STUB_STATE/answers-as"
run_entry_point status
check "fails when another machine answers" failed
check "says which" said "machine a answered"
check "leaves the flag file alone" test -f "$FLAG"
show_output_on_failure "$before"

before=$failures
new_case "a machine whose host runs no Caddy"
sed -i.bak '/^FILONE_HOST_CADDY=/d' "$ROOT/etc/fil-one/node.conf"
run_entry_point b
check "fails" failed
check "says so" said "this machine's host Caddy is not the node's entry point"
check "creates no flag file" test ! -e "$FLAG"
check "connects to nothing" test ! -s "$STUB_STATE/calls"
show_output_on_failure "$before"

before=$failures
new_case "an unknown target"
run_entry_point c # only a, b and status
check "fails" failed
check "says what it takes" said "usage: entry-point.sh a|b|status"
check "connects to nothing" test ! -s "$STUB_STATE/calls"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
