"""Give this node the region key Ingot wraps every object's content-encryption
key under, and the token it reads that key with.

Bucket encryption is not optional: Ingot refuses to start without a region key
provider, and with a wrong one it starts, answers /health and fails on the
first object write. So this runs before the apps deploy that first names the
key, by an operator in an SSM session.

It needs the root token, because enabling a secrets engine and writing a
policy are both outside what the host token is granted.

Safe to re-run. The transit mount, the key and the policy are created only if
absent; the token is minted every time, because this is also the rotation
path and a re-run after a revocation has to replace the dead one.

Usage:
  scripts/host/provision-regionkey.py
"""

from __future__ import annotations

from filone import openbao
from filone.node import Node
from filone.system import Die, Host


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the root token; openbao.read_secret, the terminal, by default.

    Arguments are ignored, as the bash script ignored them; it had no --help.
    """
    n = Node.load(h)

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    h.say(
        f"=== provision region key ({n.name}) ===",
        f"  key: {n.regionkey_name} in the transit engine of this node's OpenBao",
        "",
        "  Paste this node's root token from 1Password. It is not echoed here.",
    )
    root_token = (reader or openbao.read_secret)(h, "root token: ")
    h.say("")
    if not root_token:
        raise Die("no root token given")

    # Exported, as bash's BAO_TOKEN was, so every bao call below runs as root,
    # by name in docker's environment and never in an argv.
    h.env["BAO_TOKEN"] = root_token
    del root_token
    try:
        openbao.provision_regionkey(n)
    finally:
        h.env.pop("BAO_TOKEN", None)

    # A new region key goes off the host straight away: Postgres backups hold
    # CEKs wrapped under it, and they cannot be read without it.
    openbao.request_openbao_snapshot(n)

    h.say(
        "",
        "=== region key provisioned ===",
        "Next: deploy-platform.py, which starts OpenBao's unix listener, then",
        "deploy-apps.py, which renders the token into Ingot's config.",
    )
    return 0
