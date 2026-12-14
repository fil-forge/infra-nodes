"""Validate and reload the host-owned Caddy configuration for the staging node.

Does nothing unless node.conf sets FILONE_HOST_CADDY=true. A command that
fails stops the script with that command's exit status, as `set -e` did.
"""

from __future__ import annotations

from filone import node as node_mod
from filone.system import PASS, Die, Host

CADDYFILE = "/root/storacha/caddy/Caddyfile"


def have_command(h: Host, name: str) -> bool:
    """`command -v name`: whether an executable file of that name is on PATH."""
    for directory in h.env.get("PATH", "").split(":"):
        path = f"{directory or '.'}/{name}"
        if h.files.is_file(path) and (h.files.mode(path) or 0) & 0o111:
            return True
    return False


def main(h: Host, argv: list[str]) -> int:
    n = node_mod.load(h)

    if (n.get("FILONE_HOST_CADDY") or "false") != "true":
        return 0

    if not h.files.is_readable(CADDYFILE):
        raise Die(f"host Caddyfile is missing: {CADDYFILE}")
    if not have_command(h, "caddy"):
        raise Die("caddy is not installed on the host")

    for command in (
        ("caddy", "validate", "--config", h.files.path(CADDYFILE), "--adapter", "caddyfile"),
        ("systemctl", "reload", "caddy-guppy"),
    ):
        result = h.run(*command, stdout=PASS, stderr=PASS)
        if not result.ok:
            return result.status
    h.say("host Caddy validated and caddy-guppy reloaded")
    return 0
