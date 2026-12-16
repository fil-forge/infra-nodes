#!/usr/bin/env bash
# Bring a new node's platform up for the first time.
#
# Interactive and run once, by an operator in an SSM session. It,
# provision-backups.sh, which it calls, and provision-apps.sh are the only
# scripts that create secrets, and the only points at which anything is typed
# into this node by a human. This one asks for what the platform needs, and
# provision-apps.sh for what only the apps read.
#
# Safe to re-run: OpenBao is initialised only if it is not already, and every
# secret is written only if absent, so a run that fails halfway can be repeated.
# The one exception is Ingot's region-key token in step 5, which is minted on
# every run because that step is also the rotation path. A re-run therefore ends
# with a token the running Ingot does not hold yet; the next apps deploy renders
# it, and the old one stays valid until its period lapses.
#
# Usage:
#   scripts/host/provision-platform.sh                  a node's first machine
#   scripts/host/provision-platform.sh --first-machine  the same, on a machine
#                                                       that names peers
#   scripts/host/provision-platform.sh --joined         a machine whose OpenBao
#                                                       join-openbao.sh joined
#
# A machine that names OpenBao peers in its node's machines/ shares their store,
# so creating one of its own there would split the node in two. Its OpenBao
# therefore joins with join-openbao.sh, and an uninitialised OpenBao is refused
# here unless --first-machine says this machine starts the store. --joined
# skips everything the joined store already holds: the init, the host token
# (provision-host-token.sh mints this machine's own), the backup key, the region
# key, the identities and the secrets. It asks only for the Grafana push token
# when the store lacks it, then starts this machine's platform.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"

mode=new
case "${1:-}" in
  "") ;;
  --first-machine) mode="first-machine" ;;
  --joined) mode=joined ;;
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
  *) die "unknown option: $1" ;;
esac
[ "$#" -le 1 ] || die "pass at most one option"

filone_init

if [ "$mode" = joined ]; then
  echo "=== provision platform ($FILONE_NODE, machine $FILONE_MACHINE, joined) ==="
  echo "[1/3] Starting OpenBao"
  start_openbao
  bao_is_initialised ||
    die "this machine's OpenBao has not joined the node's store. Run join-openbao.sh first."
  bao_is_unsealed || die "OpenBao is sealed. 'docker logs $FILONE_BAO_CONTAINER' says why."
  [ -r "$FILONE_BAO_TOKEN_FILE" ] ||
    die "no host token at $FILONE_BAO_TOKEN_FILE. Run provision-host-token.sh first."

  echo "[2/3] Operator-supplied secrets"
  if node_ships_telemetry; then
    prompt_secret external grafana_push_token "Grafana Cloud push token"
  else
    echo "  this machine names no Grafana endpoints, so no push token is needed"
  fi

  echo "[3/3] Starting the platform"
  "$SCRIPT_DIR/deploy-platform.sh"

  echo
  echo "=== platform provisioned ==="
  echo "Next: enable filone-reconcile.timer and filone-seal-token-renew.timer."
  exit 0
fi

echo "=== provision platform ($FILONE_NODE) ==="

# --- 1. The seal token ------------------------------------------------------

# Minting waits on the apply that allocated this node's Elastic IP, because the
# token central mints is bound to that address.
if [ ! -r "$FILONE_SEAL_TOKEN_FILE" ]; then
  central="$(central_seal_addr)"
  echo "[1/9] Claiming the seal token from $central"
  echo
  echo "  Central runs 'make mint-appliance-credentials' in infra-central and hands back an"
  echo "  unseal-token wrapping token and, on a node that takes backups, a backup-key"
  echo "  wrapping token, which step 4 asks for. Paste the unseal-token wrapping token"
  echo "  here; it is not echoed. Exchanging it spends it, and what comes back is stored"
  echo "  0400 root."
  claim_seal_token
else
  echo "[1/9] Seal token already present"
fi

# --- 2. OpenBao -------------------------------------------------------------

echo "[2/9] Starting OpenBao"
start_openbao

initialised_now=false
if bao_is_initialised; then
  echo "  already initialised"
elif openbao_peer_link && [ -n "$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")" ] &&
  [ "$mode" != first-machine ]; then
  die "this machine's OpenBao has peers in nodes/$FILONE_NODE/machines, and its store is empty.
       Join theirs with join-openbao.sh, then run this with --joined. Run this with
       --first-machine only when no machine of the node holds a store yet."
else
  initialised_now=true
  echo
  echo "  Initialising OpenBao. The recovery key and the root token below are printed"
  echo "  once and are not stored on this node. Put both in 1Password before continuing:"
  echo "  losing the recovery key means the only way back into this OpenBao is to rebuild"
  echo "  the node and re-onboard it."
  echo
  # One recovery share. A transit-sealed OpenBao unseals without them, so these
  # exist only to regenerate a root token, and splitting that across several
  # operators buys nothing.
  docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 "$FILONE_BAO_CONTAINER" \
    bao operator init -recovery-shares=1 -recovery-threshold=1
  echo
  echo "  Store a second copy of both at central as well: run"
  echo "  'make store-appliance-root-credentials' in infra-central, which asks for them"
  echo "  without echoing either."
  echo
fi

bao_is_unsealed || die "OpenBao is sealed. The transit key named in platform/config/openbao/bao.hcl
       has to exist on the central OpenBao, and this node's token has to be allowed to
       encrypt and decrypt with it. 'docker logs $FILONE_BAO_CONTAINER' says which of the two failed."

# --- 3. The host token ------------------------------------------------------

# Everything after this point, and every later deploy, reconcile pass and
# snapshot, runs as this token rather than as root. It reads and writes the
# node's own secrets and reads raft snapshots, and can do nothing else, so a copy
# of it lifted off the box is worth exactly this node's secrets, which are
# already on the box. provision_host_token in lib/openbao.sh writes the policy.
if [ ! -r "$FILONE_BAO_TOKEN_FILE" ]; then
  echo "[3/9] Creating the host token"
  # A store restored from a snapshot, or one whose host token was lost, was
  # initialised on an earlier run, so its root token is in 1Password.
  if [ "$initialised_now" = true ]; then
    echo "  paste the root token printed above (not echoed):"
  else
    echo "  paste the root token from 1Password (not echoed):"
  fi
  read -rsp "root token: " root_token
  echo
  [ -n "$root_token" ] || die "no root token given"

  BAO_TOKEN="$root_token"
  export BAO_TOKEN
  unset root_token

  provision_host_token
  unset BAO_TOKEN
  if [ "$initialised_now" = true ]; then
    echo
    echo "  Store the root token in 1Password and at central, and clear it from your"
    echo "  shell history. Nothing on this node holds it."
  fi
else
  echo "[3/9] Host token already present"
fi

# --- 4. The backup key ------------------------------------------------------

# The access key this node writes its Postgres and OpenBao backups with, stored
# in OpenBao with the target it writes to, then checks that it can write there.
# It runs as the host token step 3 just created, enables the daily OpenBao
# snapshot once the key has written to the target, and does nothing on a node
# whose node.env sets FILONE_TAKES_BACKUPS=false. The secrets the steps below
# write are snapshotted after step 9, when deploy-platform.sh finishes.
echo "[4/9] Storing the backup key"
"$SCRIPT_DIR/provision-backups.sh"

# --- 5. The region key ------------------------------------------------------

# Ingot wraps every object's content-encryption key under this one, in this
# node's own transit engine, and refuses to start without it. Next to the
# host token because it needs the same root token: enabling a secrets engine
# and writing a policy are both outside what the host token is granted.
echo "[5/9] Creating the region key"
echo "  paste the root token again (not echoed):"
read -rsp "root token: " root_token
echo
[ -n "$root_token" ] || die "no root token given"
BAO_TOKEN="$root_token"
export BAO_TOKEN
unset root_token

provision_regionkey
unset BAO_TOKEN

# --- 6. Identity tooling ----------------------------------------------------

# ucantool and cast, pinned in the node's node.env. keygen.sh below is the only
# consumer; installing here rather than at first boot means a version bump is a
# commit and a re-run of install-tools.sh, not a replaced instance.
echo "[6/9] Installing identity tooling"
"$SCRIPT_DIR/install-tools.sh"

# --- 7. Keys and passwords --------------------------------------------------

echo "[7/9] Generating keys and passwords"
[ -x "$SCRIPT_DIR/keygen.sh" ] ||
  die "scripts/host/keygen.sh is missing or not executable in $FILONE_CHECKOUT"
# keygen.sh creates any identity OpenBao lacks: a Piri added to the node, or one
# added after the snapshot a restore came from. Central has to allow each new
# DID through onboarding, even on a node that holds hilt's delegation already.
creates_identity=false
for name in $(piri_services) ingot; do
  bao_has "$name" did || creates_identity=true
done
"$SCRIPT_DIR/keygen.sh"

# --- 8. Operator-supplied secrets -------------------------------------------

echo "[8/9] Operator-supplied secrets"
if node_ships_telemetry; then
  prompt_secret external grafana_push_token "Grafana Cloud push token"
else
  echo "  node.env names no Grafana endpoints, so no push token is needed"
fi

# --- 9. The rest of the platform --------------------------------------------

# Which of them this node runs. The staging appliance has the host's Caddy and
# the host's Alloy, so there it is Postgres alone.
starting="Postgres"
if [ "${FILONE_HOST_CADDY:-false}" != true ]; then
  starting="$starting, Caddy"
fi
if node_ships_telemetry; then
  starting="$starting and Alloy"
fi
echo "[9/9] Starting $starting"
"$SCRIPT_DIR/deploy-platform.sh"

echo
echo "=== platform provisioned ==="
# A node restored from a snapshot, or re-provisioned after an expired seal
# token, is onboarded already, unless step 7 created an identity.
if bao_has ingot hilt_proof && [ "$creates_identity" = false ]; then
  echo "Next: deploy-apps.sh. This node holds hilt's delegation already, so it needs"
  echo "no onboarding."
else
  echo "Next: onboarding-request.sh, send what it prints to Forge Central, and"
  echo "store-hilt-proof.sh with the delegation they return. Then provision-apps.sh."
fi
