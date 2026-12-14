#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: refusing missing and wrong inputs.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.inputs.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Refuses missing and wrong inputs ----------------------------------------

for name in VPN_SITE_PUBLIC_ADDRESS VPN_SITE_PRIVATE_ADDRESS \
  VPN_TUNNEL1_OUTSIDE_ADDRESS VPN_TUNNEL2_OUTSIDE_ADDRESS VPN_TUNNEL1_INSIDE_LOCAL \
  VPN_TUNNEL2_INSIDE_REMOTE VPN_BEHIND_NAT VPN_PSK_SOURCE; do
  new_case "missing $name"
  set_input "$name"
  expect_input_failure inputs "$name"
done

new_case "missing tunnel 2's key file"
set_input VPN_TUNNEL2_PSK_FILE
expect_input_failure "pre-shared keys" VPN_TUNNEL2_PSK_FILE

new_case "unreadable key file"
set_input VPN_TUNNEL1_PSK_FILE "$CASE/keys/absent"
expect_input_failure "pre-shared keys" "cannot read $CASE/keys/absent"

new_case "a key with a space in it"
printf 'test key with spaces\n' >"$CASE/keys/psk1"
expect_input_failure "pre-shared keys" "tunnel 1's key holds whitespace"
check "does not print the key" never_output "test key with spaces"

new_case "the same key on both tunnels"
cp "$CASE/keys/psk1" "$CASE/keys/psk2"
expect_input_failure "pre-shared keys" "the two tunnels have the same key"

new_case "an outside address that is not an address"
set_input VPN_TUNNEL1_OUTSIDE_ADDRESS 198.51.100.300
expect_input_failure inputs "not an IPv4 address"

new_case "an outside address with a leading zero"
# nft and strongSwan would read 010 as octal 8.
set_input VPN_TUNNEL1_OUTSIDE_ADDRESS 198.51.100.010
expect_input_failure inputs "not an IPv4 address"

new_case "an inside local address with a prefix other than /30"
set_input VPN_TUNNEL1_INSIDE_LOCAL 169.254.200.2/0
expect_input_failure inputs "VPN_TUNNEL1_INSIDE_LOCAL is '169.254.200.2/0', not an IPv4 address with the prefix /30"

new_case "a VPC CIDR with host bits"
set_input VPN_VPC_CIDR 10.20.192.1/18
expect_input_failure inputs "host bits"

new_case "a VPC CIDR other than central's"
set_input VPN_VPC_CIDR "$OTHER_VPC"
expect_input_failure inputs "VPN_VPC_CIDR_OVERRIDE"

new_case "the site address inside the VPC"
set_input VPN_SITE_PRIVATE_ADDRESS 10.20.192.7
expect_input_failure inputs "is inside VPN_VPC_CIDR"

new_case "an inside remote outside its /30"
set_input VPN_TUNNEL2_INSIDE_REMOTE 169.254.200.9
expect_input_failure inputs "is not another address in VPN_TUNNEL2_INSIDE_LOCAL"

new_case "both tunnels in one inside /30"
set_input VPN_TUNNEL2_INSIDE_LOCAL 169.254.200.1/30
set_input VPN_TUNNEL2_INSIDE_REMOTE 169.254.200.2
expect_input_failure inputs "VPN_TUNNEL1_INSIDE_LOCAL $INSIDE1_LOCAL and VPN_TUNNEL2_INSIDE_LOCAL 169.254.200.1/30 overlap"

new_case "VPN_BEHIND_NAT neither true nor false"
set_input VPN_BEHIND_NAT maybe
expect_input_failure inputs "must be true or false"

new_case "public address not on the host and not behind NAT"
echo 203.0.113.5/24 >"$STATE/eth0-address"
expect_input_failure "public address" "is not on this host"

new_case "something else routes the VPC"
echo "$VPC via 192.0.2.1 dev eth0" >"$STATE/routes"
expect_input_failure routes "something else routes $VPC"

new_case "something else routes part of the VPC"
echo "10.20.200.0/24 via 192.0.2.1 dev eth0" >"$STATE/routes"
expect_input_failure routes "something else routes $VPC: 10.20.200.0/24"

new_case "an unreachable route of someone else's inside the VPC"
echo "unreachable 10.20.200.0/24 metric 100" >"$STATE/routes"
expect_input_failure routes "something else routes $VPC: unreachable 10.20.200.0/24 metric 100"

new_case "a host network that holds a tunnel's inside /30"
# The /30 lies inside eth0's /24, whose own address lies outside the /30.
set_input VPN_TUNNEL1_INSIDE_LOCAL 192.0.2.2/30
set_input VPN_TUNNEL1_INSIDE_REMOTE 192.0.2.1
expect_input_failure "host addresses" "$PUBLIC/24 on eth0 overlaps the tunnel inside network 192.0.2.2/30"

new_case "a host address inside a tunnel's inside /30"
mkdir "$STATE/links/eth1"
echo 169.254.200.5/32 >"$STATE/links/eth1/addrs"
expect_input_failure "host addresses" "169.254.200.5/32 on eth1 overlaps the tunnel inside network $INSIDE2_LOCAL"

new_case "no strongSwan"
touch "$STATE/no-strongswan"
expect_input_failure strongswan "libstrongswan-standard-plugins"

new_case "UFW denies outgoing"
printf 'Status: active\nDefault: deny (incoming), deny (outgoing), deny (routed)\n' >"$STATE/ufw-status"
expect_input_failure ufw "outgoing"

new_case "a Docker network that contains the VPC"
# Its base address lies outside the VPC, but the VPC lies inside it.
echo "10.20.0.0/16 " >"$STATE/docker-network-filone"
expect_input_failure "docker networks" "uses 10.20.0.0/16, which overlaps $VPC"

new_case "a Docker network inside the VPC"
echo "10.20.200.0/24 " >"$STATE/docker-network-filone"
expect_input_failure "docker networks" "uses 10.20.200.0/24, which overlaps $VPC"

new_case "a Docker network that holds a tunnel's inside /30"
# Its base address lies outside the /30, but the /30 lies inside it.
set_input VPN_TUNNEL2_INSIDE_LOCAL 172.18.5.2/30
set_input VPN_TUNNEL2_INSIDE_REMOTE 172.18.5.1
echo "172.18.0.0/16 " >"$STATE/docker-network-filone"
expect_input_failure "docker networks" "uses 172.18.0.0/16, which overlaps the tunnel inside network 172.18.5.2/30"

new_case "a Docker network inside a tunnel's inside /30"
echo "169.254.200.0/31 " >"$STATE/docker-network-filone"
expect_input_failure "docker networks" "uses 169.254.200.0/31, which overlaps the tunnel inside network $INSIDE1_LOCAL"

new_case "an unlisted Docker network that holds a tunnel's inside /30"
# Its base address lies outside the /30, but the /30 lies inside it.
echo "169.254.192.0/18 " >"$STATE/docker-network-bridge"
expect_input_failure "docker networks" "network 'bridge' uses 169.254.192.0/18, which overlaps the tunnel inside network $INSIDE1_LOCAL"

new_case "an unlisted Docker network inside a tunnel's inside /30"
echo "fd00:1::/64 169.254.200.4/31 " >"$STATE/docker-network-bridge"
expect_input_failure "docker networks" "network 'bridge' uses 169.254.200.4/31, which overlaps the tunnel inside network $INSIDE2_LOCAL"

new_case "no filone Docker network"
rm "$STATE/docker-network-filone"
expect_input_failure "docker networks" "no Docker network 'filone'"

new_case "not root"
echo 1000 >"$STATE/uid"
run_vpn
check "exits non-zero" failed
check "changes nothing" changed_nothing

finish
