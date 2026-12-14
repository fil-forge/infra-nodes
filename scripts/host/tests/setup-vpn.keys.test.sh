#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: where the pre-shared keys come from.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.keys.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Keys --------------------------------------------------------------------

new_case "keys from OpenBao"
set_input VPN_PSK_SOURCE openbao
set_input VPN_TUNNEL1_PSK_FILE
set_input VPN_TUNNEL2_PSK_FILE
mkdir -p "$ROOT/etc/fil-one"
echo test-host-token >"$ROOT/etc/fil-one/bao-token"
printf '%s' "$PSK1_VALUE" >"$STATE/bao-vpn-tunnel1_psk"
printf '%s' "$PSK2_VALUE" >"$STATE/bao-vpn-tunnel2_psk"
run_vpn
check "succeeds" succeeded
check "reads tunnel 1's key from filone/vpn" called '^docker exec .* bao kv get -mount=filone -field=tunnel1_psk vpn$'
check "writes tunnel 1's key, base64-encoded" \
  in_file "$SECRETS" "secret = 0s$(printf '%s' "$PSK1_VALUE" | base64)"
check "writes tunnel 2's key, base64-encoded" \
  in_file "$SECRETS" "secret = 0s$(printf '%s' "$PSK2_VALUE" | base64)"
check "never shows a key" key_never_shown

new_case "a key missing from OpenBao"
set_input VPN_PSK_SOURCE openbao
mkdir -p "$ROOT/etc/fil-one"
echo test-host-token >"$ROOT/etc/fil-one/bao-token"
printf '%s' "$PSK1_VALUE" >"$STATE/bao-vpn-tunnel1_psk"
run_vpn
check "exits non-zero" failed
check "names the path" said "filone/vpn#tunnel2_psk"
check "changes nothing" not_called "$CHANGES"
check "never shows a key" key_never_shown

new_case "a re-run from the installed keys"
run_vpn
check "provisions" succeeded
set_input VPN_PSK_SOURCE
set_input VPN_TUNNEL1_PSK_FILE
set_input VPN_TUNNEL2_PSK_FILE
rm "$CASE/keys/psk1" "$CASE/keys/psk2"
: >"$STATE/calls"
before="$(root_files)"
run_vpn
check "succeeds" succeeded
check "changes nothing" not_called "$CHANGES"
check "leaves every file as it was" test "$(root_files)" = "$before"
check "never shows a key" key_never_shown
set_input VPN_TUNNEL_MTU 1400
run_vpn
check "applies a change that is not a key" succeeded
check "keeps the keys" in_file "$SECRETS" "secret = 0s$(printf '%s' "$PSK2_VALUE" | base64)"
check "sets the new MTU" test "$(cat "$STATE/links/filone-tun1/mtu")" = 1400

current="installed keys after a tunnel address change"
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "names the check 'pre-shared keys'" said "check 'pre-shared keys' failed"
check "says the key belongs to the old address" said "$TUNNEL2"
check "changes nothing" not_called "$CHANGES"
check "never shows a key" key_never_shown

new_case "key files with no key source"
set_input VPN_PSK_SOURCE
expect_input_failure inputs "VPN_PSK_SOURCE=files"

new_case "health with pings off"
set_input VPN_HEALTH_PING false
run_vpn
check "provisions" succeeded
touch "$STATE/sa-up-2"
run_vpn health
check "moves the route on SA state alone" route_is 2
check "sends no ping" not_called '^ping '

finish
