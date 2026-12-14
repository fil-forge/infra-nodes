#!/usr/bin/env bash
# Tests for scripts/host/openbao-peer-cert.sh, run from any machine:
#
#   scripts/host/tests/openbao-peer-cert.test.sh
#
# The script runs as root and writes the machine's key, certificate and the
# peers' pins under the control volume. Here the script and lib.sh are copied
# into a temporary directory with /etc/fil-one, /run/fil-one and /mnt moved
# under the case's own root, and stub id, stat and install commands stand in
# for root, a mounted control volume and root ownership. openssl is the real
# one, so the certificates are real. Nothing outside the temporary directory
# changes.
#
# Plain bash 4.4 or later, plus openssl, which the script needs itself.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/openbao-peer-cert-test.XXXXXX")"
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
# is_mounted compares a directory's device with the root's.
cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB
# The real install, without the ownership a test run cannot set.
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

# A checkout whose node has machines a and b, with a on the peer link and b on
# it when given its address.
write_checkout() { # write_checkout <checkout> <a's address or ""> <b's address or "">
  local node_dir="$1/nodes/$NODE"
  mkdir -p "$node_dir/machines/a" "$node_dir/machines/b"
  cat >"$node_dir/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=$ROOT/mnt/control
ENV
  printf 'OPENBAO_NODE_ID=a\n' >"$node_dir/machines/a/machine.env"
  [ -z "$2" ] || printf 'OPENBAO_ADDRESS=%s\n' "$2" >>"$node_dir/machines/a/machine.env"
  : >"$node_dir/machines/b/machine.env"
  [ -z "$3" ] || printf 'OPENBAO_ADDRESS=%s\n' "$3" >>"$node_dir/machines/b/machine.env"
}

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  CHECKOUT="$ROOT/opt/fil-one"
  TLS="$ROOT/mnt/control/openbao-tls"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/mnt/control" "$SRC"
  write_checkout "$CHECKOUT" "$ADDRESS_A" "$ADDRESS_B"
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_MACHINE=a
CONF
  cp -R "$SCRIPTS/openbao-peer-cert.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/openbao-peer-cert.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_cert() {
  status=0
  PATH="$BIN:$PATH" bash "$SRC/openbao-peer-cert.sh" "$@" >"$CASE/stdout" 2>"$CASE/stderr" || status=$?
}

# A self-signed certificate for an address, as a peer's committed pin.
make_pin() { # make_pin <address> <file>
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -keyout "$CASE/pin.key" -out "$2" -days 30 -subj "/CN=pin" \
    -addext "subjectAltName=IP:$1" -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,digitalSignature,keyCertSign" \
    -addext "extendedKeyUsage=serverAuth" 2>/dev/null
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/stdout" "$CASE/stderr"; }
mode_is() { [ -n "$(find "$1" -prune -perm "$2")" ]; }
same_file() { cmp -s "$1" "$2"; }
cert_text() { openssl x509 -in "$TLS/openbao.crt" -noout -text; }
has_text() { grep -qF -- "$1" <<<"$(cert_text)"; }
# In one format, whichever version of openssl prints it.
subject_is() {
  [ "$(openssl x509 -in "$TLS/openbao.crt" -noout -subject -nameopt RFC2253)" = "subject=$1" ]
}
# The certificate verifies strictly as its own CA, for a server at A's address.
verifies() {
  openssl verify -x509_strict -purpose sslserver -verify_ip "$ADDRESS_A" \
    -CAfile "$TLS/openbao.crt" "$TLS/openbao.crt" >/dev/null 2>&1
}
valid_for_two_years() {
  openssl x509 -in "$TLS/openbao.crt" -noout -checkend $((729 * 86400)) >/dev/null &&
    ! openssl x509 -in "$TLS/openbao.crt" -noout -checkend $((731 * 86400)) >/dev/null
}
stdout_is_the_cert() { same_file "$CASE/stdout" "$TLS/openbao.crt"; }
key_matches_cert() {
  [ "$(openssl pkey -in "$TLS/openbao.key" -pubout)" = "$(openssl x509 -in "$TLS/openbao.crt" -noout -pubkey)" ]
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/stdout" "$CASE/stderr"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "init"
run_cert init
check "succeeds" succeeded
check "prints only the certificate on stdout" stdout_is_the_cert
check "says where to commit it" said "Commit this as nodes/$NODE/machines/a/openbao.crt:"
check "names the machine in the common name" subject_is "CN=filone-test-zone-1-a"
check "names the machine's address" has_text "IP Address:$ADDRESS_A"
check "verifies strictly as a server certificate for that address" verifies
check "is valid for two years" valid_for_two_years
check "writes the key that goes with it" key_matches_cert
check "keeps the key from other users" mode_is "$TLS/openbao.key" 640
check "lets the openbao group into the directory" mode_is "$TLS" 750
check "leaves no work directory behind" test -z "$(find "$TLS" -name '.*')"
show_output_on_failure "$before"

before=$failures
new_case "init with a key already there"
run_cert init
cp "$TLS/openbao.key" "$CASE/first.key"
run_cert init
check "fails" failed
check "points to --replace" said "run with --replace only to rotate it"
check "leaves the key" same_file "$TLS/openbao.key" "$CASE/first.key"
run_cert init --replace
check "--replace succeeds" succeeded
check "and writes a new key" bash -c '! cmp -s "$1" "$2"' _ "$TLS/openbao.key" "$CASE/first.key"
check "that goes with the new certificate" key_matches_cert
show_output_on_failure "$before"

before=$failures
new_case "init off the peer link"
write_checkout "$CHECKOUT" "" "$ADDRESS_B"
run_cert init
check "fails" failed
check "says the machine is not on the link" said "this machine is not on the OpenBao peer link"
check "writes nothing" test ! -e "$TLS"
show_output_on_failure "$before"

before=$failures
new_case "init from another checkout"
write_checkout "$CHECKOUT" "" ""
write_checkout "$CASE/branch" "$ADDRESS_A" ""
run_cert init --checkout "$CASE/branch"
check "succeeds" succeeded
check "uses that checkout's address" has_text "IP Address:$ADDRESS_A"
run_cert init --checkout "$CASE/nowhere"
check "fails for a checkout without the node" failed
check "and says so" said "no directory for node '$NODE' in $CASE/nowhere"
show_output_on_failure "$before"

before=$failures
new_case "install before the peer commits its certificate"
run_cert install
check "succeeds" succeeded
check "names the peer left out" said "no committed certificate yet, left out of peers.crt: b"
check "writes an empty peers.crt" test -f "$TLS/peers.crt" -a ! -s "$TLS/peers.crt"
show_output_on_failure "$before"

before=$failures
new_case "install the peer's certificate"
make_pin "$ADDRESS_B" "$CHECKOUT/nodes/$NODE/machines/b/openbao.crt"
run_cert install
check "succeeds" succeeded
check "writes the peer's certificate to peers.crt" same_file "$TLS/peers.crt" "$CHECKOUT/nodes/$NODE/machines/b/openbao.crt"
check "readable inside the container" mode_is "$TLS/peers.crt" 644
run_cert install
check "a second run" succeeded
check "changes nothing" said "OpenBao peer pins unchanged"
show_output_on_failure "$before"

before=$failures
new_case "install a certificate for another address"
run_cert install
make_pin 203.0.113.9 "$CHECKOUT/nodes/$NODE/machines/b/openbao.crt"
run_cert install
check "fails" failed
check "names the certificate" said "machines/b/openbao.crt fails strict verification as the certificate of $ADDRESS_B"
check "leaves peers.crt as it was" test -f "$TLS/peers.crt" -a ! -s "$TLS/peers.crt"
show_output_on_failure "$before"

before=$failures
new_case "usage"
run_cert
check "no command fails" failed
run_cert install --replace
check "an option of init after install fails" failed
check "and prints the usage" said "usage: openbao-peer-cert.sh init"
run_cert init --checkout
check "--checkout without a directory fails" failed
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
