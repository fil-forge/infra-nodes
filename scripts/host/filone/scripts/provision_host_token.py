"""Give this node a new host token: the OpenBao token every deploy, reconcile
pass and snapshot runs as, under the filone-host policy.

provision-platform.py mints one on a new node. Run this by hand, by an
operator in an SSM session, on a node that holds a token from before the
policy covered snapshots (its policy is filone-deploy, and the snapshot job
says so), to rotate the token, or after a restore from a snapshot older than
the token's 72-hour period.

It needs the root token, because writing a policy and minting an orphan token
are both outside what the host token is granted.

Safe to re-run. The new token replaces the old one in /etc/fil-one/bao-token
before the old one is revoked, and the filone-deploy policy is deleted.

Usage:
  scripts/host/provision-host-token.py
"""

from __future__ import annotations

from filone import node, openbao
from filone.node import Node
from filone.system import Die, Host


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the root token; openbao.read_secret, the terminal, by default."""
    # ${1:-}: only the first argument is looked at, as in bash.
    arg = argv[0] if argv else ""
    if arg in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if arg:
        raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    h.say(
        f"=== provision host token ({n.name}) ===",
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
        node.take_deploy_lock(n)
        openbao.provision_host_token(n)
    finally:
        h.env.pop("BAO_TOKEN", None)

    # Back under the new host token, which is what renews and what the snapshot
    # job reads with. The renewal proves the file holds a token OpenBao accepts.
    openbao.renew_bao_token(n)
    openbao.request_openbao_snapshot(n)

    h.say("", "=== host token provisioned ===")
    return 0
