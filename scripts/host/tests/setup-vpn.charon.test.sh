#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: behind NAT, and what charon loads.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.charon.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- NAT and charon ----------------------------------------------------------

new_case "behind NAT"
set_input VPN_BEHIND_NAT true
echo 10.0.5.20/24 >"$STATE/eth0-address"
run_vpn
check "succeeds" succeeded
check "uses the NAT-traversal MTU" test "$(cat "$STATE/links/filone-tun1/mtu")" = 1438
check "clamps the MSS to match" in_file /run/fil-one/vpn-nftables.conf "maxseg size set 1398"
check "leaves the local address to strongSwan" not_in_file "$SWAN" local_addrs
check "still identifies as the public address" in_file "$SWAN" "id = $PUBLIC"

new_case "charon without the GCM plugin"
printf 'prf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n' >"$STATE/algs"
run_vpn
check "exits non-zero" failed
check "names the missing package" said "libstrongswan-standard-plugins"

new_case "charon without the GCM plugin after a change"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
cp "$STATE/algs" "$STATE/algs.good"
printf 'prf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n' >"$STATE/algs"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "restarted strongSwan" called '^systemctl restart strongswan.service$'
check "keeps the restart marker" test -e "$ROOT/run/fil-one/vpn-restart-pending"
mv "$STATE/algs.good" "$STATE/algs"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and restarts strongSwan, though no file changes" called '^systemctl restart strongswan.service$'
check "and clears the marker" test ! -e "$ROOT/run/fil-one/vpn-restart-pending"

new_case "charon loads only one tunnel"
echo tunnel2 >"$STATE/conns"
run_vpn
check "exits non-zero" failed
check "says charon did not load both" said "did not load both tunnels"
check "keeps the restart marker" test -e "$ROOT/run/fil-one/vpn-restart-pending"
check "enables neither unit" not_called '^systemctl enable --now'
printf 'tunnel1\ntunnel2\n' >"$STATE/conns"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and restarts strongSwan" called '^systemctl restart strongswan.service$'

finish
