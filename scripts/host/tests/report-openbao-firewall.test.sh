#!/usr/bin/env bash
# Tests for scripts/host/report-openbao-firewall.sh, run from any machine:
#
#   scripts/host/tests/report-openbao-firewall.test.sh
#
# The checks themselves are openbao-firewall.sh's and are tested with it. Here
# a stub in its place at the checkout's path prints the lines a file in the
# case's state directory holds, or fails, so what is tested is the file the
# report writes from them. The script and lib.sh are copied into a temporary
# directory with /etc/fil-one, /run/fil-one and /mnt moved under the case's own
# root, and stub id, stat and install commands stand in for root, a mounted
# control volume and root ownership. Nothing outside the temporary directory
# changes.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/report-openbao-firewall-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1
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
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

machine() { # machine <letter> [address]
  mkdir -p "$NODE_DIR/machines/$1"
  printf 'OPENBAO_NODE_ID=%s\n' "$1" >"$NODE_DIR/machines/$1/machine.env"
  [ -z "${2:-}" ] || printf 'OPENBAO_ADDRESS=%s\n' "$2" >>"$NODE_DIR/machines/$1/machine.env"
}

# What `openbao-firewall.sh checks` prints: one "<check> <0|1>" per argument.
checks() { printf '%s\n' "$@" >"$STUB_STATE/checks"; }
all_ok() { checks "table 1" "drop_rule 1" "peers 1" "ports 1"; }

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  STUB_STATE="$CASE/state"
  CHECKOUT="$ROOT/opt/fil-one"
  NODE_DIR="$CHECKOUT/nodes/$NODE"
  METRICS="$ROOT/mnt/control/state/metrics"
  PROM="$METRICS/openbao_firewall.prom"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/mnt/control" "$SRC" "$STUB_STATE" "$NODE_DIR" "$CHECKOUT/scripts/host"
  cat >"$NODE_DIR/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/control
ENV
  machine a "$ADDRESS_A"
  machine b "$ADDRESS_B"
  all_ok
  cat >"$CHECKOUT/scripts/host/openbao-firewall.sh" <<'STUB'
#!/usr/bin/env bash
[ "$1" = checks ] || exit 2
[ ! -e "$STUB_STATE/checks-fail" ] || { echo "ERROR: peer address is not IPv4" >&2; exit 1; }
cat "$STUB_STATE/checks"
STUB
  chmod +x "$CHECKOUT/scripts/host/openbao-firewall.sh"
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_MACHINE=a
CONF
  cp -R "$SCRIPTS/report-openbao-firewall.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/report-openbao-firewall.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$NODE_DIR/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_report() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/report-openbao-firewall.sh" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
no_file() { [ ! -e "$PROM" ]; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }
stamped_now() {
  local at
  at="$(sed -n 's/^openbao_firewall_checked_timestamp_seconds //p' "$PROM")"
  [ -n "$at" ] && [ "$(($(date +%s) - at))" -lt 60 ]
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "the table is as git says"
run_report
check "succeeds" succeeded
check "writes a file readable by Alloy" mode_is "$PROM" 644
for name in table drop_rule peers ports; do
  check "reports $name as holding" has_line "openbao_firewall_ok{check=\"$name\"} 1"
done
check "stamps the time of the check" stamped_now
check "declares each family once" test "$(grep -c '^# TYPE' "$PROM")" -eq 2
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "the ports and the peers differ"
checks "table 1" "drop_rule 1" "peers 0" "ports 0"
run_report
check "succeeds, the report being the point" succeeded
check "reports the peers as differing" has_line 'openbao_firewall_ok{check="peers"} 0'
check "reports the ports as differing" has_line 'openbao_firewall_ok{check="ports"} 0'
check "reports the rest as holding" has_line 'openbao_firewall_ok{check="table"} 1'
show_output_on_failure "$before"

before=$failures
new_case "the checks cannot be made"
run_report
touch "$STUB_STATE/checks-fail"
rm "$PROM"
echo stale >"$PROM"
run_report
check "fails" failed
check "says why" said "peer address is not IPv4"
check "leaves the last file, whose time then goes stale" has_line stale
rm "$STUB_STATE/checks-fail"
checks "table 1"
run_report
check "an incomplete answer fails too" failed
checks "table 1" "table 1" "peers 1" "ports 1"
run_report
check "four lines for three checks fail too" failed
show_output_on_failure "$before"

before=$failures
new_case "a machine off the peer link"
run_report
machine a
run_report
check "succeeds" succeeded
check "removes its file" no_file
run_report
check "and again with none to remove" succeeded
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
