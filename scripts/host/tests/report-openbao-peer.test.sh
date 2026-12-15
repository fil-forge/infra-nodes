#!/usr/bin/env bash
# Tests for scripts/host/report-openbao-peer.sh, run from any machine:
#
#   scripts/host/tests/report-openbao-peer.test.sh
#
# The script runs as root, reads this machine's certificate from the control
# volume, asks each peer's OpenBao API for its certificate with
# `openssl s_client`, and reads the Raft configuration through
# `docker exec ... bao`. Here a stub docker answers that read from a file in
# the case's state directory, a stub openssl answers s_client as a peer would
# from a file per peer address and runs the real openssl for everything else,
# and a stub timeout runs its command directly. The machine's certificate is a
# real one, made once for these tests with fixed dates and pasted below, so
# the expected expiry is a known Unix time. The script and lib.sh are copied
# into a temporary directory with /etc/fil-one, /run/fil-one and /mnt moved
# under the case's own root, and stub id, stat and install commands stand in
# for root, a mounted control volume and root ownership. Nothing outside the
# temporary directory changes.
#
# Plain bash 4.4 or later, plus jq and openssl, which the script needs itself.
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
REAL_OPENSSL="$(command -v openssl)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/report-openbao-peer-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1
# Documentation addresses (RFC 5737).
ADDRESS_A=192.0.2.10
ADDRESS_B=198.51.100.20
ADDRESS_C=203.0.113.30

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

# --- Certificates --------------------------------------------------------------

# Machine a's: EC P-256, CN filone-test-zone-1-a, IP:192.0.2.10, valid from
# 2026-12-01 to 2028-11-30, which is 1859155200.
pem_own() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBqTCCAU6gAwIBAgIURQb2vrMFfRZAsD4ZAUYLi69epEswCgYIKoZIzj0EAwIw
HzEdMBsGA1UEAwwUZmlsb25lLXRlc3Qtem9uZS0xLWEwHhcNMjYxMjAxMDAwMDAw
WhcNMjgxMTMwMDAwMDAwWjAfMR0wGwYDVQQDDBRmaWxvbmUtdGVzdC16b25lLTEt
YTBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABP9WPvS0Ncm2xbI6lQE3xF+Lle+g
rNokOkekx9JAlqfXOfm8+QovzkSzEdfUKpZviaEblotiNIlUYEdkaPZxy8+jaDBm
MB0GA1UdDgQWBBQ0c67UwqE6KPvNKAXSHyVM17Br3DAPBgNVHREECDAGhwTAAAIK
MA8GA1UdEwEB/wQFMAMBAf8wDgYDVR0PAQH/BAQDAgKEMBMGA1UdJQQMMAoGCCsG
AQUFBwMBMAoGCCqGSM49BAMCA0kAMEYCIQC6GG9MX2+e06j8xDFF224al7N8mgia
WZWUwXWI43qW4wIhAJBmODOZ45ngmwr8ioMceBmyOOhdlG2CQPdpUG0OgadH
-----END CERTIFICATE-----
PEM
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
# The duration is dropped; the command runs as it is.
cat >"$BIN/timeout" <<'STUB'
#!/usr/bin/env bash
shift
exec "$@"
STUB
# s_client answers from peer-<address> in the state directory: "ok" for a peer
# serving the pinned certificate, "wrong" for one serving another, and no file
# for a peer that does not answer. Every other openssl command is the real one.
cat >"$BIN/openssl" <<STUB
#!/usr/bin/env bash
[ "\$1" = s_client ] || exec "$REAL_OPENSSL" "\$@"
echo "openssl \$*" >>"\$STUB_STATE/calls"
cat >/dev/null
while [ "\$#" -gt 0 ] && [ "\$1" != -connect ]; do shift; done
address="\${2%:*}"
case "\$(cat "\$STUB_STATE/peer-\$address" 2>/dev/null)" in
  ok) printf 'CONNECTED(00000003)\n---\n    Verify return code: 0 (ok)\n---\n'; exit 0 ;;
  wrong) printf 'CONNECTED(00000003)\n---\n    Verify return code: 18 (self-signed certificate)\n---\n'; exit 0 ;;
  *) echo "connect: Connection refused" >&2; exit 1 ;;
esac
STUB
# exec answers `bao read sys/storage/raft/configuration` from raft.json. A file
# bao-down fails it as Docker does when the container is gone.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
[ "$1" = exec ] || { echo "unexpected docker $*" >&2; exit 2; }
[ -t 0 ] || cat >/dev/null
[ ! -e "$STUB_STATE/bao-down" ] || { echo "Error response from daemon: container is not running" >&2; exit 1; }
case "${*: -1}" in
  sys/storage/raft/configuration) cat "$STUB_STATE/raft.json" ;;
  *) echo "unexpected bao $*" >&2; exit 2 ;;
esac
STUB
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

machine() { # machine <letter> [address]
  mkdir -p "$NODE_DIR/machines/$1"
  printf 'OPENBAO_NODE_ID=%s\n' "$1" >"$NODE_DIR/machines/$1/machine.env"
  [ -z "${2:-}" ] || printf 'OPENBAO_ADDRESS=%s\n' "$2" >>"$NODE_DIR/machines/$1/machine.env"
}

# A peer's committed certificate. The stub s_client never reads it.
commit_pin() { echo "pin of $1" >"$NODE_DIR/machines/$1/openbao.crt"; }

# The Raft configuration, one "<node id> <voter>" argument per server.
raft() { # raft <id:true|false>...
  local server servers=()
  for server in "$@"; do
    servers+=("{\"node_id\": \"${server%:*}\", \"voter\": ${server#*:}}")
  done
  local IFS=,
  printf '{"data": {"config": {"servers": [%s]}}}\n' "${servers[*]}" >"$STUB_STATE/raft.json"
}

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
  PROM="$METRICS/openbao_peer.prom"
  mkdir -p "$ROOT/etc/fil-one" "$CONTROL/openbao-tls" "$SRC" "$STUB_STATE" "$NODE_DIR"
  : >"$STUB_STATE/calls"
  cat >"$NODE_DIR/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/control
ENV
  machine a "$ADDRESS_A"
  machine b "$ADDRESS_B"
  commit_pin b
  echo ok >"$STUB_STATE/peer-$ADDRESS_B"
  pem_own >"$CONTROL/openbao-tls/openbao.crt"
  raft a:true b:false
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_MACHINE=a
CONF
  echo host-token >"$ROOT/etc/fil-one/bao-token"
  cp -R "$SCRIPTS/report-openbao-peer.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/report-openbao-peer.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$NODE_DIR/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_report() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/report-openbao-peer.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
lacks() { [ -f "$PROM" ] && ! grep -qF -- "$1" "$PROM"; }
samples() { [ "$(grep -vc '^#' "$PROM")" -eq "$1" ]; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! grep -qF -- "$1" "$STUB_STATE/calls"; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }

# Each family in the file has one HELP and one TYPE line, before its samples,
# which is what the textfile collector needs to parse it.
well_formed() {
  [ -f "$PROM" ] || return 1
  awk '
    /^# HELP / { help[$3]++; next }
    /^# TYPE / { if ($4 != "gauge" || !help[$3]) bad = 1; type[$3]++; next }
    {
      name = $1
      sub(/\{.*/, "", name)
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
new_case "a leader with a non-voter that serves its pin"
run_report
check "succeeds" succeeded
check "writes openbao_peer.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses" well_formed
check "reports the certificate's expiry" has_line "openbao_peer_tls_not_after_timestamp_seconds 1859155200"
check "reports the peer's pin as matching" has_line 'openbao_peer_pin_match{peer="b"} 1'
check "reports one voter" has_line "openbao_raft_voters 1"
check "reports nothing else" samples 3
check "asks the peer's API port, pinned to its certificate" \
  called "openssl s_client -connect $ADDRESS_B:8210 -CAfile $NODE_DIR/machines/b/openbao.crt -verify_ip $ADDRESS_B"
check "leaves its own filone_machine label to Alloy" lacks "filone_machine"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "a peer serving another certificate"
echo wrong >"$STUB_STATE/peer-$ADDRESS_B"
run_report
check "succeeds" succeeded
check "reports the pin as not matching" has_line 'openbao_peer_pin_match{peer="b"} 0'
show_output_on_failure "$before"

before=$failures
new_case "a peer that does not answer"
rm "$STUB_STATE/peer-$ADDRESS_B"
run_report
check "succeeds" succeeded
check "reports the pin as not matching" has_line 'openbao_peer_pin_match{peer="b"} 0'
show_output_on_failure "$before"

before=$failures
new_case "a peer with no committed certificate"
rm "$NODE_DIR/machines/b/openbao.crt"
machine c "$ADDRESS_C"
commit_pin c
echo ok >"$STUB_STATE/peer-$ADDRESS_C"
run_report
check "succeeds" succeeded
check "reports its pin as not matching" has_line 'openbao_peer_pin_match{peer="b"} 0'
check "without asking it" not_called "$ADDRESS_B:8210"
check "and still reports the other peer" has_line 'openbao_peer_pin_match{peer="c"} 1'
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "two voters"
raft a:true b:true
run_report
check "reports two" has_line "openbao_raft_voters 2"
show_output_on_failure "$before"

before=$failures
new_case "OpenBao unreachable"
touch "$STUB_STATE/bao-down"
run_report
check "fails" failed
check "says the voters are left out" said "openbao_raft_voters is left out"
check "leaves the voters out" lacks "openbao_raft_voters"
check "still reports the rest" samples 2
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "no peer on the link yet"
machine b
run_report
check "succeeds" succeeded
check "reports no pin" lacks "openbao_peer_pin_match"
check "still reports the voters" has_line "openbao_raft_voters 1"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "no certificate yet"
rm "$CONTROL/openbao-tls/openbao.crt"
run_report
check "succeeds" succeeded
check "says the expiry is left out" said "its expiry is left out"
check "leaves it out" lacks "openbao_peer_tls_not_after_timestamp_seconds"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "machine off the peer link"
mkdir -p "$METRICS"
echo stale >"$PROM"
machine a
run_report
check "succeeds" succeeded
check "removes the file" test ! -e "$PROM"
check "asks nothing" not_called "s_client"
show_output_on_failure "$before"

# A hand run over SSH brings the caller's locale. This only tests anything on a
# machine with de_DE.UTF-8 installed; elsewhere the C locale stands in for it.
before=$failures
new_case "a German locale"
LC_ALL=de_DE.UTF-8 run_report
check "reads the expiry all the same" has_line "openbao_peer_tls_not_after_timestamp_seconds 1859155200"
show_output_on_failure "$before"

before=$failures
new_case "help and unknown options"
run_report --help
check "help succeeds" succeeded
check "help prints the header" said "Usage:"
run_report --bogus
check "an unknown option fails" failed
check "and names it" said "unknown option: --bogus"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
