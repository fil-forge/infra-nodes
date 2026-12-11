#!/usr/bin/env bash
# Tests for scripts/host/check-piri-wallets.sh and the wallet report
# onboarding-request.sh prints, run from any machine:
#
#   scripts/host/tests/check-piri-wallets.test.sh
#
# A stub docker answers the apps project's service list and OpenBao's reads from
# files in the case's state directory, and a stub cast answers the registry and
# the balances the same way. Both append every call to a log, which is how the
# cases check that nothing but an address is read from OpenBao and that nothing
# is sent. The scripts and lib.sh are copied into a temporary directory with
# /etc/fil-one, /run/fil-one and /mnt moved under the case's own root, and stub
# id, stat and install commands stand in for root, a mounted control volume and
# root ownership. Nothing outside the temporary directory changes.
#
# Plain bash and awk, written for the bash 3.2 macOS ships as well as for a
# current one.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
REAL_INSTALL="$(command -v install)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-piri-wallets-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=testnode
REGISTRY=0x839e5c9988e4e9977d40708d0094103c0839Ac9D
WALLET0=0x1111111111111111111111111111111111111111
WALLET1=0x2222222222222222222222222222222222222222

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

write_stubs() {
  local bin="$1"

  # docker: the apps project's services, `bao status`, and `bao kv get` of one
  # field, read from $STUB_STATE/bao/<path>.<field>. A file bao-sealed makes
  # `bao status` fail as a sealed OpenBao does.
  cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case " $* " in
  *" config --no-interpolate --services "*)
    cat "$STUB_STATE/services"
    exit 0 ;;
  *" bao status "*)
    [ -e "$STUB_STATE/bao-sealed" ] && exit 2
    exit 0 ;;
  *" bao kv get "*)
    [ -n "${BAO_TOKEN:-}" ] || { echo "docker stub: no BAO_TOKEN" >&2; exit 1; }
    field="" path=""
    for arg in "$@"; do
      case "$arg" in
        -field=*) field="${arg#-field=}" ;;
        -*) ;;
        *) path="$arg" ;;
      esac
    done
    file="$STUB_STATE/bao/$path.$field"
    [ -f "$file" ] || exit 2
    cat "$file"
    exit 0 ;;
esac
echo "docker stub: unexpected call: $*" >&2
exit 1
STUB

  # cast: `cast call <registry> <signature> <address> --rpc-url <url>` and
  # `cast balance --ether <address> --rpc-url <url>`, answered from
  # $STUB_STATE/chain/<address>.{registered,id,balance}. A file cast-fails
  # fails every call, as an unreachable endpoint does.
  cat >"$bin/cast" <<'STUB'
#!/usr/bin/env bash
echo "cast $*" >>"$STUB_STATE/calls"
[ -e "$STUB_STATE/cast-fails" ] && { echo "cast stub: connection refused" >&2; exit 1; }
chain="$STUB_STATE/chain"
case "$1" in
  call)
    case "$3" in
      'isRegisteredProvider(address)(bool)') cat "$chain/$4.registered" ;;
      'addressToProviderId(address)(uint256)') cat "$chain/$4.id" ;;
      *) echo "cast stub: unexpected signature $3" >&2; exit 1 ;;
    esac ;;
  balance)
    [ "$2" = --ether ] || { echo "cast stub: balance without --ether" >&2; exit 1; }
    cat "$chain/$3.balance" ;;
  *) echo "cast stub: unexpected call: $*" >&2; exit 1 ;;
esac
STUB

  printf '#!/usr/bin/env bash\necho 0\n' >"$bin/id"

  # is_mounted compares a directory's device with the root's.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && { echo 1; exit 0; }
echo 2
STUB

  # The real install, without the root ownership a test run cannot set.
  cat >"$bin/install" <<STUB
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

  chmod +x "$bin"/*
}

# --- Fixtures ----------------------------------------------------------------

bao_field() { # bao_field <path> <field> <value>
  printf '%s' "$3" >"$STUB_STATE/bao/$1.$2"
}

# chain_wallet <address> <registered> <provider id> <balance in FIL>
chain_wallet() {
  printf '%s\n' "$2" >"$STUB_STATE/chain/$1.registered"
  printf '%s\n' "$3" >"$STUB_STATE/chain/$1.id"
  printf '%s\n' "$4" >"$STUB_STATE/chain/$1.balance"
}

# --- Cases -------------------------------------------------------------------

new_case() { # new_case <name> [extra node.env line]
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  STUB_STATE="$CASE/state"
  BIN="$CASE/bin"
  SRC="$CASE/src"
  CHECKOUT="$ROOT/opt/fil-one"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/run/fil-one" "$ROOT/mnt/fil-one/control" \
    "$STUB_STATE/bao" "$STUB_STATE/chain" "$BIN" "$SRC" "$CHECKOUT/nodes/$NODE"
  : >"$STUB_STATE/calls"
  printf 'piri-0\npiri-1\ningot\n' >"$STUB_STATE/services"
  printf 'test-token' >"$ROOT/etc/fil-one/bao-token"
  write_stubs "$BIN"

  cat >"$CHECKOUT/nodes/$NODE/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
PIRI_HOSTNAME_SUFFIX=test-1.example.org
INGOT_DID=did:web:s3.test-1.example.net
CHAIN_ID=314159
SERVICE_PROVIDER_REGISTRY_ADDRESS=$REGISTRY
${2:-}
ENV
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
CONF

  bao_field piri-0 owner_wallet_address "$WALLET0"
  bao_field piri-1 owner_wallet_address "$WALLET1"

  # The code under test, with its absolute paths moved under the case root.
  cp -R "$SCRIPTS/check-piri-wallets.sh" "$SCRIPTS/onboarding-request.sh" "$SCRIPTS/lib.sh" \
    "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/check-piri-wallets.sh" "$SRC/onboarding-request.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_script() { # run_script <script> [env assignment...]
  local script="$1"
  shift
  status=0
  # ${1+"$@"}: an empty "$@" is unbound under set -u in some older bash.
  env PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" ${1+"$@"} \
    bash "$SRC/$script" >"$CASE/output" 2>&1 || status=$?
}

run_with_args() { # run_with_args <script> [argument...]
  local script="$1"
  shift
  status=0
  env PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/$script" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
said_line() { grep -qE -- "$1" "$CASE/output"; }
# said_line_order <pattern>...: each pattern matches a line, in this order.
said_line_order() {
  local pattern line previous=0
  for pattern in "$@"; do
    line="$(grep -nE -- "$pattern" "$CASE/output" | head -n 1 | cut -d: -f1)"
    [ -n "$line" ] && [ "$line" -gt "$previous" ] || return 1
    previous="$line"
  done
}
not_said() { ! grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }

# Every call the scripts made is one of these: the apps project's services,
# `bao status`, a `kv get` of one field that holds no key (onboarding-request.sh
# also reads the DIDs and delegations), the registry's two views and a balance.
# Any other call fails the check, so another way of reading OpenBao, a wallet's
# key or a send would be caught, even where the stub refused it and the script
# carried on.
read_only() {
  local hex='0x[0-9a-fA-F]{40}' chain='--rpc-url [^ ]+ --rpc-timeout 15'
  local allowed
  allowed="^docker compose --project-directory [^ ]+ -p filone-apps config --no-interpolate --services\$"
  allowed+="|^docker exec -i -e BAO_ADDR=http://127\\.0\\.0\\.1:8200 filone-openbao bao status\$"
  allowed+="|^docker exec -i -e BAO_ADDR=http://127\\.0\\.0\\.1:8200 -e BAO_CLIENT_TIMEOUT=[0-9]+s -e BAO_MAX_RETRIES -e BAO_TOKEN filone-openbao bao kv get -mount=filone -field=(owner_wallet_address|did|sprue_proof) [a-z0-9-]+\$"
  allowed+="|^cast call $REGISTRY (isRegisteredProvider\\(address\\)\\(bool\\)|addressToProviderId\\(address\\)\\(uint256\\)) $hex $chain\$"
  allowed+="|^cast balance --ether $hex $chain\$"
  [ "$(grep -cvE -- "$allowed" "$STUB_STATE/calls")" -eq 0 ]
}

# The proof-writing lines come first, then the make commands that read the
# files they write.
proofs_before_make() {
  local first_make last_printf
  first_make="$(grep -n '^    make onboard-appliance ' "$CASE/output" | head -n 1 | cut -d: -f1)"
  last_printf="$(grep -n "^    printf '%s' '" "$CASE/output" | tail -n 1 | cut -d: -f1)"
  [ "$(grep -c "^    printf '%s' '" "$CASE/output")" -eq 2 ] &&
    [ -n "$first_make" ] && [ "$last_printf" -lt "$first_make" ]
}

# makes_joined: the make runs form one command, each joined to the next by &&,
# so pasting them runs each with the terminal free for its prompt. Checked as a
# paste reaches a shell: the block, then the answers, on one stdin, with a make
# that reads its answer from it. bash reads a piped script a byte at a time, so
# a run that started before the next was read would take that line as its
# answer and fail.
makes_joined() {
  local dir="$CASE/joined" bin="$CASE/joined-bin"
  rm -rf "$dir" "$bin" && mkdir -p "$dir" "$bin"
  cat >"$bin/make" <<'STUB'
#!/usr/bin/env bash
read -r reply
[ "$reply" = onboard ] || exit 1
printf '%s\n' "$*" >>runs
STUB
  chmod +x "$bin/make"
  sed -n '/^    make onboard-appliance /,/^$/p' "$CASE/output" | grep -v '^$' >"$CASE/block"
  (cd "$dir" && { cat "$CASE/block" && printf 'onboard\nonboard\n'; } |
    PATH="$bin:$PATH" bash) || return 1
  [ "$(wc -l <"$dir/runs" | tr -d ' ')" -eq 2 ] &&
    grep -q 'PIRI_PROOF=piri-0-proof.txt' "$dir/runs" &&
    grep -q 'PIRI_PROOF=piri-1-proof.txt' "$dir/runs"
}

# block_ends_at_step_2: between the last make run, the one not joined by &&,
# and "Step 2:" there are only blank lines, so nothing pasted after the block
# reaches a prompt.
block_ends_at_step_2() {
  local between
  between="$(sed -n '/ingot-proof\.txt"$/,/^Step 2: /p' "$CASE/output" | sed -e '1d' -e '$d')"
  grep -q '^Step 2: ' "$CASE/output" && [ -z "$(tr -d '[:space:]' <<<"$between")" ]
}

# proofs_written_by <shell>: run the printed printf lines in that shell in an
# empty directory, as an operator pasting them would, and compare each file
# with the delegation OpenBao holds, byte for byte.
proofs_written_by() {
  local dir="$CASE/pasted-$1" service
  rm -rf "$dir" && mkdir -p "$dir"
  grep "^    printf '%s' '" "$CASE/output" >"$CASE/paste"
  (cd "$dir" && "$1" "$CASE/paste") || return 1
  [ "$(find "$dir" -type f | wc -l | tr -d ' ')" -eq 2 ] || return 1
  for service in piri-0 piri-1; do
    cmp -s "$dir/$service-proof.txt" "$STUB_STATE/bao/$service.sprue_proof" || return 1
  done
}

show_output_on_failure() { # show_output_on_failure <failures before the case>
  [ "$failures" -eq "$1" ] && return 0
  echo "    --- output ---"
  sed 's/^/    /' "$CASE/output"
  echo "    --- calls ---"
  sed 's/^/    /' "$STUB_STATE/calls"
}

before=$failures
new_case "both registered, one low"
chain_wallet "$WALLET0" true 12 5.873000000000000000
chain_wallet "$WALLET1" true 13 0.412300000000000000
run_script check-piri-wallets.sh
check "exits zero" succeeded
check "names the node" said "=== Piri owner wallets ($NODE) ==="
check "piri-0 is a registered provider and ok" \
  said_line "^  piri-0 +$WALLET0 +provider 12 +5\.8730 tFIL +✅ ok$"
check "piri-1 is low, topped up to 2 and rounded up to the cent" \
  said_line "^  piri-1 +$WALLET1 +provider 13 +0\.4123 tFIL +⚠️ low: send 1\.59 tFIL$"
check "does not say there is nothing to fund" not_said "nothing to fund"
check "does not list addresses apart from the table" \
  [ "$(grep -c "$WALLET1" "$CASE/output")" -eq 1 ]
check "points at the Calibration faucet" said "https://faucet.reiers.io"
check "says how to use it" said "Paste one address into the tFIL box and click Send tFIL"
check "and to check the balances afterwards" \
  said "check the balances again with"
check "with check-piri-wallets.sh" said_line "^  scripts/host/check-piri-wallets\\.sh\\.$"
check "reads Calibration through Glif's public endpoint" \
  called "--rpc-url https://api.calibration.node.glif.io/rpc/v1"
check "asks the stage's registry" called "cast call $REGISTRY "
check "gives each read a timeout" called "--rpc-timeout 15"
check "reads nothing but addresses and sends nothing" read_only
show_output_on_failure "$before"

before=$failures
new_case "amounts at the edges"
chain_wallet "$WALLET0" true 12345 0.900000000000000000
chain_wallet "$WALLET1" true 13 0.999960000000000000
printf '12345 [1.234e4]\n' >"$STUB_STATE/chain/$WALLET0.id"
run_script check-piri-wallets.sh
check "exits zero" succeeded
check "drops cast's scientific form from a large provider ID" \
  said_line "^  piri-0 +$WALLET0 +provider 12345 "
check "sends 1.10 to 0.9, not a cent more" said_line "^  piri-0 .* +0\.9000 tFIL +⚠️ low: send 1\.10 tFIL$"
check "shows a balance just under 1 cut, not rounded up to 1" \
  said_line "^  piri-1 .* +0\.9999 tFIL +⚠️ low: send 1\.01 tFIL$"
show_output_on_failure "$before"

before=$failures
new_case "a registered Piri whose provider ID cannot be read"
chain_wallet "$WALLET0" true 7 3
chain_wallet "$WALLET1" true 8 3
rm "$STUB_STATE/chain/$WALLET0.id"
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "shows piri-0 without an ID" said_line "^  piri-0 +$WALLET0 +provider \? +3\.0000 tFIL +✅ ok$"
check "still reports piri-1" said_line "^  piri-1 +$WALLET1 +provider 8 +3\.0000 tFIL +✅ ok$"
check "does not say every wallet holds enough" not_said "Every wallet holds enough"
show_output_on_failure "$before"

before=$failures
new_case "one not registered and empty, one ready to register"
chain_wallet "$WALLET0" false 0 0.000000000000000000
chain_wallet "$WALLET1" false 0 6.500000000000000000
run_script check-piri-wallets.sh
check "exits zero" succeeded
check "piri-0 needs the registration's 6" \
  said_line "^  piri-0 +$WALLET0 +not registered +0\.0000 tFIL +🆕 send 6\.00 tFIL to register$"
check "piri-1 holds enough to register" \
  said_line "^  piri-1 +$WALLET1 +not registered +6\.5000 tFIL +✅ funded; registers on first start$"
check "does not ask for a provider ID it has none of" \
  not_called addressToProviderId
show_output_on_failure "$before"

before=$failures
new_case "thresholds from the environment"
chain_wallet "$WALLET0" true 12 3
chain_wallet "$WALLET1" false 0 2
run_script check-piri-wallets.sh PIRI_WALLET_LOW=4 PIRI_WALLET_TOP_UP=10 PIRI_WALLET_REGISTER=7.5
check "exits zero" succeeded
check "a registered wallet under the low mark is topped up to the target" \
  said_line "^  piri-0 .* +⚠️ low: send 7\.00 tFIL$"
check "an unregistered one is filled to the registration amount" \
  said_line "^  piri-1 .* +🆕 send 5\.50 tFIL to register$"
run_script check-piri-wallets.sh PIRI_WALLET_LOW=lots
check "a threshold that is not an amount fails" failed
check "and says so" said "Could not check the wallets: PIRI_WALLET_REGISTER, PIRI_WALLET_LOW and PIRI_WALLET_TOP_UP must be amounts in FIL; got 'lots'."
check "but still prints the addresses" said_line "^  piri-1 +$WALLET1$"
run_script check-piri-wallets.sh PIRI_WALLET_LOW=3 PIRI_WALLET_TOP_UP=2
check "a target under the low mark fails" failed
check "and says so" said "PIRI_WALLET_TOP_UP (2) is under PIRI_WALLET_LOW (3)"
show_output_on_failure "$before"

before=$failures
new_case "an endpoint from the environment"
chain_wallet "$WALLET0" true 12 5
chain_wallet "$WALLET1" true 13 5
run_script check-piri-wallets.sh PIRI_WALLET_RPC_URL=https://rpc.example.org/v1
check "exits zero" succeeded
check "reads through it" called "--rpc-url https://rpc.example.org/v1"
check "and not through Glif" not_called glif
check "says there is nothing to fund" said "Every wallet holds enough: nothing to fund."
show_output_on_failure "$before"

before=$failures
new_case "mainnet"
sed -e 's/^CHAIN_ID=.*/CHAIN_ID=314/' "$CHECKOUT/nodes/$NODE/node.env" >"$CASE/node.env"
mv "$CASE/node.env" "$CHECKOUT/nodes/$NODE/node.env"
chain_wallet "$WALLET0" true 12 0.5
chain_wallet "$WALLET1" true 13 5
run_script check-piri-wallets.sh
check "exits zero" succeeded
check "counts in FIL" said_line "^  piri-0 .* 0\.5000 FIL +⚠️ low: send 1\.50 FIL$"
check "reads mainnet through Glif's public endpoint" \
  called "--rpc-url https://api.node.glif.io/rpc/v1"
check "does not point at a faucet" not_said faucet
show_output_on_failure "$before"

before=$failures
new_case "the chain cannot be read"
touch "$STUB_STATE/cast-fails"
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "still prints piri-0's address" said_line "^  piri-0 +$WALLET0 +could not read"
check "and piri-1's" said_line "^  piri-1 +$WALLET1$"
check "stops asking the chain after the first failure" not_called "$WALLET1 --rpc-url"
check "and does not say there is nothing to fund" not_said "nothing to fund"
check "names the endpoint and says to run it again" \
  said "Could not check the wallets: https://api.calibration.node.glif.io/rpc/v1 did not answer as expected; run scripts/host/check-piri-wallets.sh again."
show_output_on_failure "$before"

before=$failures
new_case "no endpoint for the chain"
sed -e 's/^CHAIN_ID=.*/CHAIN_ID=31337/' "$CHECKOUT/nodes/$NODE/node.env" >"$CASE/node.env"
mv "$CASE/node.env" "$CHECKOUT/nodes/$NODE/node.env"
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "prints the addresses" said_line "^  piri-1 +$WALLET1$"
check "says what to set" said "no JSON-RPC endpoint is known for chain 31337; set PIRI_WALLET_RPC_URL"
check "asks the chain nothing" not_called "cast "
show_output_on_failure "$before"

before=$failures
new_case "a Piri without a wallet address"
rm "$STUB_STATE/bao/piri-1.owner_wallet_address"
chain_wallet "$WALLET0" true 12 5
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "reports piri-0 as usual" said_line "^  piri-0 .* +✅ ok$"
check "says to run keygen.sh for piri-1" \
  said "piri-1   no owner wallet address in OpenBao; run keygen.sh"
check "and does not blame the chain" not_said "Could not check the wallets"
check "nor say there is nothing to fund" not_said "nothing to fund"
show_output_on_failure "$before"

before=$failures
new_case "no cast"
rm "$BIN/cast"
run_script check-piri-wallets.sh PATH="$BIN:/usr/bin:/bin"
check "exits non-zero" failed
check "prints the addresses" said_line "^  piri-0 +$WALLET0$"
check "says to install it" said "cast is not on PATH; run scripts/host/install-tools.sh"
show_output_on_failure "$before"

before=$failures
new_case "no registry address"
sed -e '/^SERVICE_PROVIDER_REGISTRY_ADDRESS=/d' "$CHECKOUT/nodes/$NODE/node.env" >"$CASE/node.env"
mv "$CASE/node.env" "$CHECKOUT/nodes/$NODE/node.env"
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "prints the addresses" said_line "^  piri-1 +$WALLET1$"
check "names the missing setting" said "nodes/$NODE/node.env has no SERVICE_PROVIDER_REGISTRY_ADDRESS"
check "asks the chain nothing" not_called "cast "
show_output_on_failure "$before"

before=$failures
new_case "OpenBao sealed"
touch "$STUB_STATE/bao-sealed"
run_script check-piri-wallets.sh
check "exits non-zero" failed
check "says so" said "OpenBao is sealed"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh prints the report"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "EH4sIAAAAAAA/+$service/AbC_d-e=="
done
chain_wallet "$WALLET0" false 0 0
chain_wallet "$WALLET1" true 13 5
run_script onboarding-request.sh
check "exits zero" succeeded
check "prints piri-0's need" said_line "^  piri-0 .* +🆕 send 6\.00 tFIL to register$"
check "and piri-1's state" said_line "^  piri-1 .* +provider 13 .* +✅ ok$"
check "tells the operator to fund what is marked" said "Fund the wallets marked"
check "goes on to the hilt delegation" said "scripts/host/store-hilt-proof.sh -"
check "and asks central to send it back" said "send back the ingot-proof.txt"
check "reads nothing but addresses and proofs, and sends nothing" read_only
check "prints its steps in order" said_line_order "^Step 1: " "^Step 2: " "^Step 3: " "^Step 4: "
check "prints the commands that write the proofs before the make commands" proofs_before_make
check "and pasted into bash, they write each proof exactly" proofs_written_by bash
check "and into a POSIX sh" proofs_written_by sh
check "joins the make runs so each prompt waits for its answer" makes_joined
check "asks central to check the Ingot DID" said_line_order \
  "^  did:web:s3\.test-1\.example\.net\$" "^  If one is not, stop and tell you: nodes/$NODE/node\.env's\$"
check "the block starts by removing a leftover ingot-proof.txt" said_line_order \
  "^    rm -f ingot-proof\.txt\$" "^    printf "
check "before the block, so it is not sent as part of it" said_line_order "Ingot DID the output shows" "^    printf "
check "and nothing but a blank line follows the block" block_ends_at_step_2
check "ends by starting the apps" said "    sudo scripts/host/provision-apps.sh"
check "onboarding every Piri, asks for no check of central's record" not_said "recorded Piri DIDs"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh when OpenBao already holds the hilt delegation"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "EH4sIAAAAAAA/+$service/AbC_d-e=="
done
bao_field ingot hilt_proof "EH4sIAAAAAAA/+ingot/AbC=="
chain_wallet "$WALLET0" true 12 5
chain_wallet "$WALLET1" true 13 5
run_script onboarding-request.sh
check "exits zero" succeeded
check "still asks central to send it back" said "send back the ingot-proof.txt"
check "and to store it, since central may have issued a new one" said "    sudo scripts/host/store-hilt-proof.sh -"
check "never says there is nothing to store" not_said "nothing to store"
check "says the wallets need nothing" said "Every wallet holds enough: nothing to fund."
check "still ends by starting the apps" said "    sudo scripts/host/provision-apps.sh"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh for one Piri"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "EH4sIAAAAAAA/+$service/AbC_d-e=="
done
chain_wallet "$WALLET0" true 12 5
chain_wallet "$WALLET1" false 0 0
run_with_args onboarding-request.sh piri-1
check "exits zero" succeeded
check "writes only piri-1's delegation" said_line "^    printf '%s' '[^']*' >piri-1-proof\.txt$"
check "and not piri-0's" not_said "piri-0-proof.txt"
check "onboards only piri-1" said "PIRI_PROOF=piri-1-proof.txt"
check "in one run, joined to nothing" said_line '^      ONBOARD_ARGS="--proof-out ingot-proof\.txt"$'
check "asks central to check its record lists the other Piri" said_line_order \
  "recorded Piri DIDs" "^  did:web:piri-0\.test-1\.example\.org\$" \
  "^  If one is missing, stop and tell you: that Piri needs onboarding too\.\$" "^    rm -f "
check "and not the one it onboards" not_said "  did:web:piri-1.test-1.example.org"
check "and nothing but a blank line follows the block" block_ends_at_step_2
check "still reports every wallet" said_line "^  piri-0 .* +ok$"
check "and marks piri-1 to fund" said_line "^  piri-1 +$WALLET1 .* +🆕 send 6\.00 tFIL to register$"
run_with_args onboarding-request.sh piri-7
check "a name that is not a Piri of the node fails" failed
check "and names the node's Piris" said "'piri-7' is not a Piri of this node; its Piris are: piri-0 piri-1"
check "and prints no commands" not_said "printf '%s'"
run_with_args onboarding-request.sh ingot
check "so does a service that is not a Piri" said "'ingot' is not a Piri of this node"
run_with_args onboarding-request.sh "piri-0 piri-1"
check "so do two names in one argument" said "'piri-0 piri-1' is not a Piri of this node"
check "with nothing printed" not_said "printf '%s'"
run_with_args onboarding-request.sh piri-0 piri-1 piri-0
check "a name given twice fails" failed
check "and says so" said "'piri-0' is named twice"
check "with nothing printed" not_said "printf '%s'"
run_with_args onboarding-request.sh piri-1 piri-0
check "two names in reverse order succeed" succeeded
check "and their runs are joined so each prompt waits for its answer" makes_joined
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh with a delegation that is not base64"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "EH4sIAAAAAAA/+$service/AbC_d-e=="
done
bao_field piri-1 sprue_proof "EH4s'; touch pwned; echo '"
run_script onboarding-request.sh
check "exits non-zero" failed
check "says which delegation and what to do" \
  said "the piri-1 delegation in OpenBao is not base64; run keygen.sh"
check "prints no commands" not_said "printf '%s'"
bao_field piri-1 sprue_proof "EH4s\\x"
run_script onboarding-request.sh
check "refuses a backslash too" said "the piri-1 delegation in OpenBao is not base64; run keygen.sh"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh when the chain cannot be read"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "EH4sIAAAAAAA/+$service/AbC_d-e=="
done
touch "$STUB_STATE/cast-fails"
run_script onboarding-request.sh
check "still exits zero" succeeded
check "still prints the addresses" said "$WALLET0"
check "and the rest of the request" said "scripts/host/store-hilt-proof.sh -"
check "says the wallets could not be checked, without telling to fund the marked" \
  said "The wallets could not be checked"
check "and does not point at marks that are not there" not_said "Fund the wallets marked"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh when every wallet holds enough"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "proof-of-$service"
done
chain_wallet "$WALLET0" true 12 5
chain_wallet "$WALLET1" true 13 5
run_script onboarding-request.sh
check "exits zero" succeeded
check "the report says there is nothing to fund" said "nothing to fund"
check "and it does not tell the operator to fund anything" not_said "Fund the wallets marked"
check "nor say the wallets could not be checked" not_said "could not be checked"
show_output_on_failure "$before"

before=$failures
new_case "onboarding-request.sh when one wallet cannot be read and another needs funds"
for service in piri-0 piri-1; do
  bao_field "$service" did "did:key:z6Mk$service"
  bao_field "$service" sprue_proof "proof-of-$service"
done
chain_wallet "$WALLET0" true 12 0.5
# No chain files for WALLET1: its reads fail.
run_script onboarding-request.sh
check "tells the operator to fund what is marked" said "Fund the wallets marked"
check "and that some could not be read" said "Some wallets could not be read"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
