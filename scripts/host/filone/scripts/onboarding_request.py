"""Print what Forge Central needs to register this node.

Onboarding is a conversation between two sides with no shared credentials. The
node operator has root here and nothing at central; central holds the
delegator, sprue and hilt and cannot read this node's keys. This script
collects the node's half of it. Central runs `make onboard-appliance` with what
it prints and returns hilt's delegation to this node's Ingot, which
store-hilt-proof.py installs.

The Ingot identity is not sent, only shown. Central derives the same did:web
from the stage's domain, so there is nothing to mistype, and the DID document
this node serves publishes whichever key it currently holds. It is printed
below because it is the one string both sides have to agree on, and a
mismatch is invisible until Ingot's first S3 call is refused.
infra-central's docs/appliance-onboarding.md is where that is decided.

Runs after keygen.py, which creates the identities printed here, and before
provision-apps.py: each Piri's first `piri init` asks the delegator for
approval and gets a 403 for a DID that is not on its allow list.

What it prints is the bash version's, byte for byte, the commands it tells
the operator to run included.
"""

from __future__ import annotations

from filone import lib, openbao
from filone import node as node_mod
from filone.node import Node
from filone.system import Die, Host


def _shown(n: Node, path: str, field: str) -> str:
    """$(bao_get path field) inside an echo: a die there exits only the subshell.

    Its ERROR line is printed and the value comes out empty.
    """
    try:
        return openbao.bao_get(n, path, field)
    except Die as error:
        n.h.warn(f"ERROR: {error.message}")
        return ""


def _set(n: Node, name: str) -> str:
    """$NAME under set -u: an unset variable stops the script before the text using it."""
    value = n.get(name)
    if value is None:
        raise Die(f"{name}: unbound variable")
    return value


def main(h: Host, argv: list[str]) -> int:
    n = node_mod.load(h)

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    piris = lib.piri_services(n)

    # Checked up front, so a missing value stops the script rather than
    # printing a blank in the middle of the request. In bash these sat inside
    # the command substitutions of a heredoc, where a die killed only the
    # subshell.
    for service in piris:
        if not openbao.bao_has(n, service, "did"):
            raise Die(f"no {service} DID in OpenBao; run keygen.py")
        if not openbao.bao_has(n, service, "sprue_proof"):
            raise Die(f"no {service} delegation in OpenBao; run keygen.py")
        if not openbao.bao_has(n, service, "owner_wallet_address"):
            raise Die(f"no {service} owner wallet address in OpenBao; run keygen.py")
        lib.piri_did(n, service)

    h.write_out(
        f"=== onboarding request ({n.name}) ===\n"
        "\n"
        "Send this to Forge Central. Whoever runs infra-central turns it into one\n"
        "onboarding run per Piri:\n"
        "\n"
    )

    for service in piris:
        stage = _set(n, "STAGE")
        region = _set(n, "REGION_LABEL")
        h.write_out(
            f"  make onboard-appliance STAGE={stage} REGION={region} \\\n"
            f"    PIRI_DID={lib.piri_did(n, service)} \\\n"
            f"    PIRI_URL={lib.piri_public_url(n, service)} \\\n"
            f"    PIRI_PROOF={service}-proof.txt \\\n"
            '    ONBOARD_ARGS="--proof-out ingot-proof.txt"\n'
            "\n"
        )

    ingot_did = _set(n, "INGOT_DID")
    h.write_out(
        "Each <service>-proof.txt is that Piri's delegation below, one line, no trailing\n"
        "newline. It is not a secret: a delegation names its audience, and using one\n"
        "means holding that Piri's key.\n"
        "\n"
        "Central derives this node's Ingot identity rather than taking it as an argument.\n"
        "It should come out as the DID this node is configured with:\n"
        "\n"
        f"  {ingot_did}\n"
        "\n"
    )

    for service in piris:
        h.write_out(f"{service}-proof.txt:\n")
        h.write_out(openbao.bao_get(n, service, "sprue_proof"))
        h.write_out("\n\n")

    h.write_out("While central works on that, fund each Piri's owner wallet:\n\n")
    for service in piris:
        h.say(f"  {service}: {_shown(n, service, 'owner_wallet_address')}")

    h.write_out(
        "\n"
        "Each Piri registers itself in the provider registry on its first start, and that\n"
        "transaction sends 5 FIL from its wallet. Send at least 6 to each, so the 5 and\n"
        'the gas both fit; an unfunded wallet makes its Piri crash-loop on "wallet\n'
        'balance is too low". On Calibration these are tFIL from a faucet.\n'
        "\n"
        "Keep each owner wallet funded after registration. Piri sends every PDP\n"
        "transaction from it, from creating the proof set (a 0.1 FIL fee) to the proofs,\n"
        "and pays their gas and proof fees from its balance. Nothing pages when a wallet\n"
        "runs low. Storage itself is paid from the Filecoin Pay deposit of PAYER_ADDRESS,\n"
        "the payer that central's signing service signs for.\n"
        "\n"
        "Every run above writes the same ingot-proof.txt, and that is intended. The file\n"
        "holds hilt's delegation to this region's Ingot, addressed to the DID above, and\n"
        "the region has one Ingot whichever Piri is being onboarded. Central issues it\n"
        "once and returns it byte for byte on every later run, so each run overwrites the\n"
        "file with the same content. The node needs it stored once.\n"
        "\n"
    )

    # Only presence is checked: the stored delegation cannot be compared with
    # one central has not returned yet.
    if openbao.bao_has(n, "ingot", "hilt_proof"):
        h.write_out(
            "OpenBao already holds a hilt delegation, which is the usual case after an app\n"
            "reset or when adding a Piri. If the Ingot DID above has not changed since it was\n"
            'stored and central\'s run says "returning the delegation issued earlier", there\n'
            "is nothing to store; start the apps:\n"
            "\n"
            "  scripts/host/provision-apps.sh\n"
            "\n"
            "If the Ingot DID changed, that same message means central returned the old\n"
            "DID's delegation and Ingot's S3 calls will get 403s. Ask central to run\n"
            'make retire-region and onboard again, as "When the Ingot DID changes too" in\n'
            "docs/RUNBOOK.md describes. If central issued a new delegation, store it as\n"
            "below.\n"
            "\n"
        )

    h.write_out(
        "ingot-proof.txt lands on your own machine, so paste the delegation into\n"
        "store-hilt-proof.sh over stdin, then start the apps:\n"
        "\n"
        "  scripts/host/store-hilt-proof.sh -\n"
        "  scripts/host/provision-apps.sh\n"
        "\n"
        "infra-central's docs/appliance-onboarding.md covers central's side of this.\n"
    )
    return 0
