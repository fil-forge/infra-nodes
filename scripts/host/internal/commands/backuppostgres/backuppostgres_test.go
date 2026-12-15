package backuppostgres

// The port of walg.test.sh's backup-postgres.sh cases.

import (
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// onNode runs a lib/walg.sh step on the case's node, as a script that sourced
// lib.sh and ran filone_init would.
func (f *fake) onNode(step func(n *node.Node)) {
	sys.Main(func() {
		n := node.New(f.Host)
		n.Init()
		step(n)
	})
}

func TestBackupPostgres(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.backup()
	f.Check(f.status == 0, "succeeds")
	waited := false
	for _, l := range f.Locks.Waits {
		waited = waited || (l.Path == f.Files.Path(node.PostgresBackupLock) && l.Wait == 600*time.Second)
	}
	f.Check(waited, "waits up to ten minutes for another run's lock")
	f.Check(f.Exists(node.WalgDir+"/"+sysid+".json"), "renders the config first")
	f.Check(f.called("^docker run .* backup-push "), "pushes a base backup")
	f.Check(f.recorded(sysid), "records the archive")
	f.Check(f.stamped(), "stamps its time")
	f.Check(!f.Exists(node.PostgresBackupClaim()), "leaves no claim behind")
	f.Check(f.Exists(node.PostgresBackupLock), "holds the lock in the run directory")
	f.Check(!f.Locks.Taken(f.Files.Path(node.PostgresBackupLock)), "and lets it go when it ends")
}

func TestBackupPostgresAfterAFailedRun(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.runStatus = 1
	f.backup()
	f.Check(f.status != 0, "the failed run fails")
	f.Check(f.Exists(node.PostgresBackupClaim()), "leaving its claim")
	f.runStatus = 0
	f.backup()
	f.Check(f.status == 0, "the next run succeeds")
	f.Check(f.recorded(sysid), "and records the archive")
}

func TestBackupPostgresNodeDoesNotArchive(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "off")
	f.backup()
	f.Check(f.status == 0, "succeeds")
	f.Check(f.said("does not archive"), "says why it took none")
	f.Check(!f.called("^docker "), "asks Docker nothing")
}

func TestBackupPostgresLockHeld(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.Locks.Held = map[string]bool{f.Files.Path(node.PostgresBackupLock): true}
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(f.said("fuser -v"), "and says what to look at")
	f.Check(!f.called("^docker run"), "pushes nothing")
}

func TestBackupPostgresOffSwitchSet(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.Write(node.WalgDiscard, "")
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(f.said("discard-wal is set"), "says why")
	f.Check(!f.called("^docker run"), "pushes nothing")
}

func TestBackupPostgresStandby(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.psqlState = "on t"
	f.backup()
	f.Check(f.status == 0, "succeeds")
	f.Check(f.said("Postgres is a standby"), "says the primary takes them")
	f.Check(!f.called("^docker run"), "pushes nothing")
	f.Check(!f.Exists(metrics+"/postgres-backup.prom"), "stamps nothing")
}

func TestBackupPostgresServerArchivingOff(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.psqlState = "off f"
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(f.said("archive_mode=off"), "says so")
	f.Check(!f.called("^docker run"), "pushes nothing")
}

func TestBackupPostgresWalgFails(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.runStatus = 1
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(!f.Exists(node.PostgresBackupRecord()), "records nothing")
	f.Check(!f.Exists(metrics+"/postgres-backup.prom"), "stamps nothing")
}

func TestBackupPostgresOffSwitchSetWhileItRuns(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.onNode(func(n *node.Node) { n.WriteWalgConfig() })
	f.Write(node.PostgresBackupRecord(), sysid+"\n")
	f.duringRun = func() { f.Write(node.WalgDiscard, "") }
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(f.said("the archive gained a gap while it ran"), "says the backup does not count")
	f.Check(!f.Exists(node.PostgresBackupRecord()), "forgets the earlier base backup")
	f.Check(!f.Exists(metrics+"/postgres-backup.prom"), "stamps nothing")
}

func TestBackupPostgresPassFindsTheSwitch(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.psqlArchiver = "on f 120 0 1700000100 0 0 0"
	f.passSeesSwitchDuringRun()
	f.backup()
	f.Check(f.status != 0, "fails")
	f.Check(!f.Exists(node.WalgDiscard), "with the switch clear again")
	f.Check(!f.Exists(node.PostgresBackupRecord()), "records nothing")
	f.Check(!f.Exists(metrics+"/postgres-backup.prom"), "stamps nothing")
	f.timerEnabled = true
	f.Run.Reset()
	f.onNode(func(n *node.Node) { n.RequestPostgresBackup() })
	f.Check(f.called("^systemctl start --no-block filone-postgres-backup.service"), "and the next pass starts another")
}

func TestBackupPostgresUsage(t *testing.T) {
	t.Parallel()
	f := setup(t, "v3.0.10", "on")
	f.status = sys.Main(func() { Main(f.Host, []string{"--help"}) })
	f.Check(f.status == 0 && f.Output.String() == usage, "prints its usage")
	f.Output.Reset()
	f.status = sys.Main(func() { Main(f.Host, []string{"--now"}) })
	f.Check(f.status == 1 && f.Output.String() == "ERROR: unknown option: --now\n", "refuses an unknown option")
}
