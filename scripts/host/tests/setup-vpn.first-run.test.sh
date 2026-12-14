#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: a first run, a second, and failover.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.first-run.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- A first run, then a second ----------------------------------------------

new_case "first run"
run_vpn
check "succeeds" succeeded
check "renders tunnel 1 to its outside address" in_file "$SWAN" "remote_addrs = $TUNNEL1"
check "renders tunnel 2 to its outside address" in_file "$SWAN" "remote_addrs = $TUNNEL2"
check "renders exactly two connections" test "$(grep -c '^  tunnel[12] {' "$ROOT$SWAN")" -eq 2
check "binds tunnel 1 to if_id 1" in_file "$SWAN" "if_id_out = 1"
check "binds tunnel 2 to if_id 2" in_file "$SWAN" "if_id_out = 2"
check "pins the IKE proposal" in_file "$SWAN" "proposals = aes256gcm16-prfsha384-ecp384-ecp521"
check "pins the ESP proposal" in_file "$SWAN" "esp_proposals = aes256gcm16-ecp384-ecp521"
check "speaks IKEv2 only" test "$(grep -c 'version = 2' "$ROOT$SWAN")" -eq 2
check "identifies as the public address" in_file "$SWAN" "id = $PUBLIC"
check "pins the local address on the host" in_file "$SWAN" "local_addrs = $PUBLIC"
check "keeps the keys out of the connections file" not_in_file "$SWAN" secret
check "writes tunnel 1's key, base64-encoded" \
  in_file "$SECRETS" "secret = 0s$(printf '%s' "$PSK1_VALUE" | base64)"
check "writes tunnel 2's key, base64-encoded" \
  in_file "$SECRETS" "secret = 0s$(printf '%s' "$PSK2_VALUE" | base64)"
check "writes the keys at 0600 beside their place" called "^install -m 0600 -o root -g root [^ ]+ $SECRETS\.new$"
check "renames the keys into place" called "^mv -f $SECRETS\.new $SECRETS$"
check "writes vpn.conf at 0600 beside its place" \
  called '^install -m 0600 -o root -g root [^ ]+ /etc/fil-one/vpn\.conf\.new$'
check "renames vpn.conf into place" called '^mv -f /etc/fil-one/vpn\.conf\.new /etc/fil-one/vpn\.conf$'
check "leaves no new copy" test -z "$(find "$ROOT" -name '*.new')"
check "turns off charon's own routes" in_file /etc/strongswan.d/zz-filone-vpn.conf "install_routes = no"
check "creates tunnel 1's xfrm interface" called '^ip link add filone-tun1 type xfrm dev eth0 if_id 1$'
check "creates tunnel 2's xfrm interface" called '^ip link add filone-tun2 type xfrm dev eth0 if_id 2$'
check "sets the tunnel MTU" test "$(cat "$STATE/links/filone-tun1/mtu")" = 1446
check "puts the inside address on tunnel 1" grep -qx "$INSIDE1_LOCAL" "$STATE/links/filone-tun1/addrs"
check "puts the /32 on the dummy interface" grep -qx "$SITE/32" "$STATE/links/filone-site/addrs"
check "sets loose rp_filter on both tunnels" \
  test "$(cat "$STATE/sysctl/net.ipv4.conf.filone-tun1.rp_filter")$(cat "$STATE/sysctl/net.ipv4.conf.filone-tun2.rp_filter")" = 22
check "routes the VPC into tunnel 1 from the /32" route_is 1
check "routes nothing else into a tunnel" test "$(grep -c 'dev filone-tun' "$STATE/routes")" -eq 1
check "keeps an unreachable fallback route" grep -qx "unreachable $VPC metric 4294967295" "$STATE/routes"
check "source-NATs VPC traffic to the /32" in_file "$NFT" "ip daddr $VPC ip saddr != $SITE snat to $SITE"
check "NATs before Docker's masquerade" in_file "$NFT" "priority srcnat - 10"
check "admits the filone network's containers" in_file "$NFT" "elements = { $CONTAINERS }"
check "clamps the MSS of SYNs into the tunnels" \
  chain_has forward "oifname $TUNNELS tcp flags syn / syn,rst tcp option maxseg size > 1406 tcp option maxseg size set 1406"
check "clamps the MSS of SYNs out of the tunnels" \
  chain_has forward "iifname $TUNNELS tcp flags syn / syn,rst tcp option maxseg size > 1406 tcp option maxseg size set 1406"
check "drops new connections from the tunnels to the host" chain_has input "iifname $TUNNELS drop"
check "admits replies from the tunnels to the host" chain_has input "iifname $TUNNELS ct state established,related accept"
check "loads the nftables table" called "^nft -f $NFT$"
check "admits IKE from tunnel 1" called "^ufw allow proto udp from $TUNNEL1 to any port 500,4500 comment"
check "admits ESP from tunnel 2" called "^ufw allow proto esp from $TUNNEL2 to any comment"
check "adds exactly four UFW rules" test "$(grep -c '^ufw-change allow' "$STATE/calls")" -eq 4
check "adds no UFW rule for any other address" ufw_rules_only_for_tunnels
check "starts strongSwan" called '^systemctl restart strongswan.service$'
check "checks charon's algorithms" called '^swanctl --list-algs$'
check "enables the boot unit" called '^systemctl enable --now filone-vpn.service$'
check "enables the health timer" called '^systemctl enable --now filone-vpn-health.timer$'
check "installs the units" test -f "$ROOT/etc/systemd/system/filone-vpn-health.timer"
check "takes the deploy lock" called '^flock -w 3600 9$'
check "takes the VPN lock" called '^flock -w 60 8$'
check "installs no package" not_called 'apt-get'
check "checks both tunnels loaded" called '^swanctl --list-conns$'
check "clears the restart marker" test ! -e "$ROOT/run/fil-one/vpn-restart-pending"
check "never shows a key" key_never_shown
check "leaves no temporary file" tmp_empty

check "puts tunnel 1's inside /30 on its interface" grep -qx "$INSIDE1_LOCAL" "$STATE/links/filone-tun1/addrs"
check "puts tunnel 2's inside /30 on its interface" grep -qx "$INSIDE2_LOCAL" "$STATE/links/filone-tun2/addrs"

current="second run"
: >"$STATE/calls"
before="$(root_files)"
run_vpn
check "succeeds" succeeded
check "changes nothing" not_called "$CHANGES"
check "leaves every file as it was" test "$(root_files)" = "$before"
check "never shows a key" key_never_shown

current="status"
touch "$STATE/sa-up-1" "$STATE/sa-up-2" "$STATE/ping-filone-tun1" "$STATE/ping-filone-tun2"
run_vpn status
check "succeeds" succeeded
check "says tunnel 1 carries the route" printed "established, inside address answers, carries the route"
check "pairs tunnel 1's inside addresses with its outside address" \
  printed "tunnel 1  outside $TUNNEL1  inside $INSIDE1_LOCAL to $INSIDE1_REMOTE"
check "pairs tunnel 2's inside addresses with its outside address" \
  printed "tunnel 2  outside $TUNNEL2  inside $INSIDE2_LOCAL to $INSIDE2_REMOTE"
check "never shows a key" key_never_shown

# --- Failover ----------------------------------------------------------------

current="health with both tunnels up"
: >"$STATE/calls"
run_vpn health
check "succeeds" succeeded
check "leaves the route alone" not_called '^ip route replace'
check "keeps tunnel 1" route_is 1

current="health with the fallback route gone"
grep -v '^unreachable ' "$STATE/routes" >"$STATE/routes.new"
mv "$STATE/routes.new" "$STATE/routes"
run_vpn health
check "succeeds" succeeded
check "restores the fallback route" fallback_present
check "says so" printed "fallback route"
check "keeps tunnel 1" route_is 1

current="health with tunnel 1 down"
rm "$STATE/sa-up-1"
run_vpn health
check "succeeds" succeeded
check "moves the route to tunnel 2" route_is 2
check "says so" printed "moved the database route to tunnel 2"

current="health with tunnel 2 answering no pings"
touch "$STATE/sa-up-1"
rm "$STATE/ping-filone-tun2"
run_vpn health
check "succeeds" succeeded
check "moves the route back to tunnel 1" route_is 1

current="health with both tunnels down"
rm "$STATE/sa-up-1" "$STATE/sa-up-2"
: >"$STATE/calls"
run_vpn health
check "exits non-zero" failed
check "says both are down" said "both tunnels are down"
check "leaves the route where it was" route_is 1
check "changes no route" not_called '^ip route replace'

current="status with both tunnels down"
run_vpn status
check "exits non-zero" failed
check "says the route's tunnel is down" printed "the tunnel carrying the route is down"

current="health while a run holds the VPN lock"
touch "$STATE/sa-up-2" "$STATE/ping-filone-tun2" "$STATE/flock-busy-8"
rm -f "$STATE/sa-up-1"
: >"$STATE/calls"
run_vpn health
check "succeeds" succeeded
check "waits for nothing" called '^flock -n 8$'
check "says it skipped" printed "skipping this check"
check "probes no tunnel" not_called '^(swanctl|ping) '
check "leaves the route in tunnel 1" route_is 1
rm "$STATE/flock-busy-8"

current="up after a reboot"
rm -r "$STATE/links" "$STATE/nft-loaded"
mkdir -p "$STATE/links"
: >"$STATE/routes"
rm -rf "${ROOT:?}/run"
run_vpn up
check "succeeds" succeeded
check "recreates tunnel 2's interface" called '^ip link add filone-tun2 type xfrm dev eth0 if_id 2$'
check "reloads the nftables table" called '^nft -f /run/fil-one/vpn-nftables.conf$'
check "routes the VPC into tunnel 1" route_is 1

current="up after a reboot, as systemd runs it"
rm -r "$STATE/links" "$STATE/nft-loaded"
mkdir -p "$STATE/links"
: >"$STATE/routes"
rm -rf "${ROOT:?}/run"
NO_TMPDIR=1 run_vpn up
check "succeeds" succeeded
check "reloads the nftables table" called '^nft -f /run/fil-one/vpn-nftables.conf$'
check "routes the VPC into tunnel 1" route_is 1
check "writes the ruleset" test -f "$ROOT/run/fil-one/vpn-nftables.conf"
check "leaves no temporary file" test -z "$(ls -A "$ROOT/run/fil-one/secrets")"

new_case "another VPC CIDR, with the override"
set_input VPN_VPC_CIDR "$OTHER_VPC"
set_input VPN_VPC_CIDR_OVERRIDE true
run_vpn
check "succeeds" succeeded
check "routes that CIDR into tunnel 1" grep -qx "$OTHER_VPC dev filone-tun1 scope link src $SITE" "$STATE/routes"

finish
