// Package backuppostgres is the port of backup-postgres.sh: take a base backup
// of this node's Postgres and push it to the backup target.
package backuppostgres

import (
	"errors"
	"io"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "backup-postgres"

// usage is the script's header comment, which -h prints.
const usage = `Take a base backup of this node's Postgres and push it to the backup target.

WAL-G streams the data directory up as tar partitions under
<key_prefix>postgres/<archive>/basebackups_005/, beside the WAL that
archive_command sends to <key_prefix>postgres/<archive>/wal_005/, where the
archive is the cluster's system identifier (scripts/host/lib/walg.sh). A
point-in-time restore needs a base backup from before the moment it restores
to and every WAL segment after it, so the WAL is only as useful as the newest
base backup it follows.

WAL-G runs in a container of its own, from the Postgres container's image,
with its mounts read-only and its network, bounded to
FILONE_POSTGRES_BACKUP_MEMORY and FILONE_POSTGRES_BACKUP_CPUS
(postgres_base_backup in lib/walg.sh). Postgres itself is not touched beyond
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
  scripts/host/backup-postgres.sh
`

// backupLockWait is how long a run waits for another's lock: under the unit's
// TimeoutStartSec, which is far longer.
const backupLockWait = 600 * time.Second

// Main runs backup-postgres.
//
// WAL-G streams the data directory up as tar partitions under
// <key_prefix>postgres/<archive>/basebackups_005/, beside the WAL that
// archive_command sends to <key_prefix>postgres/<archive>/wal_005/, where the
// archive is the cluster's system identifier (node.WalgArchiveName). Runs take
// a lock of their own, so one started by hand waits for the timer's rather
// than overlapping it. A backup counts as the archive's only if the archive
// gained no gap while it ran, as far as the reconcile passes and platform
// deploys saw: no off switch, and archiving on throughout.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	if len(args) > 0 {
		switch args[0] {
		case "":
		case "-h", "--help":
			io.WriteString(h.Stdout, usage)
			h.Exit(0)
		default:
			n.Die("unknown option: %s", args[0])
		}
	}

	n.Init()

	if !n.NodeArchivesWAL() {
		n.Say("  this node does not archive Postgres's WAL (scripts/host/lib/walg.sh says what turns it on); no base backup taken")
		h.Exit(0)
	}

	lockDir := "/run/fil-one"
	if err := h.Files.InstallDir(lockDir, 0o700); err != nil {
		n.Die("could not create %s: %v", lockDir, err)
	}
	// The file exists, as `exec 7>` left it, whether or not the lock is
	// taken.
	if err := h.Files.Touch(node.PostgresBackupLock); err != nil {
		n.Die("could not open %s: %v", node.PostgresBackupLock, err)
	}
	unlock, err := h.Locks.Lock(h.Files.Path(node.PostgresBackupLock), backupLockWait)
	if err != nil {
		if errors.Is(err, sys.ErrLocked) {
			n.Die("another Postgres base backup has run for over %ds.\n       'fuser -v %s' names the process holding it.",
				int(backupLockWait/time.Second), node.PostgresBackupLock)
		}
		n.Die("could not open %s: %v", node.PostgresBackupLock, err)
	}
	defer unlock()

	if !n.WalgInstalled() {
		n.Die("WAL-G %s is not installed at %s.\n       Run scripts/host/install-tools.sh.",
			h.Env.Default("WALG_VERSION", "(no pin in node.env)"), n.WalgBinary())
	}
	container, ok := n.PostgresContainer()
	if !ok {
		n.Die("could not ask Docker for the Postgres container")
	}
	if container == "" {
		n.Die("Postgres is not running, so there is nothing to back up")
	}

	// WAL-G takes a base backup with archiving off, warning only, and it
	// would stamp a fresh backup that no archived WAL can be replayed onto.
	state, ok := n.PostgresArchiveState(container)
	if !ok {
		n.Die("could not read archive_mode from Postgres")
	}
	switch {
	case state == "on f":
	case len(state) >= 2 && state[len(state)-2:] == " t":
		n.Say("  Postgres is a standby; the primary takes the base backups")
		h.Exit(0)
	default:
		n.Die(`Postgres runs with archive_mode=%s, so a base backup would have no WAL to
       restore with. The deploy that applies versions.env's POSTGRES_ARCHIVE_MODE=on
       restarts it with archiving on.`, sys.TrimSuffixShortest(state, " "))
	}

	// Rendered here as well as in reconcile, so a run by hand right after a
	// boot does not wait for a pass, and so the archive below is the current
	// one.
	n.WriteWalgConfig()
	sysid, ok := n.PostgresSystemIdentifier(container)
	if !ok {
		n.Die("could not read the Postgres cluster's system identifier")
	}
	archive, ok := n.WalgConfigArchive(sysid)
	if !ok {
		n.Die("could not read the archive from %s/%s.json", node.WalgDir, sysid)
	}

	if !n.ClaimPostgresBackup() {
		n.Die(`%s is set, so archive_command discards WAL and a base backup
       would have none to restore with. Remove it once the archive works again;
       docs/RUNBOOK.md says more.`, node.WalgDiscard)
	}

	n.Say("=== Postgres base backup (%s, archive %s) ===", n.Name, archive)
	if n.PostgresBaseBackup(container, sysid) != 0 {
		n.Die(`WAL-G could not push the base backup; its output above says why.
       scripts/host/check-backup-target.sh tests the key and the target on their own.`)
	}

	if !n.StampPostgresBackupSuccess(archive) {
		n.Die(`the base backup was uploaded, but the archive gained a gap while it ran: the off
       switch, %s, was set, or archiving was turned off. WAL it needs
       may not have been archived, so it does not count. A reconcile pass starts another
       once the node archives again; docs/RUNBOOK.md says more.`, node.WalgDiscard)
	}
	n.Say("=== base backup uploaded ===")
}
