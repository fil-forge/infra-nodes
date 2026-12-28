#!/usr/bin/env bash
# Tests for scripts/host/openbao-firewall.sh, run from any machine:
#
#   scripts/host/tests/openbao-firewall.test.sh
#
# The script runs as root against the host's nftables, so here it runs against
# stubs. A stub nft answers `list table` with the last file `nft -f` loaded and
# logs every call; stub id and install stand in for root and root ownership.
# The script and lib.sh are copied into a temporary directory with
# /etc/fil-one and /run/fil-one moved under the case's own root, so nothing
# outside the temporary directory changes. No case has a control volume: the
# script runs at boot, before it is mounted.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/openbao-firewall-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1
# Documentation addresses (RFC 5737).
ADDRESS_A=192.0.2.10
ADDRESS_B=198.51.100.20
ADDRESS_C=203.0.113.30
# The machines' addresses on a private network, where Postgres replicates.
POSTGRES_A=10.0.0.1
POSTGRES_B=10.0.0.2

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
# The loaded table is a copy of the last file `nft -f` read. A file nft-refuses
# fails every load, as nft does on a ruleset it cannot parse.
cat >"$BIN/nft" <<'STUB'
#!/usr/bin/env bash
echo "nft $*" >>"$STUB_STATE/calls"
case "$1" in
  list)
    [ "$*" = "list table ip filone_openbao" ] || exit 2
    [ -e "$STUB_STATE/nft-loaded" ] || { echo "Error: No such file or directory" >&2; exit 1; }
    cat "$STUB_STATE/nft-loaded"
    ;;
  -f)
    [ ! -e "$STUB_STATE/nft-refuses" ] || { echo "Error: syntax error" >&2; exit 1; }
    cp "$2" "$STUB_STATE/nft-loaded"
    ;;
  *) exit 2 ;;
esac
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

machine() { # machine <letter> [address]
  mkdir -p "$NODE_DIR/machines/$1"
  printf 'OPENBAO_NODE_ID=%s\n' "$1" >"$NODE_DIR/machines/$1/machine.env"
  [ -z "${2:-}" ] || printf 'OPENBAO_ADDRESS=%s\n' "$2" >>"$NODE_DIR/machines/$1/machine.env"
}

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  STUB_STATE="$CASE/state"
  NODE_DIR="$ROOT/opt/fil-one/nodes/$NODE"
  RULESET="$ROOT/run/fil-one/openbao-nftables.conf"
  mkdir -p "$ROOT/etc/fil-one" "$SRC" "$STUB_STATE"
  : >"$STUB_STATE/calls"
  machine a "$ADDRESS_A"
  machine b "$ADDRESS_B"
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$ROOT/opt/fil-one
FILONE_MACHINE=a
CONF
  cp -R "$SCRIPTS/openbao-firewall.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/openbao-firewall.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_firewall() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/openbao-firewall.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
loads() { [ "$(grep -c '^nft -f' "$STUB_STATE/calls")" -eq "$1" ]; }
loaded_has() { grep -qF -- "$1" "$STUB_STATE/nft-loaded"; }
loaded_lacks() { ! grep -qF -- "$1" "$STUB_STATE/nft-loaded"; }

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "one peer"
run_firewall
check "succeeds" succeeded
check "loads the table once" loads 1
check "admits the peer" loaded_has "elements = { $ADDRESS_B }"
check "drops the others on both ports" loaded_has "ct direction original ct status dnat tcp dport { 8201, 8210 } ip saddr != @peers drop"
check "hooks forward ahead of Docker" loaded_has "type filter hook forward priority filter - 10; policy accept;"
check "replaces the table whole" loaded_has "delete table ip filone_openbao"
check "leaves this machine's own address out" loaded_lacks "$ADDRESS_A"
check "names the peer" said "admitted to OpenBao's peer ports: $ADDRESS_B"
run_firewall
check "a second run succeeds" succeeded
check "and loads nothing" loads 1
check "and says so" said "nftables table filone_openbao unchanged"
run_firewall status
check "status succeeds" succeeded
run_firewall loaded
check "loaded succeeds" succeeded
show_output_on_failure "$before"

before=$failures
new_case "two peers"
machine c "$ADDRESS_C"
run_firewall
check "succeeds" succeeded
check "admits both" loaded_has "elements = { $ADDRESS_B, $ADDRESS_C }"
show_output_on_failure "$before"

before=$failures
new_case "no peer on the link yet"
machine b
run_firewall
check "succeeds" succeeded
check "loads a table with an empty set" loaded_lacks "elements"
check "still drops both ports" loaded_has "ip saddr != @peers drop"
check "says the ports are closed" said "closed to every address"
run_firewall
check "a second run loads nothing" loads 1
show_output_on_failure "$before"

before=$failures
new_case "table flushed by hand"
run_firewall
sed -i.bak '/saddr != @peers drop/d' "$STUB_STATE/nft-loaded"
run_firewall status
check "status fails" failed
check "and says the ports are open" said "admit every address"
run_firewall loaded
check "loaded fails" failed
run_firewall
check "apply succeeds" succeeded
check "and loads it again" loads 2
show_output_on_failure "$before"

before=$failures
new_case "peer set changed by hand"
run_firewall
# Wrapped over two lines and indented with tabs, as nft lists a long set.
listing="$(cat "$STUB_STATE/nft-loaded")"
printf '%s\n' "${listing/"elements = { $ADDRESS_B }"/"elements = { $ADDRESS_B,"$'\n\t\t\t\t     '"$ADDRESS_C }"}" \
  >"$STUB_STATE/nft-loaded"
run_firewall status
check "status fails" failed
check "and says the set differs" said "differs from the machines in git"
# The same two addresses, wrapped, as the machines in git list them.
machine c "$ADDRESS_C"
run_firewall status
check "status reads a wrapped set" succeeded
machine c
run_firewall
check "apply loads it again" loads 2
run_firewall status
check "after which status succeeds" succeeded
show_output_on_failure "$before"

before=$failures
new_case "Caddy's ports admit peers only"
echo FIREWALL_ADMITS_PEERS_ONLY=true >>"$NODE_DIR/machines/a/machine.env"
run_firewall
check "succeeds" succeeded
check "drops the others on Caddy's ports too" loaded_has "ct direction original ct status dnat tcp dport { 80, 443, 8201, 8210 } ip saddr != @peers drop"
check "says so" said "admitted to OpenBao's peer ports and Caddy's ports 80 and 443: $ADDRESS_B"
sed -i.bak '/saddr != @peers drop/d' "$STUB_STATE/nft-loaded"
run_firewall status
check "status fails without the drop rule" failed
check "and says Caddy's ports are open too" said "OpenBao's peer ports and Caddy's ports 80 and 443 admit every address"
show_output_on_failure "$before"

before=$failures
new_case "a peer whose Caddy admits peers only"
echo FIREWALL_ADMITS_PEERS_ONLY=true >>"$NODE_DIR/machines/b/machine.env"
run_firewall
check "leaves this machine's Caddy open" loaded_has "tcp dport { 8201, 8210 } ip saddr != @peers drop"
show_output_on_failure "$before"

before=$failures
new_case "Caddy's ports closed after the table was loaded"
run_firewall
echo FIREWALL_ADMITS_PEERS_ONLY=true >>"$NODE_DIR/machines/a/machine.env"
run_firewall
check "loads the table again" loads 2
check "with Caddy's ports" loaded_has "tcp dport { 80, 443, 8201, 8210 }"
show_output_on_failure "$before"

before=$failures
new_case "Postgres on the peer link"
echo "POSTGRES_ADDRESS=$POSTGRES_A" >>"$NODE_DIR/machines/a/machine.env"
echo "POSTGRES_ADDRESS=$POSTGRES_B" >>"$NODE_DIR/machines/b/machine.env"
run_firewall
check "succeeds" succeeded
check "drops the others on Postgres's port too" loaded_has "ct direction original ct status dnat tcp dport { 5432, 8201, 8210 } ip saddr != @peers drop"
check "admits the peer from both of its addresses" loaded_has "elements = { $ADDRESS_B, $POSTGRES_B }"
check "leaves this machine's own addresses out" loaded_lacks "$POSTGRES_A"
check "says so" said "admitted to OpenBao's peer ports and Postgres's port 5432: $ADDRESS_B $POSTGRES_B"
run_firewall
check "a second run loads nothing" loads 1
run_firewall status
check "status succeeds" succeeded
show_output_on_failure "$before"

before=$failures
new_case "Postgres published after the table was loaded"
run_firewall
echo "POSTGRES_ADDRESS=$POSTGRES_A" >>"$NODE_DIR/machines/a/machine.env"
run_firewall status
check "status fails: the loaded table does not guard Postgres's port" failed
check "and says which ports git names" said "does not guard OpenBao's peer ports and Postgres's port 5432"
run_firewall
check "apply loads the table again" loads 2
run_firewall status
check "after which status succeeds" succeeded
# A table loaded by hand from an older ruleset, with the file on disk current.
sed -i.bak 's/{ 5432, 8201, 8210 }/{ 8201, 8210 }/' "$STUB_STATE/nft-loaded"
run_firewall status
check "status fails on a table that lost the port" failed
run_firewall
check "and apply loads it again, though its file did not change" loads 3
show_output_on_failure "$before"

before=$failures
new_case "Postgres published where the peer has no Postgres address yet"
echo "POSTGRES_ADDRESS=$POSTGRES_A" >>"$NODE_DIR/machines/a/machine.env"
run_firewall
check "closes Postgres's port to every address but the peer's" loaded_has "tcp dport { 5432, 8201, 8210 } ip saddr != @peers drop"
check "admits the peer's one address" loaded_has "elements = { $ADDRESS_B }"
show_output_on_failure "$before"

before=$failures
new_case "Postgres's port and Caddy's ports admit peers only"
echo "POSTGRES_ADDRESS=$POSTGRES_A" >>"$NODE_DIR/machines/a/machine.env"
echo FIREWALL_ADMITS_PEERS_ONLY=true >>"$NODE_DIR/machines/a/machine.env"
run_firewall
check "guards all of them" loaded_has "tcp dport { 80, 443, 5432, 8201, 8210 } ip saddr != @peers drop"
check "names all of them" said "admitted to OpenBao's peer ports, Postgres's port 5432 and Caddy's ports 80 and 443: $ADDRESS_B"
show_output_on_failure "$before"

before=$failures
new_case "a peer's POSTGRES_ADDRESS that is not an IPv4 address"
echo "POSTGRES_ADDRESS=postgres.example" >>"$NODE_DIR/machines/b/machine.env" # a name, not an address
run_firewall
check "fails" failed
check "names it" said "POSTGRES_ADDRESS in machines/b/machine.env is 'postgres.example', not an IPv4 address"
check "loads nothing" loads 0
show_output_on_failure "$before"

before=$failures
new_case "FIREWALL_ADMITS_PEERS_ONLY that is not true or false"
echo FIREWALL_ADMITS_PEERS_ONLY=yes >>"$NODE_DIR/machines/a/machine.env" # only true or false
run_firewall
check "fails" failed
check "names it" said "FIREWALL_ADMITS_PEERS_ONLY in machines/a/machine.env is 'yes'"
check "loads nothing" loads 0
show_output_on_failure "$before"

before=$failures
new_case "nft refuses the ruleset"
touch "$STUB_STATE/nft-refuses"
run_firewall
check "fails" failed
check "says so" said "nft refused the ruleset"
check "removes the ruleset file so the next run loads" test ! -e "$RULESET"
show_output_on_failure "$before"

before=$failures
new_case "machine off the peer link"
machine a
run_firewall
check "fails" failed
check "says so" said "this machine is not on the OpenBao peer link"
check "loads nothing" loads 0
show_output_on_failure "$before"

before=$failures
new_case "peer address that is not an IPv4 address"
machine b 198.51.100.020
run_firewall
check "fails" failed
check "names it" said "OPENBAO_ADDRESS in machines/b/machine.env is '198.51.100.020'"
check "loads nothing" loads 0
show_output_on_failure "$before"

before=$failures
new_case "loaded without node.conf"
run_firewall
rm "$ROOT/etc/fil-one/node.conf"
run_firewall loaded
check "succeeds" succeeded
run_firewall bogus
check "an unknown command fails" failed
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
