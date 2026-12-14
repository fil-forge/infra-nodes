"""Install the tools pinned in the node's node.env: ucantool and cast for the
identity tooling, and WAL-G on a node that pins it.

Run by provision-platform.py, and directly for a version bump: upgrading a
tool is a new pin merged to this repository and a re-run of this script,
never a replaced instance. Each binary is fetched from a pinned release and
checksum-verified, and an installed copy that already matches its pin is
left alone, so re-runs are cheap and offline-safe.

Key generation uses ucantool and cast. WAL-G runs inside the Postgres
container and the base backup's, which mount the directory each version is
installed under. The deploy scripts never call this, so the unattended
reconcile path gains no dependency on GitHub releases. Until this has run
for a new WAL-G pin, archive_command goes on running the version before it,
or, on a node archiving for the first time, fails, and the archive alert
fires; the deploys carry on.
"""

from __future__ import annotations

import hashlib
import os
import re

from filone import walg
from filone.node import Node
from filone.system import DEVNULL, PASS, Die, Host, Result


class _Exit(Exception):
    """Stop with a command's status and no message of our own, as `set -e` did."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def main(h: Host, argv: list[str]) -> int:
    n = Node.load(h)
    try:
        install_tools(n)
    except _Exit as stop:
        return stop.status
    return 0


def install_tools(n: Node) -> None:
    h = n.h
    h.say(f"=== install tools ({n.name}) ===")

    machine = h.run("uname", "-m", stderr=PASS).out
    if machine == "x86_64":
        host_platform = "linux_amd64"
    elif machine in ("aarch64", "arm64"):
        host_platform = "linux_arm64"
    else:
        raise Die(f"unsupported host architecture '{machine}'; expected x86_64 or aarch64")

    target = n.var("TARGET_PLATFORM")
    if target != host_platform:
        raise Die(
            f"node target platform '{target or 'unset'}' does not match host platform "
            f"'{host_platform}'"
        )

    h.say(f"  target platform: {target}")

    # Only cast. forge, anvil and chisel are a compiler and two test tools that
    # this node has no use for.
    foundry = n.var("FOUNDRY_VERSION")
    install_from_archive(
        n,
        "cast",
        foundry,
        n.var("FOUNDRY_SHA256"),
        f"https://github.com/foundry-rs/foundry/releases/download/{foundry}/"
        f"foundry_{foundry}_{target}.tar.gz",
        "cast",
    )
    _check(h.run("cast", "--version", stdout=PASS, stderr=PASS))

    # The release tag carries a leading v; the asset name does not.
    ucantool = n.var("UCANTOOL_VERSION")
    install_from_archive(
        n,
        "ucantool",
        ucantool,
        n.var("UCANTOOL_SHA256"),
        f"https://github.com/fil-forge/ucantool/releases/download/{ucantool}/"
        f"ucantool_{ucantool.removeprefix('v')}_{target}.tar.gz",
        "ucantool",
    )
    _check(h.run("ucantool", "--help", stdout=DEVNULL, stderr=PASS))

    # WAL-G publishes its Postgres builds by Ubuntu release and by architecture,
    # with aarch64 where the node says arm64. Each version goes in a directory
    # of its own; the earlier ones stay, and are removed by hand once nothing
    # runs them (docs/RUNBOOK.md).
    if walg.node_has_walg(n):
        version = n.var("WALG_VERSION")
        asset = "wal-g-pg-22.04-" + ("aarch64" if target == "linux_arm64" else "amd64")
        install_from_archive(
            n,
            "wal-g",
            version,
            n.var("WALG_SHA256"),
            f"https://github.com/wal-g/wal-g/releases/download/{version}/{asset}.tar.gz",
            asset,
            walg.walg_binary(n),
        )
        _check(h.run(h.files.path(walg.walg_binary(n)), "--version", stdout=PASS, stderr=PASS))

    h.say("=== tools installed ===")


def install_from_archive(
    n: Node,
    name: str,
    version: str,
    sha256: str,
    url: str,
    member: str,
    path: str | None = None,
) -> None:
    """Install one binary from a release archive, unless its pin is already installed.

    The pinned checksums cover the release archives, not the extracted
    binaries, so a version-and-platform stamp next to each binary records
    which pin installed it. path is where the binary goes,
    /usr/local/bin/<name> unless given.
    """
    h = n.h
    path = path or f"/usr/local/bin/{name}"
    stamp = f"/etc/fil-one/{name}.version"
    expected_stamp = f"{version} {n.var('TARGET_PLATFORM')}"

    if not version or not sha256:
        raise Die(f"no {name} pin: set its version and sha256 in nodes/{n.name}/node.env")

    mode = h.files.mode(path)
    if mode is not None and mode & 0o111 and h.files.read_or(stamp).rstrip("\n") == expected_stamp:
        h.say(f"  {name} already at {expected_stamp}")
        return

    made = h.run("mktemp", "-d", stderr=PASS)
    _check(made)
    tmp = made.out
    try:
        archive = f"{tmp}/archive.tar.gz"
        h.say(f"  fetching {name} {version}")
        _check(h.run("curl", "-fsSL", "-o", h.files.path(archive), url, stdout=PASS, stderr=PASS))
        _verify_sha256(h, archive, sha256)
        _check(
            h.run(
                "tar",
                "-xzf",
                h.files.path(archive),
                "-C",
                h.files.path(tmp),
                member,
                stdout=PASS,
                stderr=PASS,
            )
        )
        # install -D -m 0755: the missing parents at 0755, the binary at 0755.
        _make_parents(h, os.path.dirname(path))
        h.files.write(path, h.files.read_bytes(f"{tmp}/{member}"), 0o755)
        h.files.write(stamp, f"{expected_stamp}\n", 0o644)
    finally:
        h.files.remove_tree(tmp)


def _verify_sha256(h: Host, path: str, sha256: str) -> None:
    """`echo "<sha256>  <path>" | sha256sum -c -`, its output and exit status included."""
    if not re.fullmatch(r"[0-9a-fA-F]{64}", sha256):
        h.warn("sha256sum: -: no properly formatted checksum lines found")
        raise _Exit(1)
    digest = hashlib.sha256(h.files.read_bytes(path)).hexdigest()
    if digest != sha256.lower():
        h.say(f"{path}: FAILED")
        h.warn("sha256sum: WARNING: 1 computed checksum did NOT match")
        raise _Exit(1)
    h.say(f"{path}: OK")


def _make_parents(h: Host, directory: str) -> None:
    missing: list[str] = []
    while directory not in ("", "/") and not h.files.exists(directory):
        missing.append(directory)
        directory = os.path.dirname(directory)
    for each in reversed(missing):
        h.files.install_dir(each, 0o755)


def _check(result: Result) -> None:
    if not result.ok:
        raise _Exit(result.status)
