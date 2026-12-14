"""Take a raft snapshot of this node's OpenBao and push it to the backup target.

The snapshot goes up as OpenBao writes it. OpenBao encrypts every value before
it reaches raft, and central's appliance-unseal-<region> key wraps the root
key, so a snapshot cannot be read without the unseal key held at central.
Storage paths (mount paths, policy names, secret names) stay in plaintext.

Each snapshot goes to <key_prefix>openbao/<UTC timestamp>.snap under its own
key. The node's backup key can put but not read or delete. The bucket keeps
versions and locks each one in compliance mode, so a put to a key that already
exists adds a version and leaves the earlier one in place. Central sets how
long a snapshot is kept, as appliance_backups.retention_days in the stage's
platform config: 35 days on prod and 7 on staging, as
fil-forge/infra-central#588 sets it, after which the bucket expires it. A
staging snapshot taken before that change applied keeps its 35-day lock.

Runs from filone-openbao-snapshot.timer once a day, and from
request_openbao_snapshot after anything writes to OpenBao. Run it by hand, as
root, to take one now. It takes no deploy lock: deploys that hold the lock
start it, and it reads OpenBao without changing the checkout or the node.
Runs take a lock of their own instead, so one started by hand or by
provision-backups.py waits for the timer's rather than overlapping it.

Usage:
  scripts/host/snapshot-openbao.py
"""

from __future__ import annotations

import contextlib
import os
import signal
import threading
import time
from collections.abc import Generator

from filone import lib, openbao
from filone import node as node_mod
from filone.node import BAO_SOCKET_DIR
from filone.system import Die, Host, LockTimeout

SNAPSHOT_LOCK = "/run/fil-one/openbao-snapshot.lock"
# Under the unit's TimeoutStartSec, so a run that times out waiting dies here
# and sets the marker for a retry, rather than being killed by systemd. A test
# sets it shorter.
SNAPSHOT_LOCK_WAIT: float = 300


def main(h: Host, argv: list[str]) -> int:
    first = argv[0] if argv else ""
    if first in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if first:
        raise Die(f"unknown option: {first}")

    n = node_mod.load(h)

    if not node_mod.node_takes_backups(n):
        h.say(f"  {n.node_dir}/node.env sets FILONE_TAKES_BACKUPS=false; no snapshot taken")
        return 0

    # The pending marker is claimed before the snapshot is read: renamed, so a
    # write that lands while this run uploads leaves a new marker this run
    # never touches. A claim left by a run that was killed is taken over, since
    # this snapshot covers that write too. Any run that fails, the daily ones
    # included, puts the marker back, so the next reconcile pass retries within
    # five minutes. bash did this in an EXIT trap, which also ran when systemd
    # stopped the script with SIGTERM; _terminate_as_interrupt keeps that.
    claimed = f"{n.state_dir}/openbao-snapshot-claimed"
    host_file: list[str] = []
    succeeded = False
    try:
        with _terminate_as_interrupt():
            _snapshot(n, host_file)
        succeeded = True
    finally:
        for path in host_file:
            h.files.remove(path)
        if succeeded:
            h.files.remove(claimed)
        else:
            openbao.mark_openbao_written(n)
        h.locks.release(SNAPSHOT_LOCK)
    return 0


def _snapshot(n: node_mod.Node, host_file: list[str]) -> None:
    """The run itself. Appends the snapshot's host path to host_file for main to remove."""
    h = n.h
    pending = f"{n.state_dir}/openbao-snapshot-pending"
    claimed = f"{n.state_dir}/openbao-snapshot-claimed"

    # One run at a time, since every run claims the same marker. A run that
    # finished cleanly while another held a newer claim would delete that
    # claim, and the write behind it would never be retried. Held until the
    # script exits, and inherited by the commands it runs, as bash's fd 8 was.
    h.files.install_dir(os.path.dirname(SNAPSHOT_LOCK), 0o700)
    try:
        h.locks.take(SNAPSHOT_LOCK, SNAPSHOT_LOCK_WAIT)
    except LockTimeout:
        raise Die(
            f"another OpenBao snapshot has run for over {_seconds(SNAPSHOT_LOCK_WAIT)}s.\n"
            f"       'fuser -v {SNAPSHOT_LOCK}' names the process holding it."
        ) from None

    if not openbao.bao_is_unsealed(n):
        raise Die(
            "OpenBao is sealed, so there is nothing to snapshot.\n"
            f"       'docker logs {node_mod.BAO_CONTAINER}' says why."
        )

    if h.files.exists(pending):
        h.files.rename(pending, claimed)

    target = lib.load_backup_target(n)

    timestamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime(h.clock()))
    snapshot_name = f"raft-{timestamp}.snap"
    # The socket directory is the one host path the container writes to that
    # is a tmpfs, so the snapshot never touches a disk on this host.
    path = f"{BAO_SOCKET_DIR}/{snapshot_name}"
    host_file.append(path)

    h.say(f"=== OpenBao snapshot ({n.name}) ===")
    if not openbao.bao(
        n,
        "operator",
        "raft",
        "snapshot",
        "save",
        f"/openbao/logs/{snapshot_name}",
        stdout="devnull",
        stderr="pass",
    ).ok:
        raise Die(
            "OpenBao refused the snapshot. A host token minted before snapshots existed\n"
            "       holds the filone-deploy policy, which does not allow it: run\n"
            "       scripts/host/provision-host-token.py with the root token from 1Password."
        )
    if not h.files.is_nonempty(path):
        raise Die(f"OpenBao reported a snapshot, but {path} is empty or missing")

    object_key = f"{target.key_prefix}openbao/{timestamp}.snap"
    size = os.path.getsize(h.files.path(path))
    h.say(f"  uploading {size} bytes to s3://{target.bucket}/{object_key}")

    put = lib.s3_put_file(h, target, path, object_key, "application/octet-stream")
    access_key_id, bucket = target.access_key_id, target.bucket
    del target

    if not put.ok:
        if put.error.startswith("InvalidAccessKeyId"):
            raise Die(
                f"S3 does not know access key {access_key_id}: {put.error}\n"
                "       Central deleted it, most likely by reissuing the backup key:"
                " claim the new\n"
                "       one with scripts/host/provision-backups.py --replace."
            )
        raise Die(
            f"S3 answered HTTP {put.status} ({put.error or 'no error code'}) to the put to\n"
            f"       s3://{bucket}/{object_key}. scripts/host/check-backup-target.py tests\n"
            "       the key and the target on their own."
        )

    openbao.stamp_openbao_snapshot_success(n)
    h.say("=== snapshot uploaded ===")


def _seconds(value: float) -> str:
    """A wait as bash printed ${snapshot_lock_wait}: 300, not 300.0."""
    return str(int(value)) if float(value).is_integer() else str(value)


@contextlib.contextmanager
def _terminate_as_interrupt() -> Generator[None]:
    """Turn SIGTERM into KeyboardInterrupt while the block runs.

    bash ran its EXIT trap when systemd stopped it with SIGTERM, as the unit's
    TimeoutStartSec does, so a killed run still set the marker for a retry.
    Python's default SIGTERM ends the process with no cleanup at all. Only in
    the main thread, the one place a handler can be set.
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
