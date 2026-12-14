#!/usr/bin/env bash
# Report the state of this machine's OpenBao on the node's peer link to Alloy's
# textfile collector, as openbao_peer.prom:
#
#   openbao_peer_tls_not_after_timestamp_seconds  when this machine's own peer
#                                                 certificate expires, Unix time
#   openbao_peer_pin_match{peer}                  1 when the peer's API port
#                                                 serves the certificate
#                                                 committed for it, else 0
#   openbao_raft_voters                           the voters in the Raft
#                                                 configuration, as this
#                                                 machine's OpenBao sees it
#
# peer is the other machine's letter. A peer with no committed certificate, or
# one that does not answer within ten seconds, counts as 0: either way a join
# or a redirect to it would fail. The voters come from
# sys/storage/raft/configuration, read with the host token. The node's machine
# that runs the apps is its only voter, so any count but 1 is wrong.
#
# A machine that is not on the peer link gets no file. When OpenBao cannot be
# read, the voter count is left out, the rest is written, and the run fails.
#
# Runs from filone-openbao-peer.timer every five minutes. Run it by hand, as
# root, to report now. It changes nothing but its own file.
#
# Usage:
#   scripts/host/report-openbao-peer.sh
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

PROM="$FILONE_METRICS_DIR/openbao_peer.prom"
if ! openbao_peer_link; then
  rm -f "$PROM"
  exit 0
fi

tmp=""
trap '[ -z "$tmp" ] || rm -f "$tmp"' EXIT

own_cert="$(openbao_tls_dir)/openbao.crt"
not_after=""
if [ -f "$own_cert" ]; then
  not_after="$(openssl x509 -in "$own_cert" -noout -enddate | sed 's/^notAfter=//')" ||
    die "could not read $own_cert"
  # openssl prints "Jun  3 00:00:00 2027 GMT". jq reads month names in the
  # locale's language, so pin it to C.
  not_after="$(LC_ALL=C jq -nr --arg d "$not_after" '$d | strptime("%b %d %H:%M:%S %Y GMT") | mktime')" ||
    die "could not read the expiry of $own_cert"
else
  echo "no $own_cert; its expiry is left out until openbao-peer-cert.sh init writes it" >&2
fi

# Whether the peer's API port serves the committed certificate. Without
# -verify_return_error the handshake completes either way, and s_client names
# the verification result in a line of its own.
pin_match() { # pin_match <letter> <address>
  local pin="$FILONE_NODE_DIR/machines/$1/openbao.crt" answer
  [ -f "$pin" ] || return 1
  # s_client's own exit status is not read: it can fail after a handshake that
  # verified, as when the peer closes first.
  answer="$(timeout 10 openssl s_client -connect "$2:$FILONE_OPENBAO_API_PORT" \
    -CAfile "$pin" -verify_ip "$2" </dev/null 2>/dev/null)" || true
  grep -qx '[[:space:]]*Verify return code: 0 (ok)' <<<"$answer"
}

pins=""
while read -r letter address; do
  [ -n "$letter" ] || continue
  match=0
  pin_match "$letter" "$address" && match=1
  pins+="openbao_peer_pin_match{peer=\"$letter\"} $match"$'\n'
done <<<"$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")"

voters=""
status=0
if configuration="$(bao read -format=json sys/storage/raft/configuration </dev/null)"; then
  voters="$(jq -r '[.data.config.servers[] | select(.voter)] | length' <<<"$configuration")" ||
    voters=""
fi
if [ -z "$voters" ]; then
  echo "could not read OpenBao's Raft configuration; openbao_raft_voters is left out" >&2
  status=1
fi

# Written aside and moved, so a scrape never reads half a file.
tmp="$(mktemp "$FILONE_METRICS_DIR/.openbao-peer.XXXXXX")"
{
  if [ -n "$not_after" ]; then
    echo "# HELP openbao_peer_tls_not_after_timestamp_seconds Unix time this machine's OpenBao peer certificate expires."
    echo "# TYPE openbao_peer_tls_not_after_timestamp_seconds gauge"
    echo "openbao_peer_tls_not_after_timestamp_seconds $not_after"
  fi
  if [ -n "$pins" ]; then
    echo "# HELP openbao_peer_pin_match Whether the peer's OpenBao API serves the certificate committed for it."
    echo "# TYPE openbao_peer_pin_match gauge"
    printf '%s' "$pins"
  fi
  if [ -n "$voters" ]; then
    echo "# HELP openbao_raft_voters Voters in the Raft configuration this machine's OpenBao holds."
    echo "# TYPE openbao_raft_voters gauge"
    echo "openbao_raft_voters $voters"
  fi
} >"$tmp"
chmod 0644 "$tmp"
mv "$tmp" "$PROM"
tmp=""
exit "$status"
