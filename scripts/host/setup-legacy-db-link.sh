#!/usr/bin/env bash
# The node's link to the legacy account database, over Tailscale.
#
# The compatibility server reads that database at its own site. A subnet router
# there offers the database's one address to our tailnet, whose access rules let
# this node reach port 5432 on it and nothing else.
#
#   setup-legacy-db-link.sh            install Tailscale, load the firewall
#                                      table and join the tailnet
#   setup-legacy-db-link.sh firewall   load the firewall table alone; run at boot
#                                      by filone-legacy-db-link.service
#   setup-legacy-db-link.sh status     say whether the database can be reached,
#                                      and fail when it cannot
#   setup-legacy-db-link.sh down       leave the tailnet and undo all of it but
#                                      the installed package
#
# The first run prints a sign-in link, and waits until a tailnet admin approves
# it. The node joins under the tag tag:appliance, so its login does not expire
# and no key is ever stored for it. reconcile.sh loads the table again on every
# pass, and tailscaled does not start at boot when it cannot be loaded.
#
# Two inputs, from the environment, because this repository is public. Each is
# kept in /etc/fil-one/legacy-db-link.conf, and a later run that does not set
# one uses the value there:
#
#   LEGACY_DB_ADDRESS          the database's IPv4 address
#   LEGACY_DB_CLIENT_ADDRESS   the one container address that may use the link,
#                              compat-pgbouncer's; until it is set no container
#                              may, and setting it empty takes the client off
#
# Tailscale runs with its own firewall rules off, so it adds nothing to Docker's
# or UFW's chains, and with its DNS off. The nftables table filone_legacy_db is
# the node's own. It lets containers into the tunnel only from the client's
# address and only to the database's port, lets nothing in the tailnet open a
# connection to the node, and drops traffic for the database that would leave by
# any other interface: that connection has no TLS, and without the drop it would
# go out of the default route in clear whenever Tailscale is down.
# An unreachable route to the database's address backs that drop up without
# needing the table. Tailscale's own route is looked up ahead of it.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

CONF=/etc/fil-one/legacy-db-link.conf
NFT_RULESET=/run/fil-one/legacy-db-nftables.conf
NFT_TABLE=filone_legacy_db
UNIT=filone-legacy-db-link.service
LINK=tailscale0
TAG=tag:appliance
CLIENT_CONTAINER=filone-compat-pgbouncer
# Loses to any other route for the same address in the main table. The boot unit
# adds the same route itself, so it is there when this script cannot run.
FALLBACK_METRIC=4294967295

APT_LIST=/etc/apt/sources.list.d/tailscale.list
APT_KEYRING=/usr/share/keyrings/tailscale-archive-keyring.gpg
APT_URL=https://pkgs.tailscale.com/stable/ubuntu
# The repository's signing key, 2596A99EAAB33821893C0A79458CA832957F5868.
APT_KEY_SHA256=3e03dacf222698c60b8e2f990b809ca1b3e104de127767864284e6c228f1fb39

# Everything runs from a function, so bash has read the whole file before a
# reconcile pass can replace it while this waits for the sign-in.
main() {
  [ "$(id -u)" -eq 0 ] || die "must run as root"
  case "${1:-provision}" in
    provision) provision ;;
    firewall) load_conf && load_firewall ;;
    status) load_conf && status ;;
    down) down ;;
    *) die "usage: $(basename "$0") [firewall|status|down]" ;;
  esac
}

is_ipv4_address() { # no leading zeros, which nft reads as octal
  local octet='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
  [[ "$1" =~ ^$octet(\.$octet){3}$ ]]
}

conf_value() { # conf_value <NAME>
  [ -r "$CONF" ] || return 0
  sed -n "s/^$1=//p" "$CONF"
}

# The environment's value first, then the one a previous run kept.
load_conf() {
  LEGACY_DB_ADDRESS="${LEGACY_DB_ADDRESS:-$(conf_value LEGACY_DB_ADDRESS)}"
  LEGACY_DB_CLIENT_ADDRESS="${LEGACY_DB_CLIENT_ADDRESS-$(conf_value LEGACY_DB_CLIENT_ADDRESS)}"
  [ -n "$LEGACY_DB_ADDRESS" ] || die "LEGACY_DB_ADDRESS is not set, and $CONF does not hold it"
  is_ipv4_address "$LEGACY_DB_ADDRESS" ||
    die "LEGACY_DB_ADDRESS is '$LEGACY_DB_ADDRESS', not an IPv4 address"
  [ -z "$LEGACY_DB_CLIENT_ADDRESS" ] || is_ipv4_address "$LEGACY_DB_CLIENT_ADDRESS" ||
    die "LEGACY_DB_CLIENT_ADDRESS is '$LEGACY_DB_CLIENT_ADDRESS', not an IPv4 address"
}

# --- Firewall --------------------------------------------------------------

nft_ruleset() {
  cat <<NFT
# Written by scripts/host/setup-legacy-db-link.sh. Replaced whole on every load.
table ip $NFT_TABLE
delete table ip $NFT_TABLE
table ip $NFT_TABLE {
  set clients {
    type ipv4_addr
NFT
  [ -z "$LEGACY_DB_CLIENT_ADDRESS" ] || echo "    elements = { $LEGACY_DB_CLIENT_ADDRESS }"
  cat <<NFT
  }

  # Ahead of Docker's and UFW's filter chains. A drop here is final; an accept
  # still passes through theirs. Docker's masquerade gives the client the
  # node's own tailnet address.
  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    ip daddr $LEGACY_DB_ADDRESS oifname != "$LINK" drop
    iifname "$LINK" ct state established,related accept
    iifname "$LINK" drop
    oifname "$LINK" ip saddr != @clients drop
    oifname "$LINK" ip daddr != $LEGACY_DB_ADDRESS drop
    oifname "$LINK" tcp dport != 5432 drop
    oifname "$LINK" meta l4proto != tcp drop
    oifname "$LINK" tcp flags syn / syn,rst tcp option maxseg size set rt mtu
  }

  chain input {
    type filter hook input priority filter - 10; policy accept;
    iifname "$LINK" ct state established,related accept
    iifname "$LINK" drop
  }

  chain output {
    type filter hook output priority filter - 10; policy accept;
    ip daddr $LEGACY_DB_ADDRESS oifname != "$LINK" drop
  }
}
NFT
}

load_firewall() {
  ip route replace unreachable "$LEGACY_DB_ADDRESS/32" metric "$FALLBACK_METRIC" ||
    die "could not add the unreachable route for the database"
  install -d -m 0700 -o root -g root /run/fil-one
  nft_ruleset >"$NFT_RULESET.new"
  chmod 0600 "$NFT_RULESET.new"
  if ! nft -f "$NFT_RULESET.new"; then
    rm -f "$NFT_RULESET.new"
    die "nft refused the ruleset; the table loaded before stays as it was"
  fi
  mv "$NFT_RULESET.new" "$NFT_RULESET"
  echo "  loaded nftables table $NFT_TABLE"
}

# --- Provisioning ----------------------------------------------------------

install_tailscale() {
  local codename key
  ! command -v tailscale >/dev/null || return 0
  # shellcheck source=/dev/null
  codename="$(. /etc/os-release && [ "$ID" = ubuntu ] && echo "$VERSION_CODENAME")" ||
    die "this installs Tailscale's packages for Ubuntu only"
  key="$(mktemp)"
  if ! curl -fsSL --max-time 30 -o "$key" "$APT_URL/$codename.noarmor.gpg" ||
    ! sha256sum --check --status <<<"$APT_KEY_SHA256  $key"; then
    rm -f "$key"
    die "could not fetch Tailscale's package signing key, or it is not the one this script pins"
  fi
  install -m 0644 "$key" "$APT_KEYRING"
  rm -f "$key"
  echo "deb [signed-by=$APT_KEYRING] $APT_URL $codename main" >"$APT_LIST"
  echo "  installing tailscale"
  apt-get update -q -o Dir::Etc::sourcelist="$APT_LIST" -o Dir::Etc::sourceparts=- \
    -o APT::Get::List-Cleanup=0 >/dev/null || die "could not read Tailscale's package list"
  DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends tailscale >/dev/null ||
    die "could not install tailscale"
}

provision() {
  load_conf
  take_deploy_lock
  FILONE_CHECKOUT="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"

  install -d -m 0755 /etc/fil-one
  printf 'LEGACY_DB_ADDRESS=%s\nLEGACY_DB_CLIENT_ADDRESS=%s\n' \
    "$LEGACY_DB_ADDRESS" "$LEGACY_DB_CLIENT_ADDRESS" >"$CONF.new"
  chmod 0600 "$CONF.new"
  mv "$CONF.new" "$CONF"

  # The table goes in before anything can route to the database.
  load_firewall
  sync_systemd_units
  systemctl enable "$UNIT" >/dev/null || die "could not enable $UNIT"

  install_tailscale
  systemctl enable --now tailscaled.service >/dev/null || die "tailscaled did not start"

  # The sign-in waits on a person, so deploys must not wait on it.
  exec 9>&-
  unset FILONE_DEPLOY_LOCK_HELD
  echo "  joining the tailnet; a tailnet admin approves the link below if one is printed"
  tailscale up --reset --timeout=15m --advertise-tags="$TAG" --accept-routes \
    --accept-dns=false --netfilter-mode=off --shields-up ||
    die "did not join the tailnet; run this again for a new sign-in link"
  status
}

# --- Status and removal ----------------------------------------------------

status() {
  local listing state route
  listing="$(nft list table ip "$NFT_TABLE" 2>/dev/null)" ||
    die "nftables table $NFT_TABLE is missing; '$(basename "$0") firewall' loads it"
  [ "$(grep -c "ip daddr $LEGACY_DB_ADDRESS oifname != \"$LINK\" drop" <<<"$listing")" -eq 2 ] ||
    die "nftables table $NFT_TABLE has lost its rules; '$(basename "$0") firewall' loads them"
  local wanted=""
  [ -z "$LEGACY_DB_CLIENT_ADDRESS" ] || wanted="elements = { $LEGACY_DB_CLIENT_ADDRESS }"
  [ "$(sed -n 's/^[[:space:]]*\(elements = .*\)$/\1/p' <<<"$listing")" = "$wanted" ] ||
    die "the loaded table admits another client than '$LEGACY_DB_CLIENT_ADDRESS'; '$(basename "$0") firewall' loads it again"
  state="$(tailscale status --json 2>/dev/null |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["BackendState"])' 2>/dev/null)" || state=unknown
  [ "$state" = Running ] || die "Tailscale's state is $state, not Running"
  # The unreachable route makes this fail when Tailscale has none.
  route="$(ip -4 route get "$LEGACY_DB_ADDRESS" 2>/dev/null)" || route=""
  grep -q " dev $LINK " <<<"$route " ||
    die "the tailnet does not offer the database's address; its subnet router is down or not approved"
  # The address and port are words of the inner bash, never part of its code.
  # shellcheck disable=SC2016
  timeout 10 bash -c 'exec 3<>"/dev/tcp/$1/5432"' _ "$LEGACY_DB_ADDRESS" 2>/dev/null ||
    die "the database does not accept a connection on port 5432"
  echo "The legacy account database answers over the tailnet."
  if [ -n "$LEGACY_DB_CLIENT_ADDRESS" ]; then
    echo "Containers admitted to it: $LEGACY_DB_CLIENT_ADDRESS"
  else
    echo "No container is admitted to it yet; set LEGACY_DB_CLIENT_ADDRESS and run this again."
  fi
}

down() {
  local address
  take_deploy_lock
  # Without the table, its connections would leave outside the tunnel in clear.
  ! container_running "$CLIENT_CONTAINER" ||
    die "$CLIENT_CONTAINER is running and uses this link; switch the compatibility server off first"
  if command -v tailscale >/dev/null; then
    # Logging out needs the tailnet's servers. The daemon stops either way.
    tailscale logout || echo "  could not log out; remove this machine in the tailnet's admin console"
    systemctl disable --now tailscaled.service >/dev/null || die "could not stop tailscaled"
  fi
  systemctl disable --now "$UNIT" >/dev/null 2>&1 || true
  if nft list table ip "$NFT_TABLE" >/dev/null 2>&1; then
    nft delete table ip "$NFT_TABLE" || die "could not delete nftables table $NFT_TABLE"
  fi
  address="$(conf_value LEGACY_DB_ADDRESS)"
  [ -z "$address" ] ||
    ip route del unreachable "$address/32" metric "$FALLBACK_METRIC" 2>/dev/null || true
  rm -f "$CONF" "$NFT_RULESET"
  echo "The node has left the tailnet."
}

main "$@"
