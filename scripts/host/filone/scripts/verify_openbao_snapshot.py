"""Check that an OpenBao snapshot restores, unseals and holds this node's
identities, without touching the node's own OpenBao.

Restores the snapshot into a throwaway OpenBao container, filone-openbao-verify,
started from the node's pinned image with the node's own bao.hcl and seal
token. The container's storage is a scratch directory on the /run tmpfs and it
publishes no ports. It unseals through central exactly as the node's OpenBao
would after a restore, so a snapshot that passes here restores on the node.

Then asks for the root token from 1Password that was valid when the snapshot
was taken, and compares each Piri's and Ingot's DID in the snapshot with the one
the node's OpenBao holds. Exits non-zero when an identity differs or is
missing from the snapshot, because a restore from it would lose that identity.

Runs while the node keeps serving: it never stops a container, touches the
live store or the timers, or uploads anything. The throwaway container, its
scratch directory and the copy of the seal token are removed on exit, whether
the check passed, failed or was interrupted. The snapshot file is left for the
operator to delete.

Usage:
  scripts/host/verify-openbao-snapshot.py <snapshot file>
"""

from __future__ import annotations

import contextlib
import random
import signal
import string
import threading
from collections.abc import Generator

from filone import lib, openbao
from filone import node as node_mod
from filone.node import BAO_MOUNT, SEAL_TOKEN_FILE, Node
from filone.system import Die, Host

VERIFY_CONTAINER = "filone-openbao-verify"


def main(h: Host, argv: list[str]) -> int:
    first = argv[0] if argv else ""
    if not first:
        raise Die("usage: verify-openbao-snapshot.py <snapshot file>")
    if first in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    snapshot = first

    n = node_mod.load(h)
    # bao() below reads the node's own OpenBao with the host token; an
    # inherited BAO_TOKEN would take its place.
    h.env.pop("BAO_TOKEN", None)

    if not h.files.is_nonempty(snapshot):
        raise Die(f"{snapshot} is missing or empty")
    if not h.files.is_readable(SEAL_TOKEN_FILE):
        raise Die(f"no seal token at {SEAL_TOKEN_FILE}")
    if not openbao.bao_is_unsealed(n):
        raise Die("the node's OpenBao is sealed, and this check compares the snapshot against it")

    versions = f"{n.node_dir}/platform/versions.env"
    # sed -n 's/^OPENBAO_IMAGE=//p', read through $(...). bash stopped on sed's
    # own error when the file was missing; this says what it looked for.
    image = "\n".join(
        line[len("OPENBAO_IMAGE=") :]
        for line in h.files.read_or(versions).split("\n")
        if line.startswith("OPENBAO_IMAGE=")
    ).rstrip("\n")
    if not image:
        raise Die(f"no OPENBAO_IMAGE in {versions}")

    # Only a container Docker says exists stops the check; bash's `if
    # container_exists` went on when Docker did not answer, and so does this.
    if lib.container_exists(h, VERIFY_CONTAINER) == 0:
        raise Die(
            f"{VERIFY_CONTAINER} already exists. Another check is running, or one was killed\n"
            f"       before it could clean up; 'docker rm -f {VERIFY_CONTAINER}' removes it."
        )

    # Not under BAO_SOCKET_DIR: the throwaway server puts its unix listener at
    # /openbao/logs/api.sock, and that directory holds the node's own.
    scratch = _make_scratch(h)
    try:
        with _terminate_as_interrupt():
            _verify(n, snapshot, image, scratch)
    finally:
        h.run("docker", "rm", "-f", VERIFY_CONTAINER, stdout="devnull", stderr="devnull")
        h.files.remove_tree(scratch)
    return 0


def _verify(n: Node, snapshot: str, image: str, scratch: str) -> None:
    h = n.h
    h.files.make_dirs(f"{scratch}/file")
    h.files.make_dirs(f"{scratch}/logs")
    mode = (h.files.mode(snapshot) or 0o644) & 0o755
    h.files.copy(snapshot, f"{scratch}/logs/verify.snap", mode)

    # Through an env file rather than `-e`, which would put the seal token in
    # docker's argv.
    seal_token = h.files.read_text(SEAL_TOKEN_FILE).rstrip("\n")
    h.files.write(f"{scratch}/seal.env", f"VAULT_TRANSIT_SEAL_TOKEN={seal_token}\n", 0o400)
    del seal_token

    h.say(f"=== verify OpenBao snapshot ({n.name}) ===")
    h.say(f"[1/3] Starting {VERIFY_CONTAINER} from {image}")
    # The same bao.hcl as the node's OpenBao. Its raft node_id has to match the
    # one recorded in the snapshot, and its seal stanza names the transit key
    # that unwraps the snapshot's root key. Run as root, as compose.yml runs
    # the node's.
    path = h.files.path
    bao_hcl = path(f"{n.node_dir}/platform/config/openbao/bao.hcl")
    if not h.run(
        "docker",
        "run",
        "-d",
        "--name",
        VERIFY_CONTAINER,
        "--user",
        "0:0",
        "--env-file",
        path(f"{scratch}/seal.env"),
        "--volume",
        f"{bao_hcl}:/etc/openbao/bao.hcl:ro",
        "--volume",
        f"{path(scratch)}/file:/openbao/file",
        "--volume",
        f"{path(scratch)}/logs:/openbao/logs",
        "--memory",
        "512m",
        "--cpus",
        "1",
        image,
        "server",
        "-config=/etc/openbao/bao.hcl",
        stdout="devnull",
        stderr="pass",
    ).ok:
        raise Die(f"could not start {VERIFY_CONTAINER}")
    openbao.wait_for_bao(h, VERIFY_CONTAINER)
    if openbao.bao_is_initialised(n, VERIFY_CONTAINER):
        raise Die(f"{VERIFY_CONTAINER} came up initialised on an empty scratch directory")

    h.say(f"[2/3] Restoring {snapshot}")
    openbao.restore_bao_snapshot(n, VERIFY_CONTAINER, "verify.snap")
    h.say("  restored and unsealed")

    h.say("[3/3] Comparing identities with the node's OpenBao")
    h.say("  paste the root token from 1Password (not echoed):")
    # Looked up at call time, so a test can replace openbao.read_secret. bash's
    # `read` stopped the script, with no message, on end of input; this reads
    # that as no token given.
    root_token = openbao.read_secret(h, "root token: ")
    h.say("")
    if not root_token:
        raise Die("no root token given")
    token_status = openbao.bao_rejects_token(n, VERIFY_CONTAINER, root_token)
    if token_status == 0:
        raise Die(
            "the restored store rejects that root token. It takes the root token that\n"
            "       was valid when the snapshot was taken. A snapshot older than a rotation of\n"
            "       the root token takes the earlier one, which 1Password keeps in an item of\n"
            "       its own; docs/runbook/replace-openbao-root-token.md says which."
        )
    if token_status != 1:
        raise Die(
            "could not ask the restored store about the root token; "
            f"'docker logs {VERIFY_CONTAINER}'\n"
            "       may say why, until this script exits and removes it."
        )

    mismatches = 0
    missing = 0
    for name in [*lib.piri_services(n), "ingot"]:
        if not openbao.bao_has(n, name, "did"):
            h.say(f"  {name}: the node's OpenBao holds no DID for it; skipped")
            continue
        live_did = openbao.bao_get(n, name, "did")

        result = openbao.bao_in(
            n,
            VERIFY_CONTAINER,
            "kv",
            "get",
            f"-mount={BAO_MOUNT}",
            "-field=did",
            name,
            token=root_token,
            stderr="devnull",
        )
        if not result.ok:
            h.say(f"  {name}: MISSING from the snapshot. A restore would lose this identity.")
            missing += 1
            continue
        snapshot_did = result.out

        if snapshot_did == live_did:
            h.say(f"  {name}: {live_did}")
        else:
            h.say(f"  {name}: MISMATCH. The node holds {live_did}, the snapshot {snapshot_did}")
            mismatches += 1
    del root_token

    if mismatches != 0:
        raise Die(f"{mismatches} identities in the snapshot differ from the node's")
    if missing != 0:
        raise Die(
            f"the snapshot restores and unseals, but lacks {missing} of the node's identities"
        )
    h.say("=== the snapshot restores, unseals and holds the node's identities ===")


def _make_scratch(h: Host) -> str:
    """mktemp -d /run/fil-one/openbao-verify.XXXXXX: a new directory, 0700."""
    alphabet = string.ascii_letters + string.digits
    while True:
        path = f"/run/fil-one/openbao-verify.{''.join(random.choices(alphabet, k=6))}"
        if not h.files.exists(path):
            h.files.install_dir(path, 0o700)
            return path


@contextlib.contextmanager
def _terminate_as_interrupt() -> Generator[None]:
    """Turn SIGTERM into KeyboardInterrupt while the block runs.

    bash trapped INT and TERM as `exit 130`, so its EXIT trap removed the
    throwaway container and the copy of the seal token either way. Python's
    default SIGTERM ends the process with no cleanup at all. Only in the main
    thread, the one place a handler can be set.
    """
    if threading.current_thread() is not threading.main_thread():
        yield
        return

    def interrupt(signum: int, frame: object) -> None:
        raise KeyboardInterrupt

    previous = signal.signal(signal.SIGTERM, interrupt)
    try:
        yield
    finally:
        signal.signal(signal.SIGTERM, previous)
