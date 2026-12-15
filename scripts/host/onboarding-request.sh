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
# The Ingot identity is not sent, only shown. Central derives the same did:web
# from the stage's domain, so there is nothing to mistype, and the DID document
# this node serves publishes whichever key it currently holds. It is printed
# below because it is the one string both sides have to agree on, and a
# mismatch is invisible until Ingot's first S3 call is refused.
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

# Checked here rather than left to the command substitutions of the heredocs
# below: a die in there kills only that subshell and the value would come out
# blank. The delegations are read here for the same reason, and kept for the
# request.
proofs=()
for service in "${piris[@]}"; do
  bao_has "$service" did || die "no $service DID in OpenBao; run keygen.sh"
  bao_has "$service" sprue_proof || die "no $service delegation in OpenBao; run keygen.sh"
  bao_has "$service" owner_wallet_address ||
    die "no $service owner wallet address in OpenBao; run keygen.sh"
  piri_did "$service" >/dev/null
  proof="$(bao_get "$service" sprue_proof)"
  # The request prints it inside single quotes, so a quote or a newline in it
  # would end the argument early or split the command.
  case "$proof" in
  *\'* | *$'\n'*)
    die "the $service delegation in OpenBao holds a single quote or a newline, which the request cannot print inside single quotes"
    ;;
  esac
  proofs+=("$proof")
done

cat <<INFO
=== onboarding request ($FILONE_NODE) ===

Send this to Forge Central. Whoever runs infra-central turns it into one
onboarding run per Piri:

INFO

i=0
for service in "${piris[@]}"; do
  cat <<INFO
  printf %s '${proofs[$i]}' >$service-proof.txt
  make onboard-appliance STAGE=$STAGE REGION=$REGION_LABEL \\
    PIRI_DID=$(piri_did "$service") \\
    PIRI_URL=$(piri_public_url "$service") \\
    PIRI_PROOF=$service-proof.txt \\
    ONBOARD_ARGS="--proof-out ingot-proof.txt"

INFO
  i=$((i + 1))
done

cat <<INFO
Paste one block at a time into a shell in the infra-central checkout, without
the blank line under it. Each printf writes that Piri's delegation to the file
its make command reads, one line with no trailing newline, so nothing is copied
by hand. Each make shows what it will write and asks for "onboard", and a shell
that does not bracket pastes would take that blank line, or the next block, as
the answer. The delegations are not secrets: each is public, addressed to sprue,
and useless without sprue's own key. A delegation is the Piri authorising sprue
to call it, the reverse of the ingot-proof.txt that central returns.

Central derives the Ingot DID from the REGION. It should match the DID this node
is configured with:

  $INGOT_DID

INFO

cat <<INFO
While central works on that, check each Piri's owner wallet:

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
scripts/host/piri-wallets.sh before provision-apps.sh.
INFO
  fi
elif [ -n "$wallets_unchecked" ]; then
  cat <<INFO

The wallets could not be checked, so nothing above says which need funds. A
Piri that has never started needs 6 FIL in its wallet, and one that has
should keep at least 1. Once the problem above is fixed, scripts/host/piri-wallets.sh
says exactly what each needs. Have every wallet funded before
provision-apps.sh below.
INFO
fi

cat <<INFO

Keep each owner wallet funded after registration. Piri sends every PDP
transaction from it, from creating the proof set (a 0.1 FIL fee) to the proofs,
and pays their gas and proof fees from its balance. Nothing pages when a wallet
runs low; scripts/host/piri-wallets.sh prints the balances again. Storage itself
is paid from the Filecoin Pay deposit of PAYER_ADDRESS, the payer that central's
signing service signs for.

Every run above writes the same ingot-proof.txt, and that is intended. The file
holds hilt's delegation to this region's Ingot, addressed to the DID above, and
the region has one Ingot whichever Piri is being onboarded. Central issues it
once and returns it byte for byte on every later run, so each run overwrites the
file with the same content. The node needs it stored once.

INFO

# Only presence is checked: the stored delegation cannot be compared with one
# central has not returned yet.
if bao_has ingot hilt_proof; then
  cat <<INFO
OpenBao already holds a hilt delegation, which is the usual case after an app
reset or when adding a Piri. If the Ingot DID above has not changed since it was
stored and central's run says "returning the delegation issued earlier", there
is nothing to store; once every wallet is ✅, start the apps:

  scripts/host/provision-apps.sh

If the Ingot DID changed, that same message means central returned the old
DID's delegation and Ingot's S3 calls will get 403s. Ask central to run
make retire-region and onboard again, as "When the Ingot DID changes too" in
docs/RUNBOOK.md describes. If central issued a new delegation, store it as
below.

INFO
fi

cat <<INFO
ingot-proof.txt lands on your own machine, so paste the delegation into
store-hilt-proof.sh over stdin, then, once every wallet is ✅, start the apps:

  scripts/host/store-hilt-proof.sh -
  scripts/host/provision-apps.sh

infra-central's docs/appliance-onboarding.md covers central's side of this.
INFO
