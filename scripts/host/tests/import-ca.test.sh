#!/usr/bin/env bash
# Tests for scripts/host/import-ca.sh, run from any machine:
#
#   scripts/host/tests/import-ca.test.sh
#
# Covers what the script refuses before it reads a token or asks OpenBao
# anything (a box name outside IMPORT_SERVICE_ALLOWED_CLIENTS, a server address
# that is not one, an unknown subcommand), and where init's secrets go: the root
# token reaches no argv and no file, and the issuer token is printed once, on
# stdout, and written nowhere.
#
# import-ca.sh runs from a copy in a temporary directory, next to a stub lib.sh
# whose bao answers as a fresh PKI mount would, with a CA made by openssl. Every
# bao call's arguments are appended to $STUB_STATE/calls. scripts/ci/
# check-import-ca.sh runs the script against a real OpenBao.
#
# Plain bash, written for the bash 3.2 macOS ships as well as for a current one.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/import-ca-test.XXXXXX")"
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
export STUB_STATE="$WORK/state"
mkdir -p "$HOST" "$STUB_STATE"
cp "$SCRIPTS/import-ca.sh" "$HOST/"

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout /dev/null \
  -subj /CN=stub-ca -addext keyUsage=critical,keyCertSign,cRLSign -days 30 \
  -out "$WORK/ca.pem" 2>/dev/null
export STUB_CA="$WORK/ca.pem"

cat >"$HOST/lib.sh" <<'STUB'
FILONE_BAO_MOUNT=filone
FILONE_IMPORT_PKI_MOUNT=import-pki
FILONE_IMPORT_CA_ISSUER_POLICY=import-ca-issuer
die() { echo "DIE: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=test FILONE_STATE_DIR="$STUB_STATE"
  IMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2
}
bao_is_unsealed() { :; }
# The CA exists once root/generate has run.
bao() {
  echo "$*" >>"$STUB_STATE/calls"
  case "$*" in
    "read sys/mounts/import-pki") return 2 ;;
    "read -field=certificate import-pki/cert/ca")
      [ -e "$STUB_STATE/generated" ] || { echo "* no default issuer currently configured"; return 2; }
      cat "$STUB_CA" ;;
    "write import-pki/root/generate/internal"*) touch "$STUB_STATE/generated" ;;
    "token create"*) echo '{"auth": {"client_token": "issuer-secret", "accessor": "acc-new"}}' ;;
    "list -format=json auth/token/accessors") echo '["acc-new"]' ;;
  esac
}
write_import_ca_issuer_policy() { echo "issuer policy" >>"$STUB_STATE/calls"; }
write_host_policy() { echo "host policy" >>"$STUB_STATE/calls"; }
mark_openbao_written() { :; }
request_openbao_snapshot() { :; }
STUB
chmod +x "$HOST"/*.sh

run() { # run <case> <stdin> <args...>
  current="$1"
  local input="$2"
  shift 2
  rm -f "$STUB_STATE/calls" "$STUB_STATE/generated"
  touch "$STUB_STATE/calls"
  status=0
  printf '%s' "$input" | bash "$HOST/import-ca.sh" "$@" >"$WORK/out" 2>"$WORK/err" || status=$?
}
no_bao_calls() { [ ! -s "$STUB_STATE/calls" ]; }
said() { grep -q -- "$1" "$WORK/err"; }
not() { ! "$@"; }

# --- Cases -------------------------------------------------------------------

echo "==> refusals"

run "sign, a name outside the allow-list" $'issuer-secret\n' sign capture-9
check "fails" test "$status" -ne 0
check "names the allow-list" said IMPORT_SERVICE_ALLOWED_CLIENTS
check "asks OpenBao nothing" no_bao_calls

run "sign, a name that only contains an allowed one" $'issuer-secret\n' sign capture-
check "fails" test "$status" -ne 0

run "server, not an address" $'root-secret\n' server --ip 10.0.0.300
check "fails" test "$status" -ne 0
check "asks OpenBao nothing" no_bao_calls

run "an unknown subcommand" "" rotate
check "exits 2" test "$status" -eq 2

echo "==> init"

run "init on a fresh mount" $'root-secret\n' init
check "succeeds" test "$status" -eq 0
check "generates the CA" grep -q '^write import-pki/root/generate/internal .*key_type=ec key_bits=256 ttl=17520h' "$STUB_STATE/calls"
check "refuses leaves that outlive the CA" grep -q '^patch import-pki/issuer/default leaf_not_after_behavior=err$' "$STUB_STATE/calls"
check "mints an orphan issuer token" grep -q '^token create -policy=import-ca-issuer -orphan' "$STUB_STATE/calls"
check "prints the issuer token alone on stdout" test "$(cat "$WORK/out")" = issuer-secret
check "keeps the root token out of every bao argv" not grep -rq root-secret "$STUB_STATE/calls"
check "writes neither token to a file" not grep -rqE 'root-secret|issuer-secret' "$STUB_STATE"
check "prints the CA's subject" said 'subject=CN=stub-ca'
check "prints no token on stderr" not grep -qE 'root-secret|issuer-secret' "$WORK/err"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
