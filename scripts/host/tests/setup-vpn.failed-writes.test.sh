#!/usr/bin/env bash
# Tests for scripts/host/setup-vpn.sh: writes and renames that fail.
# Run from any machine:
#
#   scripts/host/tests/setup-vpn.failed-writes.test.sh
#
# setup-vpn.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=setup-vpn.testlib.sh
. "$(dirname "$0")/setup-vpn.testlib.sh"

echo "setup-vpn.sh"

# --- Failed writes -----------------------------------------------------------

new_case "a failed write of vpn.conf"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL_MTU 1400
echo /etc/fil-one/vpn.conf >"$STATE/install-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says so" said "could not write /etc/fil-one/vpn.conf"
check "stops there" not_called '^systemctl enable'
check "does not say it provisioned" not_printed "VPN provisioned"

new_case "a failed write of vpn.conf after a tunnel address changed"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
echo /etc/fil-one/vpn.conf >"$STATE/install-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says so" said "could not write /etc/fil-one/vpn.conf"
check "leaves strongSwan's connections as they were" in_file "$SWAN" "remote_addrs = $TUNNEL2"
check "leaves vpn.conf as it was" in_file /etc/fil-one/vpn.conf "VPN_TUNNEL2_OUTSIDE_ADDRESS=$TUNNEL2"
check "leaves no new copy" test -z "$(find "$ROOT" -name '*.new')"
check "never shows a key" key_never_shown

new_case "a failed rename"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
echo "$SWAN" >"$STATE/mv-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says so" said "could not move $SWAN.new into place"
check "leaves the keys as they were" \
  in_file "$SECRETS" "id-2 = $TUNNEL2"
check "leaves no new copy" test -z "$(find "$ROOT" -name '*.new')"
check "never shows a key" key_never_shown
rm "$STATE/mv-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and renders the new address" in_file "$SWAN" "remote_addrs = $TUNNEL3"

new_case "a failed rename after an earlier one"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
echo "$SECRETS" >"$STATE/mv-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says so" said "could not move $SECRETS.new into place"
check "puts back the connections it renamed" in_file "$SWAN" "remote_addrs = $TUNNEL2"
check "leaves the keys as they were" in_file "$SECRETS" "id-2 = $TUNNEL2"
check "leaves no new or old copy" test -z "$(find "$ROOT" -name '*.new' -o -name '*.old')"
check "never shows a key" key_never_shown
rm "$STATE/mv-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and renders the new keys" in_file "$SECRETS" "id-2 = $TUNNEL3"

new_case "a failed rename on the first run"
echo /etc/fil-one/vpn.conf >"$STATE/mv-fails"
run_vpn
check "exits non-zero" failed
check "says so" said "could not move /etc/fil-one/vpn.conf.new into place"
check "removes the connections it created" test ! -e "$ROOT$SWAN"
check "removes the keys it created" test ! -e "$ROOT$SECRETS"
check "leaves no new or old copy" test -z "$(find "$ROOT" -name '*.new' -o -name '*.old')"
rm "$STATE/mv-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded

new_case "a copy left by a run that stopped while writing"
run_vpn
check "provisions" succeeded
cp "$ROOT$SECRETS" "$ROOT$SECRETS.new"
cp "$ROOT$SECRETS" "$ROOT$SECRETS.old"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "removes the copy" test ! -e "$ROOT$SECRETS.new"
check "says so" printed "removed $SECRETS.new"
check "removes the previous copy" test ! -e "$ROOT$SECRETS.old"
check "says so" printed "removed $SECRETS.old"
check "never shows a key" key_never_shown

new_case "a failed write of the keys file"
run_vpn
check "provisions" succeeded
set_input VPN_TUNNEL2_OUTSIDE_ADDRESS "$TUNNEL3"
echo "$SECRETS" >"$STATE/install-fails"
: >"$STATE/calls"
run_vpn
check "exits non-zero" failed
check "says so" said "could not write $SECRETS"
check "leaves strongSwan's connections as they were" in_file "$SWAN" "remote_addrs = $TUNNEL2"
check "leaves no new copy beside them" test ! -e "$ROOT$SWAN.new"
check "does not restart strongSwan" not_called '^systemctl restart'
check "does not say it provisioned" not_printed "VPN provisioned"
check "never shows a key" key_never_shown
rm "$STATE/install-fails"
: >"$STATE/calls"
run_vpn
check "a re-run succeeds" succeeded
check "and restarts strongSwan" called '^systemctl restart strongswan.service$'

finish
