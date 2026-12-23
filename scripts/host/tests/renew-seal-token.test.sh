#!/usr/bin/env bash
# Tests for scripts/host/renew-seal-token.sh, run from any machine:
#
#   scripts/host/tests/renew-seal-token.test.sh
#
# The script runs as root and renews the node's OpenBao seal token with one
# HTTPS call to central. Here a stub curl answers with the status and body in
# the case's state directory, and the script reports to a metrics directory
# under the case's own root. The script and lib.sh are copied into a temporary
# directory with /etc/fil-one, /run/fil-one and /mnt moved under that root, and
# stub id, stat and install commands stand in for root, a mounted control
# volume and root ownership. Nothing outside the temporary directory changes.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/renew-seal-token-test.XXXXXX")"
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
# curl reads the token header from stdin, as the script gives it, and answers
# with the body in the state directory and then its status on a line of its own,
# which is what -w '\n%{http_code}' asks for. A status of 000 is a request that
# never got an answer.
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
cat >/dev/null
read -r code <"$STUB_STATE/status"
echo "curl $*" >>"$STUB_STATE/calls"
[ "$code" != 000 ] || { echo "curl: (7) Failed to connect" >&2; exit 7; }
cat "$STUB_STATE/body"
printf '\n%s' "$code"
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
  PROM="$METRICS/seal_token_renew.prom"
  mkdir -p "$ROOT/etc/fil-one" "$CONTROL" "$SRC" "$STUB_STATE" "$NODE_DIR/platform/config/openbao"
  : >"$STUB_STATE/calls"
  echo 200 >"$STUB_STATE/status"
  echo '{"auth":{"lease_duration":259200}}' >"$STUB_STATE/body"
  printf 'not-a-real-token\n' >"$ROOT/etc/fil-one/seal-token"
  cat >"$NODE_DIR/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/control
ENV
  # The listener's address comes first, as in the real file, and is not the
  # one the script must read.
  cat >"$NODE_DIR/platform/config/openbao/bao.hcl" <<'HCL'
listener "tcp" {
  address = "127.0.0.1:8200"
}

seal "transit" {
  address = "https://central.test.example"
}
HCL
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
CONF
  cp -R "$SCRIPTS/renew-seal-token.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/renew-seal-token.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$NODE_DIR/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

respond() { # respond <status> [body]
  echo "$1" >"$STUB_STATE/status"
  printf '%s\n' "${2:-}" >"$STUB_STATE/body"
}

run_renew() {
  status=0
  PATH="${EXTRA_BIN:+$EXTRA_BIN:}$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/renew-seal-token.sh" >"$CASE/output" 2>&1 || status=$?
}

run_renew_ok() {
  run_renew
  succeeded
}
succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
lacks() { [ -f "$PROM" ] && ! grep -qF -- "$1" "$PROM"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }
last_success() { sed -n 's/^openbao_seal_token_renew_last_success_timestamp_seconds //p' "$PROM"; }
recent() { # recent <Unix time>: within the last minute
  local now
  now="$(date +%s)"
  [ -n "$1" ] && [ "$1" -le "$now" ] && [ "$1" -gt $((now - 60)) ]
}

# Each family has one HELP and one TYPE line, before its samples, which is what
# the textfile collector needs to parse the file.
well_formed() {
  [ -f "$PROM" ] || return 1
  awk '
    /^# HELP / { help[$3]++; next }
    /^# TYPE / { if ($4 != "gauge" || !help[$3]) bad = 1; type[$3]++; next }
    {
      name = $1
      if (!type[name] || $2 !~ /^[0-9]+$/) bad = 1
    }
    END {
      for (n in help) if (help[n] != 1 || type[n] != 1) bad = 1
      exit bad
    }' "$PROM"
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "a renewal that works"
run_renew
check "succeeds" succeeded
check "reports it" has_line "openbao_seal_token_renew_success 1"
check "with the time it happened" recent "$(last_success)"
check "the file parses" well_formed
check "readable by Alloy" mode_is "$PROM" 644
check "asks the address in the seal stanza" called "https://central.test.example/v1/auth/token/renew-self"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "a renewal central refuses"
run_renew
first="$(last_success)"
respond 403 '{"errors":["permission denied"]}'
run_renew
check "fails" failed
check "says why" said "central refused to renew the seal token (403)"
check "reports the failure" has_line "openbao_seal_token_renew_success 0"
check "keeps the time of the last good run" has_line "openbao_seal_token_renew_last_success_timestamp_seconds $first"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a renewal that fails before it has ever worked"
respond 500 'internal error'
run_renew
check "fails" failed
check "reports the failure" has_line "openbao_seal_token_renew_success 0"
check "has no time to report" lacks "last_success_timestamp_seconds "
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "central not answering"
respond 000
run_renew
check "fails" failed
check "reports the failure" has_line "openbao_seal_token_renew_success 0"
show_output_on_failure "$before"

before=$failures
new_case "a seal token that is not there"
rm "$ROOT/etc/fil-one/seal-token"
run_renew
check "fails" failed
check "says so" said "no seal token at"
check "reports the failure" has_line "openbao_seal_token_renew_success 0"
check "asks nothing" test ! -s "$STUB_STATE/calls"
show_output_on_failure "$before"

before=$failures
new_case "a renewal that works after one that failed"
respond 403
run_renew
respond 200 '{"auth":{"lease_duration":259200}}'
run_renew
check "succeeds" succeeded
check "reports it" has_line "openbao_seal_token_renew_success 1"
check "with the time it happened" recent "$(last_success)"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a previous report that is damaged"
run_renew
printf 'openbao_seal_token_renew_last_success_timestamp_seconds 5\nopenbao_seal_token_renew_last_success_timestamp_seconds 1.5e9\n' >"$PROM"
respond 403
run_renew
check "fails" failed
check "reports the failure" has_line "openbao_seal_token_renew_success 0"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a report that cannot be written"
mkdir "$CASE/failing"
printf '#!/usr/bin/env bash\nexit 1\n' >"$CASE/failing/mktemp"
chmod +x "$CASE/failing/mktemp"
EXTRA_BIN="$CASE/failing"
check "a renewal that works still succeeds" run_renew_ok
respond 403
run_renew
check "a renewal central refuses still fails" failed
check "with its own message" said "central refused to renew the seal token (403)"
check "and says the report was not written" said "could not write"
EXTRA_BIN=""
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
