"""Restore this node's OpenBao from a raft snapshot, into an empty raft
directory.

For a node whose OpenBao store is lost: the control storage failed, the raft
directory is corrupt, or the host was rebuilt. Restores the store and nothing
else. provision-platform.py, run next, brings back what lives outside it: the
host token, a snapshot of the restored store, Ingot's region-key token, and
the platform.

The snapshot file has to be in /run/fil-one/bao, the tmpfs mounted into the
OpenBao container as /openbao/logs, so it never lands on a disk on this host.
It is deleted once the restore succeeds. The raft directory has to be empty or
missing, unless --move-aside-damaged-store is given: the store in it then moves
to openbao.damaged-<UTC timestamp> next to it, once OpenBao has stopped.
openbao-restore-cleanup.py deletes it once the node checks out. Nothing here
deletes a store.

What it does, in order:
  1. Disables the reconcile, snapshot and seal-token-renew timers. It never
     re-enables them, so a half-restored node takes no snapshot and no deploy.
  2. Stops the apps and the OpenBao container, and moves the damaged store
     aside when asked to.
  3. Claims a seal token from central when none is on disk. This one prompt
     is the only one, and it comes only after an outage of 72 hours or more,
     or on a rebuilt host.
  4. Starts OpenBao on the empty directory, initialises a throwaway store,
     restores the snapshot over it and waits until the snapshot's store is
     unsealed. The throwaway store's credentials are never printed.
  5. Moves aside a host token the restored store rejects, so
     provision-platform.py mints a new one.

Uploads nothing: the first snapshot of the restored store is the one
provision-platform.py takes, once the host token works again.

Usage:
  scripts/host/restore-openbao.py [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>
"""

from __future__ import annotations

import os
import time

from filone import lib, openbao
from filone.node import BAO_CONTAINER, BAO_SOCKET_DIR, BAO_TOKEN_FILE, SEAL_TOKEN_FILE, Node
from filone.system import Die, Host

USAGE = "usage: restore-openbao.py [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>"


def _stamp(h: Host) -> str:
    """`date -u +%Y%m%dT%H%M%SZ`"""
    return time.strftime("%Y%m%dT%H%M%SZ", time.gmtime(h.clock()))


def _realpath(h: Host, path: str) -> str | None:
    """realpath -e: the canonical path of something that exists, named as the node names it."""
    real = os.path.realpath(h.files.path(path))
    if not path or not os.path.exists(real):
        return None
    if h.files.root == "/":
        return real
    root = os.path.realpath(h.files.root)
    if real == root:
        return "/"
    if real.startswith(root + "/"):
        return real[len(root) :]
    return real


def _has_entries(h: Host, directory: str) -> bool:
    """[ -d dir ] && find dir -mindepth 1 -print -quit prints something."""
    return h.files.is_dir(directory) and bool(h.files.listdir(directory))


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the seal token's wrapping token; openbao.read_secret by default."""
    move_aside = False
    args = list(argv)
    while args:
        arg = args[0]
        if arg == "--move-aside-damaged-store":
            move_aside = True
            args = args[1:]
        elif arg in ("-h", "--help"):
            h.write_out(__doc__ or "")
            return 0
        elif arg.startswith("-"):
            raise Die(f"unknown option: {arg}")
        else:
            break
    if len(args) != 1:
        raise Die(USAGE)

    n = Node.load(h)
    # bao() prefers BAO_TOKEN over the host token file, and step 5 asks whether
    # the file's token works.
    h.env.pop("BAO_TOKEN", None)

    snapshot = _realpath(h, args[0])
    if snapshot is None:
        raise Die(f"{args[0]} does not exist")
    if snapshot.rsplit("/", 1)[0] != BAO_SOCKET_DIR:
        raise Die(
            f"{snapshot} is not in {BAO_SOCKET_DIR}. Stream the snapshot there: it is\n"
            "       the tmpfs mounted into the OpenBao container, so the file stays off this\n"
            "       host's disks and OpenBao can read it."
        )
    if not h.files.is_nonempty(snapshot):
        raise Die(f"{snapshot} is empty")
    snapshot_name = snapshot.rsplit("/", 1)[1]

    raft_dir = f"{n.control_dir}/openbao"
    damaged_store = False
    if _has_entries(h, raft_dir):
        damaged_store = True
        if not move_aside:
            # ls -la >&2
            h.err.write(h.run("ls", "-la", h.files.path(raft_dir), stderr="pass").stdout)
            raise Die(
                f"{raft_dir} holds a store already. If it is the damaged one this restore\n"
                "       replaces, run again with --move-aside-damaged-store."
            )

    h.say(f"=== restore OpenBao ({n.name}) ===")

    h.say("[1/5] Pausing the timers")
    if not openbao.pause_node_timers(n):
        h.say("  none was enabled")

    h.say("[2/5] Stopping the apps and OpenBao")
    if not lib.stop_apps(n):
        h.say("  no app container was running")
    if lib.container_running(h, BAO_CONTAINER):
        h.say(f"  stopping {BAO_CONTAINER}")
        if not h.run("docker", "stop", BAO_CONTAINER, stdout="devnull", stderr="pass").ok:
            raise Die(f"could not stop {BAO_CONTAINER}")
    if damaged_store:
        damaged_dir = f"{raft_dir}.damaged-{_stamp(h)}"
        openbao.move_bao_store_aside(n, damaged_dir)
        h.say(f"  moved the damaged store to {damaged_dir}")
    if not h.files.is_dir(raft_dir):
        h.files.install_dir(raft_dir, 0o700)

    if not h.files.is_readable(SEAL_TOKEN_FILE):
        h.say(f"[3/5] Claiming a seal token from {openbao.central_seal_addr(n)}")
        h.say(
            "",
            "  Central runs 'make mint-appliance-credentials' in infra-central with",
            "  MINT_ARGS=--reissue-unseal-token and hands back a wrapping token. Paste it",
            "  here; it is not echoed. Exchanging it spends it, and what comes back is",
            "  stored 0400 root.",
        )
        openbao.claim_seal_token(n, reader)
    else:
        h.say("[3/5] Seal token already present")

    h.say(f"[4/5] Restoring {snapshot_name}")
    openbao.start_openbao(n)
    if openbao.bao_is_initialised(n):
        raise Die(f"{BAO_CONTAINER} reports an initialised store on the empty {raft_dir}")

    # From the init inside restore_bao_snapshot until the snapshot's store
    # answers, the raft directory holds either a throwaway store whose root
    # token nobody has or a restored store that has not unsealed. Neither is
    # worth keeping, and a re-run refuses a directory that is not empty, so a
    # failure in between empties it again. It was empty when this run started.
    # Bash's EXIT trap ran on any non-zero exit, an interrupt included.
    try:
        openbao.restore_bao_snapshot(n, BAO_CONTAINER, snapshot_name)
    except BaseException:
        h.run("docker", "stop", BAO_CONTAINER, stdout="devnull", stderr="devnull")
        for name in h.files.listdir(raft_dir):
            h.files.remove_tree(f"{raft_dir}/{name}")
        h.warn(f"  emptied {raft_dir} again, so a re-run starts from the same state")
        raise
    h.files.remove(snapshot)
    h.say(f"  restored and unsealed; {snapshot_name} deleted")

    h.say("[5/5] Checking the host token")
    if not h.files.is_readable(BAO_TOKEN_FILE):
        h.say("  no host token on disk; provision-platform.py mints one")
    else:
        token = h.files.read_text(BAO_TOKEN_FILE).rstrip("\n")
        token_status = openbao.bao_rejects_token(n, BAO_CONTAINER, token)
        del token
        if token_status == 0:
            # Rejected because it lapsed during the outage, or because a store
            # newer than the snapshot minted it.
            rejected = f"{BAO_TOKEN_FILE}.rejected-{_stamp(h)}"
            h.files.rename(BAO_TOKEN_FILE, rejected)
            h.say(
                f"  the restored store rejects the host token on disk; moved it to {rejected},",
                "  and provision-platform.py mints a new one",
            )
        elif token_status == 1:
            h.say("  the restored store accepts the host token on disk")
        else:
            raise Die(
                "could not ask the restored store about the host token on disk. The store\n"
                f"       is restored and unsealed; check 'docker logs {BAO_CONTAINER}', then\n"
                "       run provision-platform.py. If the token turns out to be rejected, move\n"
                f"       {BAO_TOKEN_FILE} aside first so it mints a new one."
            )

    h.say(
        "",
        "=== OpenBao restored ===",
        "Next: provision-platform.py. It asks for the root token from 1Password, and",
        "enables the snapshot timer. filone-reconcile.timer and",
        "filone-seal-token-renew.timer stay disabled until the node checks out.",
    )
    return 0
