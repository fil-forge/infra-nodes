package node

// The port of walg.test.sh's cases on lib/walg.sh, and on the archive_command
// wrapper of each node that pins WAL-G. Its backup-postgres.sh cases are in
// the backuppostgres package.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

func TestWalgNoPin(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "", "")
	w.Write(w.n.MetricsDir+"/postgres-archive.prom", "")
	n := w.n
	w.run(n.RefreshWalgConfig)
	w.run(n.StampPostgresArchive)
	w.run(n.SyncPostgresBackups)
	w.run(n.RequestPostgresBackup)
	w.Check(!n.NodeHasWalg(), "is not set up to archive")
	w.Check(!w.called("^docker "), "asks Docker nothing")
	w.Check(!w.called("^systemctl "), "asks systemd nothing")
	w.Check(!w.Exists(WalgDir), "renders nothing")
	w.Check(w.Exists(n.MetricsDir+"/postgres-archive.prom"), "leaves the metrics directory as it was")
}

func TestWalgArchivingOff(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "off")
	n := w.n
	w.timerEnabled = true
	w.Write(n.MetricsDir+"/postgres-archive.prom", "")
	w.run(n.RefreshWalgConfig)
	w.Check(!w.Exists(WalgDir), "renders no config")
	w.Mkdir(WalgDir)
	w.record(lbSysid)
	w.run(n.StampPostgresArchive)
	w.Check(!w.Exists(n.MetricsDir+"/postgres-archive.prom"), "removes an earlier archive report")
	w.Check(!w.Exists(PostgresBackupRecord()), "forgets the archive's base backup, so turning it on again starts one")
	// A deploy that turns archiving off and on again between two passes
	// leaves no pass to see the gap, so the deploy forgets the base backup
	// itself.
	w.record(lbSysid)
	n.ClaimPostgresBackup()
	w.run(n.SyncPostgresBackups)
	w.Check(w.called("^systemctl disable --now filone-postgres-backup.timer"), "disables the base backup timer")
	w.Check(!w.Exists(PostgresBackupRecord()) && !w.Exists(PostgresBackupClaim()), "forgets the archive's base backup and a running one's claim")
	w.record(lbSysid)
	w.run(n.SyncPostgresBackups)
	w.Check(!w.Exists(PostgresBackupRecord()), "forgets it with the timer already disabled")
	w.Check(!w.called("^systemctl start"), "starts no base backup")
	w.Check(!w.called("^docker "), "asks Postgres nothing")
}

func TestWalgNodeVersionsEnv(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, node string }{
		{"prod's versions.env", "prod/us-east-2"},
		{"staging's versions.env", "staging/eu-central-3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := lbSetup(t, "v3.0.10", "")
			versions, err := os.ReadFile(filepath.Join(lbRepo(t), "nodes", c.node, "platform/versions.env"))
			if err != nil {
				t.Fatal(err)
			}
			nodeEnv, _ := os.ReadFile(filepath.Join(lbRepo(t), "nodes", c.node, "node.env"))
			w.Write(lbNodeDir+"/platform/versions.env", string(versions))
			w.Check(w.n.PostgresArchiveModeWanted() == "on", "turns archiving on")
			w.Check(regexp.MustCompile(`(?m)^POSTGRES_ARCHIVE_TIMEOUT=60$`).Match(versions), "and archive_timeout 60 with it")
			w.Check(regexp.MustCompile(`(?m)^WALG_SHA256=[0-9a-f]{64}$`).Match(nodeEnv),
				"%s's node.env pins WAL-G with its checksum", strings.SplitN(c.name, "'", 2)[0])
		})
	}
}

func TestWalgRenderingTheConfig(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	n := w.n
	w.Write(WalgDir+"/1234.json", "{}\n")
	status := w.run(n.WriteWalgConfig)
	w.Check(status == 0, "succeeds")
	w.Check(w.configField("WALG_S3_PREFIX") == "s3://backups-bucket/us-east-2/postgres/"+lbSysid, "archives under the cluster's system identifier")
	w.Check(w.configField("AWS_REQUEST_CHECKSUM_CALCULATION") == "WHEN_SUPPORTED", "sends a checksum with every upload")
	w.Check(w.configField("S3_ENABLE_VERSIONING") == "disabled", "never asks for the bucket's versioning")
	w.Check(w.configField("WALG_S3_CA_CERT_FILE") == "/etc/wal-g/ca-certificates.crt", "verifies the bucket against the host's CA bundle")
	w.Check(w.Read(DefaultHostCABundle) == w.Read(WalgDir+"/ca-certificates.crt"), "copies the host's CA bundle beside the config")
	w.Check(w.configField("WALG_UPLOAD_CONCURRENCY") == "", "sets no upload concurrency, which each command sets")
	w.Check(w.configField("WALG_PGP_KEY") == "", "has no encryption key")
	w.Check(w.Mode(WalgDir+"/"+lbSysid+".json") == 0o400, "is readable by its owner alone")
	w.Check(w.called("^chown 999:999 "+regexp.QuoteMeta(w.path(WalgDir+"/"+lbSysid+".json"))), "hands it to the container's postgres user")
	w.Check(!w.Exists(WalgDir+"/1234.json"), "removes another cluster's config")
	w.Check(w.Read(WalgDir+"/wal-g-version") == "v3.0.10\n", "hands archive_command the pinned WAL-G")
	archive, _ := n.WalgConfigArchive(lbSysid)
	w.Check(archive == lbSysid, "names the archive")
	w.Check(!w.called("EXAMPLESECRET"), "keeps the secret out of every argv")
}

func TestWalgNoCABundle(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	os.Remove(w.path(DefaultHostCABundle))
	status := w.run(w.n.WriteWalgConfig)
	w.Check(status != 0, "fails")
	w.Check(!w.Exists(WalgDir+"/"+lbSysid+".json"), "writes no config")
}

func TestWalgNewPinNotInstalled(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.run(w.n.WriteWalgConfig)
	w.n.Env.Set("WALG_VERSION", "v3.0.11")
	w.run(w.n.WriteWalgConfig)
	w.Check(w.Exists(WalgDir+"/"+lbSysid+".json"), "still renders the config")
	w.Check(w.Read(WalgDir+"/wal-g-version") == "v3.0.10\n", "keeps archive_command on the installed WAL-G")
	w.Check(w.said("Run scripts/host/install-tools.sh"), "says to install it")
}

func TestWalgPostgresNotRunning(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.container = ""
	w.Check(w.run(w.n.WriteWalgConfig) != 0, "fails")
	w.Check(w.run(w.n.RefreshWalgConfig) == 0, "a refresh only warns")
	w.Check(w.said("could not render WAL-G's config"), "and says so")
}

func TestWalgEncryptionKey(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.bao["pgp_public_key"] = lbPublicKey
	w.Check(w.run(w.n.WriteWalgConfig) == 0, "succeeds")
	w.Check(w.configField("WALG_PGP_KEY") == lbPublicKey+"\n", "encrypts to it")
	sum := sha256.Sum256([]byte(lbPublicKey + "\n"))
	w.Check(w.configField("WALG_S3_PREFIX") == "s3://backups-bucket/us-east-2/postgres/"+lbSysid+"-pgp-"+hex.EncodeToString(sum[:])[:16],
		"starts an archive of its own")
}

func TestWalgPrivateKeyRefused(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.run(w.n.WriteWalgConfig)
	w.bao["pgp_public_key"] = lbPrivateKey
	w.Check(w.run(w.n.WriteWalgConfig) != 0, "is refused")
	w.Check(w.said("is not one ASCII-armoured PGP public key block"), "says why")
	w.Check(w.configField("WALG_PGP_KEY") == "", "leaves the plaintext config as it was")
	found := false
	filepath.Walk(w.path(WalgDir), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			data, _ := os.ReadFile(p)
			found = found || strings.Contains(string(data), "PRIVATE")
		}
		return nil
	})
	w.Check(!found, "and writes no private key anywhere")
}

func TestWalgKeyDocumentUnreadable(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.bao["pgp_public_key"] = lbPublicKey
	w.run(w.n.WriteWalgConfig)
	// Only the JSON read fails: the field reads go on answering.
	w.baoJSONDown = true
	w.Check(w.run(w.n.WriteWalgConfig) != 0, "fails")
	w.Check(w.said("could not read the archive's encryption key"), "says why")
	w.Check(w.configField("WALG_PGP_KEY") != "", "keeps the encrypted config, not a plaintext one")
}

func TestWalgArchiverState(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.psqlArchiver = "on f 120 3 1700000100 1700000050 2 1700000000"
	w.run(w.n.StampPostgresArchive)
	w.Check(w.metric("postgres_wal_archived_total 120"), "reports the segments archived")
	w.Check(w.metric("postgres_wal_archive_failed_total 3"), "reports the failures")
	w.Check(w.metric("postgres_wal_archive_pending 2"), "reports the segments waiting")
	w.Check(w.metric("postgres_wal_archive_oldest_pending_timestamp 1700000000"), "reports when the oldest became ready")
	w.Check(w.noMetric("postgres_wal_archive_discarding_since_timestamp"), "reports no off switch")
}

func TestWalgNothingWaiting(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.psqlArchiver = "on f 120 0 1700000100 0 0 0"
	w.run(w.n.StampPostgresArchive)
	w.Check(w.noMetric("postgres_wal_archive_oldest_pending_timestamp"), "reports no oldest segment")
}

func TestWalgOffSwitch(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	n := w.n
	w.psqlArchiver = "on f 120 0 1700000100 0 0 0"
	w.Mkdir(WalgDir)
	w.record(lbSysid)
	n.ClaimPostgresBackup()
	w.Write(WalgDiscard, "")
	w.run(n.StampPostgresArchive)
	w.Check(regexp.MustCompile(`(?m)^postgres_wal_archive_discarding_since_timestamp [0-9]`).MatchString(w.Read(n.MetricsDir+"/postgres-archive.prom")),
		"reports since when it is set")
	w.Check(!w.Exists(PostgresBackupRecord()), "forgets the archive's base backup, so a new one follows")
	w.Check(!w.Exists(PostgresBackupClaim()), "and drops a running backup's claim")
	claimed := true
	w.Check(w.run(func() { claimed = n.ClaimPostgresBackup() }) == 0 && !claimed, "a backup's claim fails while it is set")
	w.timerEnabled = true
	w.run(n.WriteWalgConfig)
	w.run(n.RequestPostgresBackup)
	w.Check(!w.called("^systemctl start"), "starts no base backup while it is set")
}

func TestWalgStandby(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, row, forget string }{
		{"a standby", "on t 0 0 0 0 0 0", "forgets the archive's base backup, so a promotion starts one"},
		{"the running server has archiving off", "off f 0 0 0 0 0 0", "forgets the archive's base backup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := lbSetup(t, "v3.0.10", "on")
			w.psqlArchiver = c.row
			w.Write(w.n.MetricsDir+"/postgres-archive.prom", "")
			w.Mkdir(WalgDir)
			w.record(lbSysid)
			w.run(w.n.StampPostgresArchive)
			w.Check(!w.Exists(w.n.MetricsDir+"/postgres-archive.prom"), "reports no archive")
			w.Check(!w.Exists(PostgresBackupRecord()), "%s", c.forget)
		})
	}
}

func TestWalgPostgresDoesNotAnswer(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.Write(w.n.MetricsDir+"/postgres-archive.prom", "stale\n")
	w.Mkdir(WalgDir)
	w.record(lbSysid)
	w.Check(w.run(w.n.StampPostgresArchive) == 0, "only warns")
	w.Check(w.Read(w.n.MetricsDir+"/postgres-archive.prom") == "stale\n", "leaves the last report, whose age goes on growing")
	w.Check(w.recorded(lbSysid), "keeps the record of the base backup")
}

// Reconcile reads Postgres under the deploy lock, so a Docker daemon that has
// stopped answering must not hold those reads past their deadline. The fake
// answers a hung call as timeout's kill does; each case checks the reads went
// out under the deadline it set.
func TestWalgDockerDeadlines(t *testing.T) {
	t.Parallel()
	deadline := func(w *lbWalg, wait string) bool {
		reads := 0
		for _, l := range w.Run.Lines() {
			if strings.HasPrefix(l, "docker ") && !strings.HasPrefix(l, "docker exec -i -e BAO_ADDR") {
				return false
			}
			if strings.HasPrefix(l, "timeout -s KILL "+wait+" docker ") {
				reads++
			}
		}
		return reads > 0
	}

	t.Run("Docker not listing containers in time", func(t *testing.T) {
		t.Parallel()
		w := lbSetup(t, "v3.0.10", "on")
		w.Write(w.n.MetricsDir+"/postgres-archive.prom", "stale\n")
		w.timerEnabled = true
		w.hangs["ps"] = true
		// Every Docker call hangs, so each waits out the whole deadline.
		w.n.Env.Set("FILONE_POSTGRES_WAL_DOCKER_WAIT", "0.2")
		w.Check(w.run(w.n.StampPostgresArchive) == 0, "the archiver's state only warns")
		w.Check(w.said("could not ask Docker whether Postgres is running"), "and says why")
		w.Check(w.Read(w.n.MetricsDir+"/postgres-archive.prom") == "stale\n", "and leaves the last report")
		w.run(w.n.RefreshWalgConfig)
		w.Check(w.said("could not render WAL-G's config"), "a config refresh only warns")
		w.Check(w.run(w.n.RequestPostgresBackup) == 0, "a backup request gives up")
		w.Check(!w.called("^systemctl start"), "and starts none")
		w.Check(deadline(w, "0.2"), "each at the deadline")
	})

	t.Run("Docker not answering an exec in time", func(t *testing.T) {
		t.Parallel()
		w := lbSetup(t, "v3.0.10", "on")
		w.Write(w.n.MetricsDir+"/postgres-archive.prom", "stale\n")
		w.timerEnabled = true
		w.hangs["exec"] = true
		w.n.Env.Set("FILONE_POSTGRES_WAL_DOCKER_WAIT", "0.5")
		w.Check(w.run(w.n.StampPostgresArchive) == 0, "the archiver's state only warns")
		w.Check(w.said("could not read the WAL archiver's state"), "and says why")
		w.Check(w.Read(w.n.MetricsDir+"/postgres-archive.prom") == "stale\n", "and leaves the last report")
		w.run(w.n.RefreshWalgConfig)
		w.Check(w.said("could not render WAL-G's config"), "a config refresh only warns")
		w.run(w.n.RequestPostgresBackup)
		w.Check(!w.called("^systemctl start"), "a backup request starts none")
		w.Check(deadline(w, "0.5"), "each at the deadline")
	})

	t.Run("psql not answering in time", func(t *testing.T) {
		t.Parallel()
		w := lbSetup(t, "v3.0.10", "on")
		w.Write(w.n.MetricsDir+"/postgres-archive.prom", "stale\n")
		w.timerEnabled = true
		w.run(w.n.WriteWalgConfig)
		w.Run.Reset()
		w.hangs["psql"] = true
		w.n.Env.Set("FILONE_POSTGRES_WAL_DOCKER_WAIT", "0.5")
		w.Check(w.run(w.n.StampPostgresArchive) == 0, "the archiver's state only warns")
		w.Check(w.said("could not read the WAL archiver's state from Postgres (status 137)"), "and says why, with the status")
		w.run(w.n.RequestPostgresBackup)
		w.Check(!w.called("^systemctl start"), "a backup request, past the system identifier, starts none")
		w.Check(deadline(w, "0.5"), "each at the deadline")
	})
}

// reconcile writes the report before it fetches, so a report it cannot write
// must not end the pass.
func TestWalgReportCannotBeWritten(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	n := w.n
	w.psqlArchiver = "on f 120 0 1700000100 0 0 0"
	w.Write(n.StateDir+"/not-a-directory", "")
	n.MetricsDir = n.StateDir + "/not-a-directory/metrics"
	w.Check(w.run(n.StampPostgresArchive) == 0, "a directory that cannot be made does not end the pass")
	w.Check(w.said("could not create a file in "+n.MetricsDir), "and says why")

	// The report cannot be moved into place: a directory stands where it
	// goes, holding the last report, as a failing mv leaves the file.
	n.MetricsDir = n.StateDir + "/metrics"
	prom := n.MetricsDir + "/postgres-archive.prom"
	w.Write(prom+"/last", "stale\n")
	w.Check(w.run(n.StampPostgresArchive) == 0, "a file that cannot be moved into place does not end the pass")
	w.Check(w.said("could not write "+prom), "and says why")
	w.Check(w.Read(prom+"/last") == "stale\n", "leaves the last report")
	aside, _ := filepath.Glob(w.path(n.MetricsDir + "/.postgres-archive.*"))
	w.Check(len(aside) == 0, "and no file aside")
}

func TestWalgRecordOfTheLastBaseBackup(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.Check(PostgresBackupRecord() == "/run/fil-one/walg/basebackup-archive",
		"is on tmpfs beside the off switch, so a reboot clears it with the switch")
}

func TestWalgStampingABaseBackup(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	n := w.n
	ok := false
	stamp := func() { ok = n.StampPostgresBackupSuccess(lbSysid) }
	w.run(n.WriteWalgConfig)
	n.ClaimPostgresBackup()
	w.run(stamp)
	w.Check(ok, "succeeds with the run's claim in place")
	w.Check(w.recorded(lbSysid), "records the archive")
	w.Check(w.stamped(), "stamps its time")
	w.Check(!w.Exists(PostgresBackupClaim()), "and drops the claim")
	os.Remove(w.path(n.MetricsDir + "/postgres-backup.prom"))
	w.run(stamp)
	w.Check(!ok, "fails once a pass has dropped the claim")
	w.Check(!w.Exists(PostgresBackupRecord()), "forgetting the record")
	w.Check(!w.Exists(n.MetricsDir+"/postgres-backup.prom"), "and stamping nothing")
	w.record(lbSysid)
	n.ClaimPostgresBackup()
	w.Write(WalgDiscard, "")
	w.run(stamp)
	w.Check(!ok, "fails while the off switch is set")
	w.Check(!w.Exists(PostgresBackupRecord()) && !w.Exists(PostgresBackupClaim()), "forgetting the record and the claim")
	w.Check(!w.Exists(n.MetricsDir+"/postgres-backup.prom"), "and stamping nothing")
}

func TestWalgFirstBaseBackup(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	n := w.n
	// Every unit already on the box, as far as these cases go.
	w.Mkdir("/opt/checkout/systemd")
	w.run(n.WriteWalgConfig)
	w.run(n.SyncPostgresBackups)
	w.Check(w.called("^systemctl enable --now filone-postgres-backup.timer"), "enables the timer")
	w.Check(w.called("^systemctl start --no-block filone-postgres-backup.service"), "starts a first base backup")
	w.Run.Reset()
	w.record(lbSysid)
	w.run(n.SyncPostgresBackups)
	w.Check(!w.called("^systemctl start"), "starts none once the archive has one")
	w.bao["pgp_public_key"] = lbPublicKey
	w.run(n.WriteWalgConfig)
	w.run(n.SyncPostgresBackups)
	w.Check(w.called("^systemctl start --no-block filone-postgres-backup.service"), "starts one for a new archive")
}

func TestWalgBaseBackupAlreadyRunning(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.timerEnabled = true
	w.serviceState = "activating"
	w.run(w.n.WriteWalgConfig)
	w.run(w.n.RequestPostgresBackup)
	w.Check(!w.called("^systemctl start"), "starts no second one")
}

func TestWalgBaseBackupRunByHand(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.timerEnabled = true
	lock := w.path(PostgresBackupLock)
	w.Locks.Held = map[string]bool{lock: true}
	w.Write(PostgresBackupLock, "")
	w.run(w.n.WriteWalgConfig)
	w.run(w.n.RequestPostgresBackup)
	w.Check(!w.called("^systemctl start"), "makes a pass start none, which would wait and take a second")
	tried := false
	for _, l := range w.Locks.Waits {
		tried = tried || (l.Path == lock && l.Wait == 0)
	}
	w.Check(tried, "found from its lock")
	w.Locks.Held = nil
	w.run(w.n.RequestPostgresBackup)
	w.Check(w.called("^systemctl start --no-block filone-postgres-backup.service"), "once it is over and recorded none, a pass starts one")
}

// The unit's ExecStopPost runs flock(1) itself, so this case takes the real
// lock, held as the hand run's process holds it, through flock(2).
func TestWalgBaseBackupRunByHandRealLock(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock here")
	}
	w := lbSetup(t, "v3.0.10", "on")
	w.timerEnabled = true
	w.Locks = nil
	w.Host.Locks = &sys.FlockLocker{Clock: w.Clock}
	w.Mkdir("/run/fil-one")
	lock := w.path(PostgresBackupLock)

	// The unit's ExecStopPost, with the lock and docker moved to the case's.
	unit, err := os.ReadFile(filepath.Join(lbRepo(t), "systemd/filone-postgres-backup.service"))
	if err != nil {
		t.Fatal(err)
	}
	stopPost := ""
	for _, l := range strings.Split(string(unit), "\n") {
		if v, ok := strings.CutPrefix(l, "ExecStopPost=-"); ok {
			stopPost = v
		}
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"docker $*\" >>"+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stopPost = strings.ReplaceAll(stopPost, PostgresBackupLock, lock)
	stopPost = strings.Replace(stopPost, "/usr/bin/flock", flock, 1)
	stopPost = strings.Replace(stopPost, "/usr/bin/docker", filepath.Join(bin, "docker"), 1)
	runStopPost := func() string {
		cmd := exec.Command("sh", "-c", stopPost)
		cmd.Run()
		data, _ := os.ReadFile(calls)
		return string(data)
	}

	w.run(w.n.WriteWalgConfig)
	// This test holds the lock, as the hand run's process does.
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	w.run(w.n.RequestPostgresBackup)
	w.Check(!w.called("^systemctl start"), "makes a pass start none")
	w.Check(!strings.Contains(runStopPost(), "docker rm"), "and keeps a stopped unit from removing its container")
	f.Close()
	w.Check(strings.Contains(runStopPost(), "docker rm -f filone-postgres-backup"), "a stopped unit removes a container left behind once the lock is free")
	w.run(w.n.RequestPostgresBackup)
	w.Check(w.called("^systemctl start --no-block filone-postgres-backup.service"), "and a pass then starts a base backup")
}

func TestWalgBaseBackupUnit(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	unit, err := os.ReadFile(filepath.Join(lbRepo(t), "systemd/filone-postgres-backup.service"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(unit), "\n")
	has := func(match func(string) bool) bool {
		for _, l := range lines {
			if match(l) {
				return true
			}
		}
		return false
	}
	w.Check(has(func(l string) bool {
		return l == "ExecStopPost=-/usr/bin/flock -n "+PostgresBackupLock+" /usr/bin/docker rm -f filone-postgres-backup"
	}), "removes a container left behind only while no run holds the lock")
	w.Check(has(func(l string) bool { return strings.HasSuffix(l, "docker rm -f "+PostgresBackupContainer) }),
		"and names the container the script runs")
}

func TestWalgStandbyTimerPass(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	w.timerEnabled = true
	w.psqlState = "on t"
	w.run(w.n.WriteWalgConfig)
	w.run(w.n.RequestPostgresBackup)
	w.Check(!w.called("^systemctl start"), "starts no base backup")
}

func TestWalgBaseBackupContainer(t *testing.T) {
	t.Parallel()
	w := lbSetup(t, "v3.0.10", "on")
	status := 0
	backup := func() { status = w.n.PostgresBaseBackup("cid-postgres", lbSysid) }
	w.run(backup)
	w.Check(status == 0, "succeeds")
	w.Check(w.called("^docker rm -f filone-postgres-backup"), "removes one a killed run left")
	w.Check(w.called("^docker run .* sha256:postgres-image "), "runs the Postgres container's own image")
	w.Check(w.called("^docker run .* --volumes-from cid-postgres:ro "), "mounts what Postgres mounts, read-only")
	w.Check(w.called("^docker run .* --network container:cid-postgres .* -e PGHOST=127.0.0.1 "), "reaches Postgres on its loopback")
	w.Check(w.called("^docker run .* --user 999:999 "), "as the postgres user")
	w.Check(w.called("^docker run .* --memory 1g --memory-swap 1g "), "bounded in memory, swap included")
	w.Check(w.called("^docker run .* --cpus 2 "), "and in CPU")
	w.Check(w.called("^docker run .* -e WALG_UPLOAD_CONCURRENCY=2 "), "uploads two at a time")
	w.Check(w.called("^docker run .* --entrypoint timeout sha256:postgres-image -k 300 41400 "), "gives up inside the container")
	w.Check(w.called("^docker run .* /opt/wal-g/v3.0.10/wal-g --config /etc/wal-g/"+lbSysid+".json backup-push /var/lib/postgresql/18/docker$"),
		"pushes the data directory with the cluster's config")
	w.runStatus = 1
	w.run(backup)
	w.Check(status != 0, "passes on WAL-G's failure")
}

// The archive_command wrapper of each node that pins WAL-G, from a copy
// pointed at the case's directory in place of /etc/wal-g and /opt/wal-g, run
// by a real sh with pg_controldata stubbed. The fake WAL-G records its
// concurrency and arguments.
func TestWalgWrapper(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	repo := lbRepo(t)
	for _, nodeDir := range lbNodesPinningWalg(t) {
		node, _ := filepath.Rel(filepath.Join(repo, "nodes"), nodeDir)
		t.Run(node+"'s archive_command", func(t *testing.T) {
			t.Parallel()
			w := lbSetup(t, "v3.0.10", "on")
			wrapper := filepath.Join(nodeDir, "platform/config/postgres/wal-push.sh")
			fi, err := os.Stat(wrapper)
			w.Check(err == nil && fi.Mode()&0o111 != 0, "has a wrapper")
			compose, _ := os.ReadFile(filepath.Join(nodeDir, "platform/compose.yml"))
			w.Check(strings.Contains(string(compose), "archive_command=/usr/local/bin/filone-wal-push %p"), "compose.yml runs it")
			w.Check(regexp.MustCompile(`(?m)^ +source: /usr/local/lib/fil-one/wal-g$`).Match(compose), "compose.yml binds the installed WAL-G into Postgres")
			w.Check(regexp.MustCompile(`(?m)^ +source: /run/fil-one/walg$`).Match(compose), "and the directory its config is rendered in")
			// archive_timeout moves with the mode: 0 while it is off, so the
			// segments it would cut do not count as WAL the node wrote.
			versions, _ := os.ReadFile(filepath.Join(nodeDir, "platform/versions.env"))
			mt := ""
			for _, l := range strings.Split(string(versions), "\n") {
				for _, p := range []string{"POSTGRES_ARCHIVE_MODE=", "POSTGRES_ARCHIVE_TIMEOUT="} {
					if v, ok := strings.CutPrefix(l, p); ok {
						mt += v + " "
					}
				}
			}
			w.Check(mt == "on 60 " || mt == "off 0 ", "versions.env sets the mode and the timeout together")

			dir := t.TempDir()
			for _, d := range []string{"etc", "opt/v3.0.10", "bin", "data"} {
				os.MkdirAll(filepath.Join(dir, d), 0o755)
			}
			script, err := os.ReadFile(wrapper)
			if err != nil {
				t.Fatal(err)
			}
			s := strings.ReplaceAll(string(script), "/etc/wal-g", dir+"/etc")
			s = strings.ReplaceAll(s, "/opt/wal-g", dir+"/opt")
			os.WriteFile(filepath.Join(dir, "wal-push.sh"), []byte(s), 0o644)
			os.WriteFile(filepath.Join(dir, "bin/pg_controldata"),
				[]byte("#!/bin/sh\necho \"Database system identifier:           "+lbSysid+"\"\n"), 0o755)
			os.WriteFile(filepath.Join(dir, "opt/v3.0.10/wal-g"),
				[]byte("#!/bin/sh\necho \"$WALG_UPLOAD_CONCURRENCY $*\" >\""+dir+"/pushed\"\n"), 0o755)
			output := ""
			push := func() int {
				os.Remove(filepath.Join(dir, "pushed"))
				cmd := exec.Command(sh, filepath.Join(dir, "wal-push.sh"), "pg_wal/000000010000000000000001")
				cmd.Dir = filepath.Join(dir, "data")
				cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()
				output = string(out)
				if ee, ok := err.(*exec.ExitError); ok {
					return ee.ExitCode()
				}
				return 0
			}
			said := func(s string) bool { return strings.Contains(output, s) }

			w.Check(push() == 1, "fails, counted, with no WAL-G version yet")
			w.Check(said("no WAL-G version"), "and says so")
			os.WriteFile(filepath.Join(dir, "etc/wal-g-version"), []byte("v3.0.11\n"), 0o644)
			w.Check(push() == 1, "fails, counted, when that version is not installed")
			os.WriteFile(filepath.Join(dir, "etc/wal-g-version"), []byte("v3.0.10\n"), 0o644)
			w.Check(push() == 1, "fails, counted, with no config for this cluster")
			w.Check(said("no WAL-G config for cluster "+lbSysid), "and names the cluster")
			os.WriteFile(filepath.Join(dir, "etc", lbSysid+".json"), []byte("{}\n"), 0o644)
			w.Check(push() == 0, "pushes with the cluster's config")
			pushed, _ := os.ReadFile(filepath.Join(dir, "pushed"))
			w.Check(string(pushed) == "1 --config "+dir+"/etc/"+lbSysid+".json wal-push pg_wal/000000010000000000000001\n",
				"runs the pinned WAL-G on the segment, one upload at a time")
			os.WriteFile(filepath.Join(dir, "etc/discard-wal"), nil, 0o644)
			w.Check(push() == 0, "the off switch reports the segment archived")
			_, err = os.Stat(filepath.Join(dir, "pushed"))
			w.Check(err != nil, "without running WAL-G")
			w.Check(said("is discarded, not archived"), "and says it was discarded")
		})
	}
}
