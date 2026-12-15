"""Store hilt's delegation to this node's Ingot, the one piece of onboarding only
Forge Central can produce.

Central signs it during `make onboard-appliance` and hands it back to the node
operator. Without it deploy-apps.py refuses to start Ingot, because an Ingot
with no proof gets a 401 on every /s3/* invocation it makes and says nothing
useful about why.

Usage:
  scripts/host/store-hilt-proof.py <file>   (- for stdin)
"""

from __future__ import annotations

import sys
from typing import TextIO

from filone import openbao
from filone.node import BAO_MOUNT, Node
from filone.system import DEVNULL, PASS, Die, Host

USAGE = "usage: store-hilt-proof.py <file>   (- for stdin)"

# tr -d '[:space:]', which works on bytes: ASCII whitespace only.
_SPACE = str.maketrans("", "", " \t\n\v\f\r")


def main(h: Host, argv: list[str], stdin: TextIO | None = None) -> int:
    """stdin is what `-` reads; sys.stdin by default."""
    # ${1:?usage}: a missing or empty argument stops the script with the
    # usage. Bash printed it as "<script>: line <n>: 1: <usage>".
    source = argv[0] if argv else ""
    if not source:
        raise Die(USAGE)

    n = Node.load(h)

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    if source == "-":
        stream = stdin if stdin is not None else sys.stdin
        # Reading a pasted blob looks like a hang otherwise: no prompt, and
        # nothing happens until the stream closes.
        if stream.isatty():
            h.warn("Paste the delegation, press Enter, then Ctrl-D to close the input.")
        proof = stream.read()
    else:
        if not h.files.is_readable(source):
            raise Die(f"cannot read {source}")
        proof = h.files.read_text(source)

    # A delegation is a single base64 token. Anything with whitespace in it is
    # a transcription accident, and OpenBao would store it without complaint.
    proof = proof.translate(_SPACE)
    if not proof:
        raise Die(f"{source} holds no delegation")

    h.say(f"=== store hilt proof ({n.name}) ===")
    # The delegation is addressed to the did:web, so print that one first.
    # Nothing here checks it against the pasted proof yet, so a delegation
    # issued to the wrong audience is caught only when Ingot's first /s3/* call
    # is refused. `ucantool view -i <n> -j` does decode one entry of the
    # container into fields, so the check is possible; it needs an index per
    # entry and a jq path through the spec version, which is the ergonomics
    # ucantool is being asked to fix.
    ingot_did = n.get("INGOT_DID")
    if ingot_did is None:
        # set -u, on the expansion before the $(...) runs.
        raise Die("INGOT_DID: unbound variable")
    try:
        key_did = openbao.bao_get(n, "ingot", "did")
    except Die as error:
        # bao_get ran in $(...): its die ended the subshell alone, so bash
        # printed the error and went on with an empty key.
        h.warn(f"ERROR: {error.message}")
        key_did = ""
    h.say(f"  Ingot: {ingot_did} (key: {key_did})")

    # patch, so the Ingot's own key and DID at this path survive. The value
    # goes in over stdin, with the newline <<< adds: on the command line it
    # would be in the container's argv.
    if not openbao.bao(
        n,
        "kv",
        "patch",
        f"-mount={BAO_MOUNT}",
        "ingot",
        "hilt_proof=-",
        input=f"{proof}\n",
        stdout=DEVNULL,
        stderr=PASS,
    ).ok:
        raise Die(f"could not write {BAO_MOUNT}/ingot#hilt_proof")
    openbao.mark_openbao_written(n)
    openbao.request_openbao_snapshot(n)

    h.say("  stored. Next: scripts/host/provision-apps.py")
    return 0
