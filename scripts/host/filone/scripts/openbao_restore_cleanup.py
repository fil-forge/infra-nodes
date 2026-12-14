"""Delete what an OpenBao restore or a restore drill left on this node, once it
runs on a restored store again:

- the openbao.damaged-* directories the damaged store was moved to before a
  restore;
- the openbao-drill-* directories simulate-openbao-loss.py created;
- the seal-token.expired-* and bao-token.rejected-* files moved aside during a
  restore.

A damaged or drill directory may hold the only copy of a store, and a drill
directory also holds the rollback.sh that puts that store back. The script
therefore refuses unless OpenBao runs unsealed on a raft directory that is not
empty, lists what it will delete, and asks the operator to type the node's
name first.

A drill's marker object sits in a staging bucket, not on the node, and is
deleted from the laptop as docs/runbook/restore-openbao-from-snapshot.md
describes.

Usage:
  scripts/host/openbao-restore-cleanup.py
"""

from __future__ import annotations

import os
import sys
from collections.abc import Callable

from filone import openbao
from filone.node import BAO_CONTAINER, BAO_TOKEN_FILE, SEAL_TOKEN_FILE, Node
from filone.system import Die, Host

# What reads the operator's answer: given the Host and the prompt, returns the
# line they typed.
LineReader = Callable[[Host, str], str]


def read_line(h: Host, prompt: str) -> str:
    """read -rp: show the prompt on stderr where stdin is a terminal, and read a line.

    Leading and trailing blanks are dropped and backslashes kept, as `read -r`
    with the default IFS does. End of input reads as the empty string.
    """
    if sys.stdin.isatty():
        h.err.write(prompt)
        h.err.flush()
    return sys.stdin.readline().removesuffix("\n").strip(" \t\n")


def _is_real_dir(h: Host, path: str) -> bool:
    """find -type d: a directory, and not a symlink to one."""
    return h.files.is_dir(path) and not os.path.islink(h.files.path(path))


def leftovers(n: Node) -> list[str]:
    """What a restore or a drill left: the find calls of the bash script, in their order.

    Each directory's entries come sorted, where find gave them in directory
    order.
    """
    h = n.h
    found = [
        f"{n.control_dir}/{name}"
        for name in h.files.listdir(n.control_dir)
        if name.startswith(("openbao.damaged-", "openbao-drill-"))
        and _is_real_dir(h, f"{n.control_dir}/{name}")
    ]
    for token_file, suffix in ((SEAL_TOKEN_FILE, ".expired-"), (BAO_TOKEN_FILE, ".rejected-")):
        directory, base = token_file.rsplit("/", 1)
        found += [
            f"{directory}/{name}"
            for name in h.files.listdir(directory)
            if name.startswith(f"{base}{suffix}")
        ]
    return found


def main(h: Host, argv: list[str], reader: LineReader | None = None) -> int:
    """reader reads the operator's answer; read_line, the terminal, by default."""
    # ${1:-}: only the first argument is looked at, as in bash.
    arg = argv[0] if argv else ""
    if arg in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if arg:
        raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    raft_dir = f"{n.control_dir}/openbao"
    if not h.files.is_dir(raft_dir) or not h.files.listdir(raft_dir):
        raise Die(
            f"{raft_dir} is empty or missing, so a directory this script deletes may hold the"
            " only copy of the store. Finish the restore, or run the drill's rollback.sh, first."
        )
    if not openbao.bao_is_unsealed(n):
        raise Die(
            f"{BAO_CONTAINER} is not running unsealed, so a directory this script deletes may"
            " hold the only working store. Finish the restore, or run the drill's rollback.sh,"
            " first."
        )

    paths = leftovers(n)
    if not paths:
        h.say(f"No restore leftovers on {n.name}.")
        return 0

    h.say(f"This deletes, on {n.name}:", *(f"  {path}" for path in paths))
    answer = (reader or read_line)(h, "Type the node name to continue: ")
    if answer != n.name:
        raise Die(f"'{answer}' is not {n.name}; nothing was deleted")

    for path in paths:
        h.files.remove_tree(path)
        h.say(f"  deleted {path}")
    return 0
