#!/usr/bin/env bash
# The host firewall in front of the ports only the node's other machines may
# reach: OpenBao's on every machine, Postgres's where machine.env publishes it,
# and Caddy's where machine.env says so.
#
#   openbao-firewall.sh           load the table that admits only the peers
#   openbao-firewall.sh status    say what the loaded table admits, and fail when it
#                                 is gone, has lost its drop rule, guards other
#                                 ports than git names, or admits other addresses
#                                 than the peers
#   openbao-firewall.sh loaded    succeed when the table is loaded with its drop rule
#
# Compose publishes OpenBao's API and Raft ports on the machine's public
# address, and UFW does not filter a port Docker publishes. So, as
# import-firewall.sh does for the import service, the rule is an nftables table
# of its own, filone_openbao, with one chain on the forward hook ahead of
# Docker's filter chains: it drops every packet of a connection Docker
# translated to either port, unless it comes from a peer. A drop there is final.
# The peers are the addresses in the other machines' machine.env files
# (openbao_peers in lib.sh), which are public; a node whose other machines are
# not on the link yet drops every connection.
#
# A machine whose machine.env sets POSTGRES_ADDRESS publishes Postgres on that
# address for the node's standby to replicate from, and the same rule covers
# its port, 5432. A peer is then admitted from its POSTGRES_ADDRESS too, since
# that is the address its replication connection comes from.
#
# A machine whose machine.env sets FIREWALL_ADMITS_PEERS_ONLY=true has the same
# rule cover its compose Caddy's ports, 80 and 443: staging's machine b, which
# clients reach only through machine a's host Caddy. Without the setting those
# ports stay open, as they must be on a machine clients connect to.
#
# The table is replaced whole, in one atomic load, and a run whose peers match
# the loaded table loads nothing. Docker and UFW never flush it.
#
# filone-openbao-firewall.service loads it at boot, before docker.service starts
# OpenBao again, and reconcile.sh on every pass, so a table flushed by hand or a
# peer added in git is loaded within five minutes. Neither needs the control
# volume, so this reads node.conf and the checkout itself rather than through
# filone_init.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

NODE_CONF=/etc/fil-one/node.conf
NFT_RULESET=/run/fil-one/openbao-nftables.conf
NFT_TABLE=filone_openbao

usage() { die "usage: $(basename "$0") [status|loaded]"; }

main() {
  [ "$(id -u)" -eq 0 ] || die "must run as root"
  case "${1:-apply}" in
    apply) load_peers && apply ;;
    status) load_peers && status ;;
    loaded) table_loaded ;;
    *) usage ;;
  esac
}

# The peers' addresses into PEERS, space-separated, the ports only they may
# reach into PORTS, and those ports' name for a message into GUARDED. Dies when
# this machine is not on the peer link, or a peer's address is not a plain IPv4
# address.
load_peers() {
  local node_dir letter address
  [ -r "$NODE_CONF" ] || die "$NODE_CONF is missing"
  # shellcheck disable=SC1090
  . "$NODE_CONF"
  : "${FILONE_NODE:?FILONE_NODE not set in $NODE_CONF}"
  : "${FILONE_CHECKOUT:?FILONE_CHECKOUT not set in $NODE_CONF}"
  node_dir="$FILONE_CHECKOUT/nodes/$FILONE_NODE"
  [ -n "${FILONE_MACHINE:-}" ] && [ -n "$(machine_setting "$node_dir" "$FILONE_MACHINE" OPENBAO_ADDRESS)" ] ||
    die "this machine is not on the OpenBao peer link: nodes/$FILONE_NODE has no
       machines/${FILONE_MACHINE:-<letter>}/machine.env with OPENBAO_ADDRESS"
  local postgres_address
  PEERS=""
  while read -r letter address; do
    [ -n "$letter" ] || continue
    is_ipv4 "$address" ||
      die "OPENBAO_ADDRESS in machines/$letter/machine.env is '$address', not an IPv4 address"
    PEERS="${PEERS:+$PEERS }$address"
    postgres_address="$(machine_setting "$node_dir" "$letter" POSTGRES_ADDRESS)"
    [ -n "$postgres_address" ] || continue
    is_ipv4 "$postgres_address" ||
      die "POSTGRES_ADDRESS in machines/$letter/machine.env is '$postgres_address', not an IPv4 address"
    [ "$postgres_address" = "$address" ] || PEERS="$PEERS $postgres_address"
  done <<<"$(openbao_peers "$node_dir" "$FILONE_MACHINE")"

  # Ascending, as nft lists a set.
  PORTS="$FILONE_OPENBAO_CLUSTER_PORT, $FILONE_OPENBAO_API_PORT"
  local guarded=("OpenBao's peer ports")
  if [ -n "$(machine_setting "$node_dir" "$FILONE_MACHINE" POSTGRES_ADDRESS)" ]; then
    PORTS="$FILONE_POSTGRES_PORT, $PORTS"
    guarded+=("Postgres's port $FILONE_POSTGRES_PORT")
  fi
  FIREWALL_ADMITS_PEERS_ONLY="$(machine_setting "$node_dir" "$FILONE_MACHINE" FIREWALL_ADMITS_PEERS_ONLY)"
  case "${FIREWALL_ADMITS_PEERS_ONLY:=false}" in
    true)
      PORTS="80, 443, $PORTS"
      guarded+=("Caddy's ports 80 and 443")
      ;;
    false) ;;
    *) die "FIREWALL_ADMITS_PEERS_ONLY in machines/$FILONE_MACHINE/machine.env is '$FIREWALL_ADMITS_PEERS_ONLY'; it must be true or false" ;;
  esac
  # "A", "A and B" or "A, B and C".
  GUARDED="${guarded[0]}"
  local i last=$((${#guarded[@]} - 1))
  for ((i = 1; i <= last; i++)); do
    if [ "$i" -eq "$last" ]; then GUARDED+=" and ${guarded[i]}"; else GUARDED+=", ${guarded[i]}"; fi
  done
}

nft_ruleset() {
  cat <<NFT
# Written by scripts/host/openbao-firewall.sh from the machines' machine.env.
# Replaced whole on every change.
table ip $NFT_TABLE
delete table ip $NFT_TABLE
table ip $NFT_TABLE {
  set peers {
    type ipv4_addr
NFT
  [ -z "$PEERS" ] || echo "    elements = { ${PEERS// /, } }"
  cat <<NFT
  }

  # Ahead of Docker's filter chains, so a drop here is final. Only connections
  # Docker translated to the guarded ports, matched in the direction the peer
  # opened them, so the answers are never dropped.
  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    ct direction original ct status dnat tcp dport { $PORTS } ip saddr != @peers drop
  }
}
NFT
}

# The table is loaded with its forward chain and the drop rule in it. A flushed
# table keeps its chain but has no rule, which leaves the ports open.
table_loaded() {
  local listing
  listing="$(nft list table ip "$NFT_TABLE" 2>/dev/null)" || return 1
  grep -q 'hook forward' <<<"$listing" &&
    grep -qF 'saddr != @peers drop' <<<"$listing"
}

# The loaded peer set's addresses, sorted, one per line; fails when the table
# or the set is not there. nft may wrap the elements over several lines.
loaded_peers() {
  local block elements=()
  block="$(nft list table ip "$NFT_TABLE" 2>/dev/null | tr '\n' ' ' |
    sed -n 's/.*[{[:space:]]set[[:space:]][[:space:]]*peers[[:space:]]*{\([^}]*\)}.*/\1/p')"
  [ -n "$block" ] || return 1
  block="$(sed -n 's/.*elements[[:space:]]*=[[:space:]]*{\(.*\)$/\1/p' <<<"$block")"
  # Split on commas and any blank, tabs included, which nft indents with.
  read -ra elements <<<"${block//,/ }"
  [ "${#elements[@]}" -eq 0 ] || printf '%s\n' "${elements[@]}" | sort
}

# Whether the loaded table guards the ports this machine's files name. A table
# loaded before a port was added, such as Postgres's, still has its drop rule
# and its peers, and leaves that port open.
ports_match() {
  local listing
  listing="$(nft list table ip "$NFT_TABLE" 2>/dev/null)" || return 1
  grep -qF "tcp dport { $PORTS } " <<<"$listing"
}

peers_match() {
  local loaded
  loaded="$(loaded_peers)" || return 1
  [ "$loaded" = "$(tr ' ' '\n' <<<"$PEERS" | sed '/^$/d' | sort)" ]
}

describe_peers() {
  if [ -z "$PEERS" ]; then
    echo "no peer on the link yet: $GUARDED are closed to every address"
  else
    echo "admitted to $GUARDED: $PEERS"
  fi
}

apply() {
  local changed=0
  install -d -m 0700 -o root -g root /run/fil-one
  if ! nft_ruleset | cmp -s - "$NFT_RULESET"; then
    nft_ruleset >"$NFT_RULESET.new"
    chmod 0600 "$NFT_RULESET.new"
    mv "$NFT_RULESET.new" "$NFT_RULESET"
    changed=1
  fi
  if [ "$changed" = 1 ] || ! table_loaded || ! ports_match || ! peers_match; then
    echo "  loading nftables table $NFT_TABLE"
    # The file on disk has to match the loaded table, or the next run would
    # find nothing changed and load nothing. Removing it makes that run load.
    if ! nft -f "$NFT_RULESET"; then
      rm -f "$NFT_RULESET"
      die "nft refused the ruleset; the table loaded before stays as it was"
    fi
  else
    echo "  nftables table $NFT_TABLE unchanged"
  fi
  echo "  $(describe_peers)"
}

status() {
  if ! table_loaded; then
    echo "nftables table $NFT_TABLE is missing or has lost its drop rule: $GUARDED admit every address."
    echo "Run $(basename "$0") as root to load it."
    return 1
  fi
  echo "nftables table $NFT_TABLE loaded"
  if ! ports_match; then
    echo "The loaded table does not guard $GUARDED, as the machines in git need. Run $(basename "$0") as root to load it again."
    return 1
  fi
  if ! peers_match; then
    echo "The loaded peer set differs from the machines in git. Run $(basename "$0") as root to load it again."
    return 1
  fi
  describe_peers
}

main "$@"
