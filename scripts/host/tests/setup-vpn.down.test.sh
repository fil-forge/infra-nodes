#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: taking the tunnels down.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.down.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- down --------------------------------------------------------------------

new_case "down, not root"
echo 1000 >"$STATE/uid"
run_vpn down
check "exits non-zero" failed
check "changes nothing" changed_nothing

new_case "down"
run_vpn
check "provisions" succeeded
echo "proto tcp from 192.0.2.99 to any port 22" >>"$STATE/ufw-rules"
# A copy a run that stopped while writing left beside the keys.
cp "$ROOT$SECRETS" "$ROOT$SECRETS.new"
: >"$STATE/calls"
run_vpn down
check "succeeds" succeeded
check "takes the deploy lock" called '^flock -w 3600 9$'
check "takes the VPN lock" called '^flock -w 60 8$'
check "disables the health timer" test ! -e "$STATE/enabled-filone-vpn-health.timer"
check "stops the health timer" test ! -e "$STATE/active-filone-vpn-health.timer"
check "disables the boot unit" test ! -e "$STATE/enabled-filone-vpn.service"
check "stops strongSwan" test ! -e "$STATE/active-strongswan.service"
check "disables strongSwan" test ! -e "$STATE/enabled-strongswan.service"
check "deletes the nftables table" called '^nft delete table ip filone_vpn$'
check "removes tunnel 1's interface" test ! -d "$STATE/links/filone-tun1"
check "removes tunnel 2's interface" test ! -d "$STATE/links/filone-tun2"
check "removes the dummy interface" test ! -d "$STATE/links/filone-site"
check "removes the tunnel route" test -z "$(grep "^$VPC dev " "$STATE/routes")"
check "removes the fallback route" test -z "$(grep '^unreachable ' "$STATE/routes")"
check "removes tunnel 1's IKE rule" called "^ufw-change delete proto udp from $TUNNEL1 to any port 500,4500$"
check "removes tunnel 2's ESP rule" called "^ufw-change delete proto esp from $TUNNEL2 to any$"
check "removes no other rule" grep -qxF "proto tcp from 192.0.2.99 to any port 22" "$STATE/ufw-rules"
check "removes the connections" test ! -e "$ROOT$SWAN"
check "removes the keys" test ! -e "$ROOT$SECRETS"
check "removes the copy beside the keys" test ! -e "$ROOT$SECRETS.new"
check "removes charon's file" test ! -e "$ROOT/etc/strongswan.d/zz-filone-vpn.conf"
check "removes vpn.conf" test ! -e "$ROOT/etc/fil-one/vpn.conf"
check "removes the ruleset" test ! -e "$ROOT$NFT"
check "never shows a key" key_never_shown
: >"$STATE/calls"
run_vpn down
check "a second down succeeds" succeeded
check "and changes nothing" not_called "$CHANGES|^nft delete|^ip (link|route) del|^rm "
run_vpn status
check "status then fails" failed
check "and says there is no VPN" said "no /etc/fil-one/vpn.conf"

new_case "down after vpn.conf is gone"
run_vpn
check "provisions" succeeded
rm "$ROOT/etc/fil-one/vpn.conf"
: >"$STATE/calls"
run_vpn down
check "succeeds" succeeded
check "finds the tunnel rules from UFW's comments" \
  called "^ufw-change delete proto udp from $TUNNEL2 to any port 500,4500$"
check "removes the fallback route" test -z "$(grep '^unreachable ' "$STATE/routes")"

new_case "down after a pending restart"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
touch "$STATE/restart-fails"
run_vpn
check "a changed run fails" failed
rm "$STATE/restart-fails"
run_vpn down
check "down succeeds" succeeded
check "and removes the marker" test ! -e "$ROOT/run/fil-one/vpn-restart-pending"

finish
