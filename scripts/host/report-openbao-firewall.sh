#!/usr/bin/env bash
# Report whether the nftables table in front of OpenBao's peer ports is the one
# git says it should be, to Alloy's textfile collector, as openbao_firewall.prom:
#
#   openbao_firewall_ok{check}                        1 while the check holds,
#                                                     else 0
#   openbao_firewall_checked_timestamp_seconds        Unix time of this run
#
# The checks are the ones `openbao-firewall.sh checks` makes against the table
# that script would load now: the table is loaded with its forward hook
# (table), the hook has its drop rule (drop_rule), the admitted peers are the
# other machines' addresses in git (peers), and the guarded ports are the ones
# the script would guard (ports). The table fails open, so any 0 means ports
# that should be closed to strangers may not be.
#
# A machine that is not on the peer link gets no file. A run that cannot make
# the checks, because git holds a peer address that is not an IPv4 address say,
# fails and leaves the last file in place; the timestamp is what shows it
# going stale.
#
# Runs from filone-openbao-firewall-report.timer every five minutes. Run it by
# hand, as root, to report now. It changes nothing but its own file.
#
# Usage:
#   scripts/host/report-openbao-firewall.sh
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  "") ;;
  -h|--help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "unknown option: $1" ;;
esac

filone_init

PROM="$FILONE_METRICS_DIR/openbao_firewall.prom"
if ! openbao_peer_link; then
  rm -f "$PROM"
  exit 0
fi

tmp=""
trap '[ -z "$tmp" ] || rm -f "$tmp"' EXIT

results="$("$FILONE_CHECKOUT/scripts/host/openbao-firewall.sh" checks)" ||
  die "openbao-firewall.sh could not make its checks; its output above says why"
# Every check, or none: a missing one would read as passing in a rule that
# looks only at the zeros.
for check in table drop_rule peers ports; do
  grep -qx "$check [01]" <<<"$results" ||
    die "openbao-firewall.sh checks did not print the $check check: $results"
done

# Written aside and moved, so a scrape never reads half a file.
tmp="$(mktemp "$FILONE_METRICS_DIR/.openbao-firewall.XXXXXX")"
{
  echo "# HELP openbao_firewall_ok Whether the OpenBao peer firewall table matches what git says it should be, per check."
  echo "# TYPE openbao_firewall_ok gauge"
  while read -r check value; do
    echo "openbao_firewall_ok{check=\"$check\"} $value"
  done <<<"$results"
  echo "# HELP openbao_firewall_checked_timestamp_seconds Unix time the OpenBao peer firewall was last checked."
  echo "# TYPE openbao_firewall_checked_timestamp_seconds gauge"
  echo "openbao_firewall_checked_timestamp_seconds $(date +%s)"
} >"$tmp"
chmod 0644 "$tmp"
mv "$tmp" "$PROM"
tmp=""
