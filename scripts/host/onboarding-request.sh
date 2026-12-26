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
# names it in the writes to hilt it plans, before its prompt, so central's
# operator is the one asked to check it.
# infra-central's docs/appliance-onboarding.md is where that is decided.
#
# hilt's delegation is stored every time, even when OpenBao already holds one.
# Central usually returns the stored one, but it issues a new one when hilt's key
# was rotated or Ingot invokes a command the stored one lacks, and nothing on
# either side says so. Storing the same delegation again changes nothing.
#
# Runs after keygen.sh, which creates the identities printed here, and before
# provision-apps.sh: each Piri's first `piri init` asks the delegator for
# approval and gets a 403 for a DID that is not on its allow list.
#
# Usage:
#   scripts/host/onboarding-request.sh [piri-<n>...]
#
# With Piri names, the block onboards only those, as when adding a Piri to a
# running node. Central's run rewrites the sprue weights of the Piri it names,
# so rerunning one already onboarded would undo any weights tuned since; and
# central sends hilt the region's whole node set from its own records, so the
# new Piri's run alone adds it.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

filone_init

bao_is_unsealed || die "OpenBao is sealed; run provision-platform.sh first"

piri_services="$(piri_services)"
# shellcheck disable=SC2206 # one service name per word
piris=($piri_services)

# Each name must be one of the node's Piris, exactly and once: a repeat would
# onboard it twice, and a name holding a space would print a broken block.
# Built without expanding an empty array, which bash before 4.4 refuses under
# set -u.
if [ "$#" -gt 0 ]; then
  onboard=()
  named=" "
  for name in "$@"; do
    known=false
    for service in "${piris[@]}"; do
      [ "$name" != "$service" ] || known=true
    done
    $known || die "'$name' is not a Piri of this node; its Piris are: ${piris[*]}"
    [[ "$named" != *" $name "* ]] || die "'$name' is named twice"
    named+="$name "
    onboard+=("$name")
  done
else
  onboard=("${piris[@]}")
fi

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

# Central sends hilt the Piris it has recorded for the region plus the one a
# run names, and hilt replaces its node set with that. A Piri of this node
# missing from central's record would drop out, so with names given, central's
# operator checks that the record lists the Piris left out of the block.
others=""
if [ "$#" -gt 0 ]; then
  for service in "${piris[@]}"; do
    [[ "$named" == *" $service "* ]] || others+="  $(piri_did "$service")"$'\n'
  done
fi

echo "=== onboarding request ($FILONE_NODE) ==="
echo
cat <<INFO
Step 1: send the indented block below to whoever runs infra-central. If you
changed INGOT_DID, first ask them to run make retire-region, as "When the
Ingot DID changes too" in docs/RUNBOOK.md says. Ask them to paste the block
into a shell in their infra-central checkout, then:
- before typing onboard, check that every Ingot DID the output shows is
  $INGOT_DID
  If one is not, stop and tell you: nodes/$FILONE_NODE/node.env's
  INGOT_DID is wrong.
INFO
[ -z "$others" ] || cat <<INFO
- before typing onboard, check that the output's "recorded Piri DIDs" line
  lists each of these:
${others}  If one is missing, stop and tell you: that Piri needs onboarding too.
INFO
cat <<INFO
- type onboard at each prompt;
- send back the ingot-proof.txt it writes.

INFO

# printf '%s' writes the delegation exactly, with no trailing newline, which is
# what onboard-appliance.sh reads. The same line works in bash, zsh and fish.
echo "    rm -f ingot-proof.txt"
for service in "${onboard[@]}"; do
  echo "    printf '%s' '$(bao_get "$service" sprue_proof)' >$service-proof.txt"
done
# The runs are one command joined by &&, so the shell has read all of it before
# the first run prompts. A prompt would otherwise take the next pasted line as
# its answer. It also stops at the first run that fails or is not confirmed.
runs=0
for service in "${onboard[@]}"; do
  runs=$((runs + 1))
  # Its failure domain path, a line of its own, only when node.env declares one.
  domain="$(piri_failure_domain "$service")"
  join=" &&"
  [ "$runs" -lt "${#onboard[@]}" ] || join=""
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

cat <<INFO
Step 3: store the ingot-proof.txt central sends back, every time: central may
have issued a new one. Run this, paste the file's content, press Enter, then
Ctrl-D:

    sudo scripts/host/store-hilt-proof.sh -
INFO

cat <<INFO

Step 4: once central has onboarded every Piri and every wallet is ✅,
start the apps:

    sudo scripts/host/provision-apps.sh
INFO
