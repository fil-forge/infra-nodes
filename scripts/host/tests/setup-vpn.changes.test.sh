#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: changed inputs and drifted files.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.changes.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Changes -----------------------------------------------------------------

new_case "a new tunnel address"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
: >"$STATE/calls"
run_vpn
check "succeeds" succeeded
check "removes the old address's IKE rule" called "^ufw-change delete proto udp from $TUNNEL2 to any port 500,4500$"
check "removes the old address's ESP rule" called "^ufw-change delete proto esp from $TUNNEL2 to any$"
check "admits the new address" called "^ufw-change allow proto udp from $TUNNEL3 to any port 500,4500$"
check "keeps tunnel 1's rules" not_called "^ufw-change delete .* $TUNNEL1 "
check "renders the new address" in_file "$SWAN" "remote_addrs = $TUNNEL3"
check "restarts strongSwan" called '^systemctl restart strongswan.service$'
check "leaves the interfaces alone" not_called '^ip link (add|del)'

new_case "a new VPC CIDR"
run_vpn
check "provisions" succeeded
set_input VPN_VPC_CIDR "$OTHER_VPC"
set_input VPN_VPC_CIDR_OVERRIDE true
run_vpn
check "succeeds" succeeded
check "routes the new CIDR into tunnel 1" grep -qx "$OTHER_VPC dev filone-tun1 scope link src $SITE" "$STATE/routes"
check "keeps a fallback for the new CIDR" grep -qx "unreachable $OTHER_VPC metric 4294967295" "$STATE/routes"
check "removes the old CIDR's tunnel route" test -z "$(grep "^$VPC dev " "$STATE/routes")"
check "removes the old CIDR's fallback" test -z "$(grep "^unreachable $VPC " "$STATE/routes")"
check "keeps the default route" not_called '^ip route del default'

new_case "a key file whose mode drifted"
run_vpn
check "provisions" succeeded
echo "644 0 0" >"$STATE/meta$SECRETS"
: >"$STATE/calls"
run_vpn
check "succeeds" succeeded
check "reinstalls the keys at 0600 beside their place" called "^install -m 0600 -o root -g root [^ ]+ $SECRETS\.new$"
check "renames the keys into place" called "^mv -f $SECRETS\.new $SECRETS$"
check "leaves the file root-only" test "$(cat "$STATE/meta$SECRETS")" = "600 0 0"
check "does not restart strongSwan" not_called '^systemctl restart'
check "never shows a key" key_never_shown

new_case "a connections file whose owner drifted"
run_vpn
check "provisions" succeeded
echo "600 1000 0" >"$STATE/meta$SWAN"
: >"$STATE/calls"
run_vpn
check "succeeds" succeeded
check "reinstalls it as root's" test "$(cat "$STATE/meta$SWAN")" = "600 0 0"
check "does not restart strongSwan" not_called '^systemctl restart'

finish
