#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: changes UFW, nft or strongSwan refuse.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.refused-changes.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Changes refused ---------------------------------------------------------

new_case "UFW fails to delete an old address's rule"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
touch "$STATE/ufw-delete-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says ufw refused the delete" said "ufw refused: delete allow proto udp from $TUNNEL2"
check "says why, in ufw's words" said "problem running iptables"
check "keeps the old address in vpn.conf for the next run" \
  in_file /etc/fil-one/vpn.conf "VPN_TUNNEL2_OUTSIDE_ADDRESS=$TUNNEL2"
check "leaves strongSwan's connections as they were" in_file "$SWAN" "remote_addrs = $TUNNEL2"
check "leaves strongSwan's keys as they were" in_file "$SECRETS" "id-2 = $TUNNEL2"
check "does not restart strongSwan" not_called '^systemctl restart'
check "never shows a key" key_never_shown
rm "$STATE/ufw-delete-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and removes the old address's IKE rule" called "^ufw-change delete proto udp from $TUNNEL2 to any port 500,4500$"
check "and its ESP rule" called "^ufw-change delete proto esp from $TUNNEL2 to any$"
check "then records the new address" in_file /etc/fil-one/vpn.conf "VPN_TUNNEL2_OUTSIDE_ADDRESS=$TUNNEL3"
check "and renders it for strongSwan" in_file "$SWAN" "remote_addrs = $TUNNEL3"
check "and restarts strongSwan" called '^systemctl restart strongswan.service$'

new_case "nft refuses a changed ruleset"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL_MTU 1400
touch "$STATE/nft-refuses"
run_vpn
check "exits non-zero" failed
check "says nft refused it" said "nft refused"
check "leaves no refused ruleset behind" test ! -e "$ROOT/run/fil-one/vpn-nftables.conf"
check "keeps the last applied vpn.conf for the next boot" in_file /etc/fil-one/vpn.conf "VPN_TUNNEL_MTU=1446"
rm "$STATE/nft-refuses"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and loads the ruleset" called "^nft -f $NFT$"
check "and records the new MTU" in_file /etc/fil-one/vpn.conf "VPN_TUNNEL_MTU=1400"

new_case "nft refuses the ruleset of a run with a new tunnel address"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
set_input VPN_TUNNEL_MTU 1400
touch "$STATE/nft-refuses"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "does not restart strongSwan" not_called '^systemctl restart'
rm "$STATE/nft-refuses"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and renders the new address" in_file "$SWAN" "remote_addrs = $TUNNEL3"
check "and restarts strongSwan" called '^systemctl restart strongswan.service$'

new_case "a second address change after a run that stopped"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
set_input VPN_TUNNEL_MTU 1400
touch "$STATE/nft-refuses"
run_vpn
check "the first change stops at nft" failed
check "after admitting its address" called "^ufw-change allow proto udp from $TUNNEL3 to any port 500,4500$"
rm "$STATE/nft-refuses"
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL4"
: >"$STATE/calls"
run_vpn
check "the corrected run succeeds" succeeded
check "removes the stopped run's IKE rule" called "^ufw-change delete proto udp from $TUNNEL3 to any port 500,4500$"
check "and its ESP rule" called "^ufw-change delete proto esp from $TUNNEL3 to any$"
check "leaves rules for the current addresses alone" \
  test -z "$(grep -vE " from ($TUNNEL1|$TUNNEL4) " "$STATE/ufw-rules")"
check "keeps the current addresses' rules" not_called "^ufw-change delete .* from ($TUNNEL1|$TUNNEL4) "

new_case "strongSwan fails to restart after a change"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
touch "$STATE/restart-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says strongSwan did not start" said "strongswan.service did not start"
check "enables neither unit" not_called '^systemctl enable --now'
rm "$STATE/restart-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and restarts strongSwan, though no file changes" called '^systemctl restart strongswan.service$'
: >"$STATE/calls"
run_vpn
check "a third run succeeds" succeeded
check "and restarts nothing" not_called '^systemctl restart'

finish
