"""Renew the token this node's OpenBao unseals with.

Runs daily from filone-seal-token-renew.timer. OpenBao renews this token itself
while it is running, through the lifetime watcher on its transit seal, so this
covers the window where the box is up and that watcher is not: a container
stopped for debugging, or one crash-looping after a bad deploy, for longer than
the token's period. Let the period lapse and the node cannot unseal, which
needs an operator and a new token from central.

Renewing needs no local OpenBao: the token is central's, so this is one HTTPS
call from the host to central. Unsealing is the operation that needs the local
server, which is why a stopped one cannot keep its own token alive.

A box that is off renews nothing either way. It comes back to a live token for
as long as it was off for less than the period, and to a dead one after that.

The daily run also finds a revoked token on the day it is revoked, rather than
at the next restart, when the node would already be unable to unseal.
"""

from __future__ import annotations

import json

from filone import openbao
from filone.node import SEAL_TOKEN_FILE, Node
from filone.system import PASS, Die, Host


def lease_duration(body: str) -> str:
    """auth.lease_duration of a renewal's body as python3's print showed it, else "unknown"."""
    try:
        value = json.loads(body)["auth"]["lease_duration"]
    # The bash one-liner fell back on any failure at all.
    except Exception:
        return "unknown"
    # print(value), read back through $(...).
    return str(value).rstrip("\n")


def main(h: Host, argv: list[str]) -> int:
    """Arguments are ignored, as the bash script ignored them."""
    n = Node.load(h)

    if not h.files.is_readable(SEAL_TOKEN_FILE):
        raise Die(f"no seal token at {SEAL_TOKEN_FILE}")

    central_addr = openbao.central_seal_addr(n)

    # curl puts --header values in its own argv, where anything on the host
    # that can read /proc can take the token while the request is in flight,
    # so the header goes in on stdin.
    token = h.files.read_text(SEAL_TOKEN_FILE).rstrip("\n")
    result = h.run(
        "curl",
        "-sS",
        "--max-time",
        "30",
        # A literal backslash-n: curl's own -w format turns it into a newline.
        "-w",
        "\\n%{http_code}",
        "--header",
        "@-",
        "--request",
        "POST",
        f"{central_addr}/v1/auth/token/renew-self",
        input=f"X-Vault-Token: {token}\n",
        stderr=PASS,
    )
    del token
    if not result.ok:
        # set -e and pipefail stopped the bash script here with curl's status,
        # after curl's own message and nothing else.
        return result.status

    # tail -1 and sed '$d' of $(...)'s output.
    lines = result.out.split("\n")
    status = lines[-1]
    body = "\n".join(lines[:-1]).rstrip("\n")

    if status == "200":
        h.say(f"seal token renewed at {central_addr}, {lease_duration(body)}s remaining")
        return 0
    if status == "403":
        # The kill lever, seen from this end. A revoked token is a deliberate
        # act at central, and the node keeps running until something restarts
        # OpenBao.
        raise Die(
            "central refused to renew the seal token (403). It has been revoked or has expired.\n"
            "       This node cannot unseal after its next restart until an operator mints a"
            " new token."
        )
    raise Die(f"renewing the seal token failed with HTTP {status}: {body}")
