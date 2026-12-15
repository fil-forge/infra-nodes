"""Take a base backup of this node's Postgres and push it to the backup target.

WAL-G streams the data directory up as tar partitions under
<key_prefix>postgres/<archive>/basebackups_005/, beside the WAL that
archive_command sends to <key_prefix>postgres/<archive>/wal_005/, where the
archive is the cluster's system identifier (scripts/host/filone/walg.py). A
point-in-time restore needs a base backup from before the moment it restores
to and every WAL segment after it, so the WAL is only as useful as the newest
base backup it follows.

WAL-G runs in a container of its own, from the Postgres container's image,
with its mounts read-only and its network, bounded to
POSTGRES_BACKUP_MEMORY and POSTGRES_BACKUP_CPUS
(postgres_base_backup in filone/walg.py). Postgres itself is not touched beyond
the backup's start and stop.

The backup key can write, and read only the timeline history files WAL-G looks
for under its own prefix and, once central grants it, the stop sentinel WAL-G
v3.0.10 checks for once it has started a base backup and reserved its name. It
cannot delete a backup or change a locked version, but a put to an existing
key adds a newer current version (central's
docs/decisions/2026-11-appliance-backup-target.md). The bucket locks each
object for central's appliance_backups.retention_days, 35 days on prod and 7
on staging, and then expires it, so old base backups and the WAL after them
age out together.

Runs from filone-postgres-backup.timer once a day. The platform deploy and
every reconcile pass enable the timer while the node archives and disable it
while it does not; they also start a run while the current archive has no
base backup. Run it by hand, as root, to take one now. Runs take a lock of
their own, so one started by hand waits for the timer's rather than
overlapping it.

A backup counts as the archive's only if the archive gained no gap while it
ran, as far as the reconcile passes and platform deploys saw: no off switch,
and archiving on throughout. With WAL missing meanwhile it may not restore. One that does not
count fails the run, and a reconcile pass starts another once the node
archives again.

Usage:
  scripts/host/backup-postgres.py
"""

from __future__ import annotations

import os

from filone import node as node_mod
from filone import walg
from filone.system import Die, Host, LockTimeout

# Under the unit's TimeoutStartSec, which is far longer.
BACKUP_LOCK_WAIT = 600


def main(h: Host, argv: list[str]) -> int:
    first = argv[0] if argv else ""
    if first in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if first:
        raise Die(f"unknown option: {first}")

    n = node_mod.load(h)

    if not walg.node_archives_wal(n):
        h.say(
            "  this node does not archive Postgres's WAL (scripts/host/filone/walg.py says what "
            "turns it on); no base backup taken"
        )
        return 0

    h.files.install_dir(os.path.dirname(walg.POSTGRES_BACKUP_LOCK), 0o700)
    # Held until the script exits, and inherited by the commands it runs but
    # the docker client of the backup itself (postgres_base_backup).
    try:
        h.locks.take(walg.POSTGRES_BACKUP_LOCK, BACKUP_LOCK_WAIT)
    except LockTimeout:
        raise Die(
            f"another Postgres base backup has run for over {BACKUP_LOCK_WAIT}s.\n"
            f"       'fuser -v {walg.POSTGRES_BACKUP_LOCK}' names the process holding it."
        ) from None

    if not walg.walg_installed(n):
        version = n.var("WALG_VERSION") or "(no pin in node.env)"
        raise Die(
            f"WAL-G {version} is not installed at {walg.walg_binary(n)}.\n"
            "       Run scripts/host/install-tools.py."
        )
    container = walg.postgres_container(h)
    if container is None:
        raise Die("could not ask Docker for the Postgres container")
    if not container:
        raise Die("Postgres is not running, so there is nothing to back up")

    # WAL-G takes a base backup with archiving off, warning only, and it would
    # stamp a fresh backup that no archived WAL can be replayed onto.
    state = walg.postgres_archive_state(h, container)
    if state is None:
        raise Die("could not read archive_mode from Postgres")
    if state != "on f":
        if state.endswith(" t"):
            h.say("  Postgres is a standby; the primary takes the base backups")
            return 0
        # ${state% *}: all but the last space and what follows it.
        mode = state.rsplit(" ", 1)[0] if " " in state else state
        raise Die(
            f"Postgres runs with archive_mode={mode}, so a base backup would have no WAL to\n"
            "       restore with. The deploy that applies versions.env's POSTGRES_ARCHIVE_MODE=on\n"
            "       restarts it with archiving on."
        )

    # Render it here as well as in reconcile, so a run by hand right after a
    # boot does not wait for a pass, and so the archive below is the current
    # one.
    walg.write_walg_config(n)
    sysid = walg.postgres_system_identifier(h, container)
    if sysid is None:
        raise Die("could not read the Postgres cluster's system identifier")
    archive = walg.walg_config_archive(h, sysid)
    if archive is None:
        raise Die(f"could not read the archive from {walg.WALG_DIR}/{sysid}.json")

    if not walg.claim_postgres_backup(h):
        raise Die(
            f"{walg.WALG_DISCARD} is set, so archive_command discards WAL and a base backup\n"
            "       would have none to restore with. Remove it once the archive works again;\n"
            "       docs/RUNBOOK.md says more."
        )

    h.say(f"=== Postgres base backup ({n.name}, archive {archive}) ===")
    if not walg.postgres_base_backup(n, container, sysid):
        raise Die(
            "WAL-G could not push the base backup; its output above says why.\n"
            "       scripts/host/check-backup-target.py tests the key and the target on their own."
        )

    if not walg.stamp_postgres_backup_success(n, archive):
        raise Die(
            "the base backup was uploaded, but the archive gained a gap while it ran: the off\n"
            f"       switch, {walg.WALG_DISCARD}, was set, or archiving was turned off. "
            "WAL it needs\n"
            "       may not have been archived, so it does not count. "
            "A reconcile pass starts another\n"
            "       once the node archives again; docs/RUNBOOK.md says more."
        )
    h.say("=== base backup uploaded ===")
    return 0
