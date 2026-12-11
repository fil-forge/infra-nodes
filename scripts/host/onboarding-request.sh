#!/usr/bin/env bash
# Print what Forge Central needs to register this node.
#
# Onboarding is a conversation between two sides with no shared credentials. The
# node operator has root here and nothing at central; central holds the
# delegator, sprue and hilt and cannot read this node's keys. This script
# collects the node's half of it. Central runs `make onboard-appliance` with what
# it prints and returns hilt's delegation to this node's Ingot, which
# store-hilt-proof.sh installs.
#
# The output is the operator's steps, in order, kept short: the reasons live
# here and in docs/RUNBOOK.md. The block it has the operator send central holds
# each Piri's delegation to sprue. A delegation is not a secret: it names its
# audience, and using one means holding that Piri's key.
#
# The Ingot identity is not sent, only shown. Central derives the same did:web
# from the stage's domain, so there is nothing to mistype, and the DID document
# this node serves publishes whichever key it currently holds. It is printed
# because it is the one string both sides have to agree on, and a mismatch is
# otherwise invisible until Ingot's first S3 call is refused. Central's run
# names it in what it writes to hilt.
# infra-central's docs/appliance-onboarding.md is where that is decided.
#
# Runs after keygen.sh, which creates the identities printed here, and before
# provision-apps.sh: each Piri's first `piri init` asks the delegator for
# approval and gets a 403 for a DID that is not on its allow list.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

filone_init

bao_is_unsealed || die "OpenBao is sealed; run provision-platform.sh first"

piri_services="$(piri_services)"
# shellcheck disable=SC2206 # one service name per word
piris=($piri_services)

# Checked here rather than left to the bao_get calls below, which sit inside the
# command substitutions of a heredoc: a die in there kills only that subshell
# and the value would come out blank.
for service in "${piris[@]}"; do
  bao_has "$service" did || die "no $service DID in OpenBao; run keygen.sh"
  bao_has "$service" sprue_proof || die "no $service delegation in OpenBao; run keygen.sh"
  # Printed inside single quotes below, which hold any base64 but a quote or a
  # backslash would end or escape. keygen.sh stores base64 alone, so this only
  # fails on a value someone stored by hand.
  [[ "$(bao_get "$service" sprue_proof)" =~ ^[A-Za-z0-9+/=_-]+$ ]] ||
    die "the $service delegation in OpenBao is not base64; run keygen.sh"
  bao_has "$service" owner_wallet_address ||
    die "no $service owner wallet address in OpenBao; run keygen.sh"
  piri_did "$service" >/dev/null
  piri_failure_domain "$service" >/dev/null
done

if bao_has ingot hilt_proof; then
  has_hilt_proof=true
else
  has_hilt_proof=false
fi

echo "=== onboarding request ($FILONE_NODE) ==="
echo
echo "Step 1: send the indented block below to whoever runs infra-central. They"
echo "paste it into a shell in their infra-central checkout and type onboard at"
if [ "$has_hilt_proof" = true ]; then
  echo "each prompt."
else
  echo "each prompt. Ask them to send back the ingot-proof.txt it writes."
fi
echo

# printf '%s' writes the delegation exactly, with no trailing newline, which is
# what onboard-appliance.sh reads. The same line works in bash, zsh and fish.
for service in "${piris[@]}"; do
  echo "    printf '%s' '$(bao_get "$service" sprue_proof)' >$service-proof.txt"
done
# The runs are one command joined by &&, so the shell has read all of it before
# the first run prompts. A prompt would otherwise take the next pasted line as
# its answer. It also stops at the first run that fails or is not confirmed.
last="${piris[${#piris[@]} - 1]}"
for service in "${piris[@]}"; do
  # Its failure domain path, a line of its own, only when node.env declares one.
  domain="$(piri_failure_domain "$service")"
  join=" &&"
  [ "$service" != "$last" ] || join=""
  cat <<INFO
    make onboard-appliance STAGE=$STAGE REGION=$REGION_LABEL \\
      PIRI_DID=$(piri_did "$service") \\
      PIRI_URL=$(piri_public_url "$service") \\
      PIRI_PROOF=$service-proof.txt \\
${domain:+      PIRI_PATH=$domain \\
}      ONBOARD_ARGS="--proof-out ingot-proof.txt"$join
INFO
done

cat <<INFO

  Where their output names the Ingot, it must be $INGOT_DID.
  If it names another DID, stop: nodes/$FILONE_NODE/node.env's INGOT_DID is wrong.

Step 2: while central works, check the Piri wallets.

INFO
# Not fatal: the addresses are printed even when the chain cannot be read, and
# the rest of the request does not depend on it.
wallets_unchecked=""
piri_wallets_report "${piris[@]}" || wallets_unchecked=1

# What to do about the wallets, from what the report found.
# Known gap: the report also fails when a registered Piri's provider ID is all
# it could not read, so these messages can call wallets unread that it marked.
if [ -n "$PIRI_WALLETS_NEED_FUNDS" ]; then
  cat <<INFO

Fund the wallets marked 🆕 or ⚠️ above, and have every wallet at ✅ before
provision-apps.sh below. Its first start registers each Piri in the provider
registry with a transaction that sends 5 FIL from the Piri's wallet, so a new
Piri's wallet needs 6 to cover the gas too. An unfunded wallet makes its Piri
crash-loop on "wallet balance is too low".
INFO
  if [ -n "$wallets_unchecked" ]; then
    cat <<INFO

Some wallets could not be read, so they are not marked above. Check them with
scripts/host/check-piri-wallets.sh before provision-apps.sh.
INFO
  fi
elif [ -n "$wallets_unchecked" ]; then
  cat <<INFO

The wallets could not be checked, so nothing above says which need funds. A
Piri that has never started needs 6 FIL in its wallet, and one that has
should keep at least 1. Once the problem above is fixed,
scripts/host/check-piri-wallets.sh says exactly what each needs. Have every
wallet funded before provision-apps.sh below.
INFO
fi
echo

if [ "$has_hilt_proof" = true ]; then
  cat <<INFO
Step 3: nothing to store. OpenBao already holds the Ingot delegation, and
central returns the same one. If you changed INGOT_DID for this onboarding,
follow "When the Ingot DID changes too" in docs/RUNBOOK.md instead.
INFO
else
  cat <<INFO
Step 3: store the ingot-proof.txt central sends back. Run this, paste the
file's content, press Enter, then Ctrl-D:

    sudo scripts/host/store-hilt-proof.sh -
INFO
fi

cat <<INFO

Step 4: once central has onboarded every Piri and every wallet is ✅,
start the apps:

    sudo scripts/host/provision-apps.sh
INFO
