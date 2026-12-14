#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: the locks and the strongSwan packages.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.locks-and-packages.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Locks -------------------------------------------------------------------

new_case "the deploy lock held by another deploy"
touch "$STATE/flock-busy-9"
run_vpn
check "exits non-zero" failed
check "says another deploy holds it" said "another deploy has held"
check "changes nothing" changed_nothing

new_case "the VPN lock held by a health check that does not finish"
touch "$STATE/flock-busy-8"
run_vpn
check "exits non-zero" failed
check "says so" said "vpn.lock"
check "changes nothing" changed_nothing

# --- Packages ----------------------------------------------------------------

new_case "strongSwan not installed"
echo nftables >"$STATE/packages"
run_vpn
check "succeeds" succeeded
check "installs the three strongSwan packages, without asking" \
  called '^DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends charon-systemd strongswan-swanctl libstrongswan-standard-plugins$'
check "refreshes the package lists first" called '^DEBIAN_FRONTEND=noninteractive apt-get update -q$'
check "never shows a key" key_never_shown
: >"$STATE/calls"
run_vpn
check "a second run succeeds" succeeded
check "and installs nothing" not_called 'apt-get'

new_case "apt-get fails"
: >"$STATE/packages"
touch "$STATE/apt-fails"
run_vpn
check "exits non-zero" failed
check "says so" said "could not install"
check "changes nothing else" not_called '^(install -m|ip (link|addr|route) (add|set|replace)|nft -f|ufw-change|systemctl (restart|enable))'

new_case "a bad input with strongSwan not installed"
: >"$STATE/packages"
set_input VPN_TUNNEL1_OUTSIDE_ADDRESS 198.51.100.300
expect_input_failure inputs "not an IPv4 address"

finish
