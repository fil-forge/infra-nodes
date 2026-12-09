#!/usr/bin/env bash
# Take a base backup of this node's Postgres and push it to the backup target.
#
# WAL-G streams the data directory up as tar partitions under
# <key_prefix>postgres/<archive>/basebackups_005/, beside the WAL that
# archive_command sends to <key_prefix>postgres/<archive>/wal_005/, where the
# archive is the cluster's system identifier (scripts/host/lib/walg.sh). A
# point-in-time restore needs a base backup from before the moment it restores
# to and every WAL segment after it, so the WAL is only as useful as the newest
# base backup it follows.
#
# WAL-G runs in a container of its own, from the Postgres container's image,
# with its mounts read-only and its network, bounded to
# FILONE_POSTGRES_BACKUP_MEMORY and FILONE_POSTGRES_BACKUP_CPUS
# (postgres_base_backup in lib/walg.sh). Postgres itself is not touched beyond
# the backup's start and stop.
#
# The backup key can write, and read only the timeline history files WAL-G
# looks for under its own prefix and, once central grants it, the stop sentinel
# WAL-G v3.0.10 checks for once it has started a base backup and reserved its
# name. It cannot delete a backup or change a locked version, but a put to an
# existing key adds a newer current version (central's
# docs/decisions/2026-11-appliance-backup-target.md). The
# bucket locks each object for central's appliance_backups.retention_days, 35
# days on prod and 7 on staging once fil-forge/infra-central#588 applies, and
# then expires it, so old base backups and the WAL after them age out together.
#
# Runs from filone-postgres-backup.timer once a day. The platform deploy and
# every reconcile pass enable the timer while the node archives and disable it
# while it does not; they also start a run while the current archive has no
# base backup. Run it by hand, as root, to take one now. Runs take a lock of
# their own, so one started by hand waits for the timer's rather than
# overlapping it.
#
# A backup counts as the archive's only if the archive gained no gap while it
# ran, as far as the reconcile passes saw: no off switch, and archiving on
# throughout. With WAL missing meanwhile it may not restore. One that does not
# count fails the run, and a reconcile pass starts another once the node
# archives again.
#
# Usage:
#   scripts/host/backup-postgres.sh
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  "") ;;
  -h|--help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "unknown option: $1" ;;
esac

filone_init

if ! node_archives_wal; then
  echo "  this node does not archive Postgres's WAL (scripts/host/lib/walg.sh says what turns it on); no base backup taken"
  exit 0
fi

# Under the unit's TimeoutStartSec, which is far longer.
backup_lock_wait=600
install -d -m 0700 "$(dirname "$FILONE_POSTGRES_BACKUP_LOCK")"
exec 7>"$FILONE_POSTGRES_BACKUP_LOCK"
flock -w "$backup_lock_wait" 7 ||
  die "another Postgres base backup has run for over ${backup_lock_wait}s.
       'fuser -v $FILONE_POSTGRES_BACKUP_LOCK' names the process holding it."

walg_installed ||
  die "WAL-G ${WALG_VERSION:-(no pin in node.env)} is not installed at $(walg_binary).
       Run scripts/host/install-tools.sh."
container="$(postgres_container)" || die "could not ask Docker for the Postgres container"
[ -n "$container" ] || die "Postgres is not running, so there is nothing to back up"

# WAL-G takes a base backup with archiving off, warning only, and it would
# stamp a fresh backup that no archived WAL can be replayed onto.
state="$(postgres_archive_state "$container")" ||
  die "could not read archive_mode from Postgres"
case "$state" in
  "on f") ;;
  *" t")
    echo "  Postgres is a standby; the primary takes the base backups"
    exit 0 ;;
  *)
    die "Postgres runs with archive_mode=${state% *}, so a base backup would have no WAL to
       restore with. The deploy that applies versions.env's POSTGRES_ARCHIVE_MODE=on
       restarts it with archiving on." ;;
esac

# Render it here as well as in reconcile, so a run by hand right after a boot
# does not wait for a pass, and so the archive below is the current one.
write_walg_config
sysid="$(postgres_system_identifier "$container")" ||
  die "could not read the Postgres cluster's system identifier"
archive="$(walg_config_archive "$sysid")" ||
  die "could not read the archive from $FILONE_WALG_DIR/$sysid.json"

claim_postgres_backup ||
  die "$FILONE_WALG_DISCARD is set, so archive_command discards WAL and a base backup
       would have none to restore with. Remove it once the archive works again;
       docs/RUNBOOK.md says more."

echo "=== Postgres base backup ($FILONE_NODE, archive $archive) ==="
postgres_base_backup "$container" "$sysid" ||
  die "WAL-G could not push the base backup; its output above says why.
       scripts/host/check-backup-target.sh tests the key and the target on their own."

stamp_postgres_backup_success "$archive" ||
  die "the base backup was uploaded, but the archive gained a gap while it ran: the off
       switch, $FILONE_WALG_DISCARD, was set, or archiving was turned off. WAL it needs
       may not have been archived, so it does not count. A reconcile pass starts another
       once the node archives again; docs/RUNBOOK.md says more."
echo "=== base backup uploaded ==="
