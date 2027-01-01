#!/usr/bin/env bash
# Join this machine's OpenBao to the store another machine of its node holds,
# as a Raft non-voter.
#
# Interactive and run once, as root, on a machine whose machine.env puts it on
# the node's OpenBao peer link, after openbao-peer-cert.sh has made its key and
# the machine it joins has reconciled the commit that adds this machine's
# certificate. Until then that machine's firewall drops this one.
#
# It claims this machine's own seal token, starts OpenBao on an empty store and
# joins the leader, verifying the leader's certificate against the committed
# pin. The joined OpenBao unseals itself through the transit seal it shares with
# the leader. It then asks for the node's root token, only to read the Raft
# configuration, and fails unless this machine is listed as a non-voter.
#
# Safe to re-run: an OpenBao that reports itself initialised has joined already,
# and goes straight to the membership check.
#
# Usage:
#   scripts/host/join-openbao.sh <letter of the machine to join>
#
# On staging/eu-central-3's machine b:
#   scripts/host/join-openbao.sh a
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

# How long the join may take to unseal and to show up in the configuration,
# in tries two seconds apart. The tests shorten them.
JOIN_UNSEAL_TRIES="${JOIN_UNSEAL_TRIES:-60}"
JOIN_MEMBERSHIP_TRIES="${JOIN_MEMBERSHIP_TRIES:-30}"
JOIN_RETRY_SECONDS="${JOIN_RETRY_SECONDS:-2}"

case "${1:-}" in
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
esac
[ "$#" -eq 1 ] || die "pass the letter of the machine to join, such as a"
[[ "$1" =~ ^[a-z]$ ]] || die "the machine to join is '$1'; pass its letter, such as a"
leader="$1"

filone_init

openbao_peer_link ||
  die "this machine is not on the OpenBao peer link: its machine.env sets no OPENBAO_ADDRESS"
[ "$leader" != "$FILONE_MACHINE" ] || die "this is machine $leader; name the machine to join"
leader_address="$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE" |
  sed -n "s/^$leader //p")"
[ -n "$leader_address" ] ||
  die "nodes/$FILONE_NODE/machines/$leader/machine.env sets no OPENBAO_ADDRESS, so machine $leader is not on the peer link"
leader_pin="$FILONE_NODE_DIR/machines/$leader/openbao.crt"
[ -r "$leader_pin" ] ||
  die "machine $leader has no committed certificate at $leader_pin"

echo "=== join OpenBao ($FILONE_NODE, machine $FILONE_MACHINE to machine $leader) ==="

# --- 1. The seal token ------------------------------------------------------

if [ ! -r "$FILONE_SEAL_TOKEN_FILE" ]; then
  echo "[1/4] Claiming this machine's seal token from $(central_seal_addr)"
  echo
  echo "  Central runs 'make mint-appliance-credentials' in infra-central with this"
  echo "  machine's letter and hands back an unseal-token wrapping token. Paste it"
  echo "  here; it is not echoed. Exchanging it spends it, and what comes back is"
  echo "  stored 0400 root."
  claim_seal_token
else
  echo "[1/4] Seal token already present"
fi

# --- 2. OpenBao -------------------------------------------------------------

echo "[2/4] Starting OpenBao"
# On a machine whose OpenBao has a gate, the gate is closed until the permit
# exists, so this script opens it. Not onto a store that holds data and has no
# permit: that may be the store of a leader that was replaced.
if is_active_role_enforced; then
  if ! openbao_may_run && bao_store_holds_data; then
    die "this machine's OpenBao store holds data and nothing says it is a non-voter's, so it may
       be the store of a leader that was replaced. rejoin-openbao.sh moves it aside and joins."
  fi
  open_gate "$FILONE_OPENBAO_GATE"
fi
start_openbao

# --- 3. The join ------------------------------------------------------------

if bao_is_initialised; then
  echo "[3/4] Already joined"
else
  echo "[3/4] Joining machine $leader at $leader_address:$FILONE_OPENBAO_API_PORT"
  # The same check the join makes, from the host, so a refusal names its cause:
  # a dropped connection means machine $leader's firewall does not list this
  # machine yet, a failed verification that its certificate is not the pin.
  if ! leader_answer="$(timeout 10 openssl s_client \
    -connect "$leader_address:$FILONE_OPENBAO_API_PORT" \
    -CAfile "$leader_pin" -verify_ip "$leader_address" </dev/null 2>&1)"; then
    die "cannot reach machine $leader's OpenBao at $leader_address:$FILONE_OPENBAO_API_PORT. Its
       firewall admits only the peers its checkout lists: check that machine $leader has
       reconciled the commit that adds this machine."
  fi
  grep -q 'Verify return code: 0 (ok)' <<<"$leader_answer" ||
    die "machine $leader's OpenBao at $leader_address does not serve the certificate committed
       at $leader_pin"

  # peers.crt holds every peer's pin, the leader's among them, so the join
  # trusts no other certificate. A non-voter never counts towards the quorum.
  docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 "$FILONE_BAO_CONTAINER" \
    bao operator raft join -non-voter \
    -leader-ca-cert=@/etc/openbao/tls/peers.crt \
    "https://$leader_address:$FILONE_OPENBAO_API_PORT" </dev/null ||
    die "the join failed; 'docker logs $FILONE_BAO_CONTAINER' says why"

  for _ in $(seq 1 "$JOIN_UNSEAL_TRIES"); do
    bao_is_unsealed && break
    sleep "$JOIN_RETRY_SECONDS"
  done
  bao_is_unsealed ||
    die "OpenBao joined but did not unseal. This machine's seal token has to be allowed to
       decrypt with the node's transit key; 'docker logs $FILONE_BAO_CONTAINER' says more."
fi

# --- 4. The membership check ------------------------------------------------

echo "[4/4] Checking that machine $FILONE_MACHINE is a non-voter"
echo "  paste the node's root token from 1Password (not echoed):"
read -rsp "root token: " root_token
echo
[ -n "$root_token" ] || die "no root token given"
BAO_TOKEN="$root_token"
export BAO_TOKEN
unset root_token

# The configuration reaches this machine through the leader, and can trail the
# join by a few seconds. So can the token, so a refused read is tried again.
voter=""
was_read=false
for _ in $(seq 1 "$JOIN_MEMBERSHIP_TRIES"); do
  if configuration="$(bao read -format=json sys/storage/raft/configuration 2>/dev/null)"; then
    was_read=true
    voter="$(jq -r --arg id "$OPENBAO_NODE_ID" \
      '.data.config.servers[] | select(.node_id == $id) | .voter' <<<"$configuration")" ||
      die "cannot read the Raft configuration OpenBao returned"
    [ -z "$voter" ] || break
  fi
  sleep "$JOIN_RETRY_SECONDS"
done
if [ "$was_read" = false ]; then
  refusal="$(bao read -format=json sys/storage/raft/configuration 2>&1 >/dev/null)" ||
    die "could not read the Raft configuration with that token: $refusal"
  die "the Raft configuration could be read only just now. Run this again."
fi
[ "$voter" != false ] || sync_openbao_permit
unset BAO_TOKEN

case "$voter" in
  false) ;;
  true)
    die "machine $FILONE_MACHINE joined as a voter, which changes the node's quorum. On machine
       $leader, remove it with 'bao operator raft remove-peer $OPENBAO_NODE_ID', empty
       this machine's store, and join again." ;;
  *)
    die "the Raft configuration does not list $OPENBAO_NODE_ID" ;;
esac

echo
echo "=== machine $FILONE_MACHINE joined as a non-voter ==="
echo "Next: provision-host-token.sh, then provision-platform.sh --joined."
