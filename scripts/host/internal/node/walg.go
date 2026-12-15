package node

// The port of lib/walg.sh, the Postgres WAL archive: WAL-G sends every WAL
// segment, from Postgres's archive_command, and a daily base backup, from a
// container of its own, to the backup bucket.
//
// Two settings turn it on, and a node with neither gets nothing from this
// file: no file, no timer, no query.
//
//	WALG_VERSION and WALG_SHA256 in node.env  pin WAL-G; install-tools.sh
//	                                          installs it. NodeHasWalg.
//	POSTGRES_ARCHIVE_MODE=on in               starts Postgres with archiving
//	platform/versions.env                     on. NodeArchivesWAL.
//
// docs/decisions/2026-12-postgres-wal-archive.md says why it is built this way.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand"
	"regexp"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

const (
	// PostgresUID is the postgres user of the Postgres image, which
	// archive_command and the base backup run as, and so the owner of WAL-G's
	// config.
	PostgresUID = 999

	// WalgDir is a directory on tmpfs that compose.yml binds into the Postgres
	// container whole, as /etc/wal-g. It holds:
	//
	//	<system identifier>.json  WAL-G's config for the cluster with that
	//	                          identifier, with the backup key in it
	//	wal-g-version             the WAL-G version archive_command runs
	//	discard-wal               the off switch, set by hand; see below
	//	basebackup-archive        the archive the last good base backup went to,
	//	                          and basebackup-running, a run's claim on it;
	//	                          see PostgresBackupRecord
	//	ca-certificates.crt       a copy of the host's CA bundle, which WAL-G
	//	                          verifies the bucket's certificate against: the
	//	                          Postgres image ships no CA certificates
	//
	// A directory rather than a file, and one Docker may create: tmpfs is
	// empty after a reboot and Postgres has to start before a reconcile pass
	// renders the config again. A missing config only fails archive_command,
	// which Postgres retries, keeping the segment in pg_wal.
	WalgDir = "/run/fil-one/walg"

	// WalgDiscard is the off switch. While this file exists, archive_command
	// reports every segment archived without uploading it, so pg_wal stops
	// growing and the archive gains a gap. For an archive that is failing
	// faster than it can be fixed and a control volume that would fill first;
	// docs/RUNBOOK.md says when to use it. On tmpfs, so a reboot clears it.
	WalgDiscard = WalgDir + "/discard-wal"

	// WalgLib is where install-tools.sh installs each pinned WAL-G, as
	// <version>/wal-g, and which compose.yml binds into the Postgres container
	// as /opt/wal-g.
	WalgLib = "/usr/local/lib/fil-one/wal-g"

	// DefaultHostCABundle is the host's CA bundle, copied into WalgDir for
	// WAL-G. The Postgres image has no ca-certificates package, so without it
	// every upload fails with "x509: certificate signed by unknown
	// authority". FILONE_HOST_CA_BUNDLE moves it.
	DefaultHostCABundle = "/etc/ssl/certs/ca-certificates.crt"

	PostgresBackupService = "filone-postgres-backup.service"
	PostgresBackupTimer   = "filone-postgres-backup.timer"

	// PostgresBackupLock is held by every base backup run while it runs,
	// whether the timer, a reconcile pass or a person started it. The unit's
	// ExecStopPost names it too.
	PostgresBackupLock = "/run/fil-one/postgres-backup.lock"

	// The base backup runs in a container of its own, so that its memory and
	// CPU are bounded apart from Postgres's. In the Docker test of WAL-G
	// v3.0.10 on a 4.9 GB cluster, its peak resident memory was 170 to 230 MiB
	// at an upload concurrency of 1 or 2 and 310 MiB at 16, and 2 took 18 to
	// 22 seconds against 25 to 26 at 1. The cgroup limit counts page cache
	// too, which the kernel reclaims under it.
	PostgresBackupContainer   = "filone-postgres-backup"
	PostgresBackupConcurrency = "2"
	PostgresBackupMemory      = "1g"
	PostgresBackupCPUs        = "2"

	// DefaultPostgresWALDockerWait is how long each Docker call that reads
	// Postgres waits, in seconds, unless FILONE_POSTGRES_WAL_DOCKER_WAIT says
	// otherwise.
	DefaultPostgresWALDockerWait = "20"
)

// hostCABundle is FILONE_HOST_CA_BUNDLE.
func (n *Node) hostCABundle() string {
	return n.Env.Default("FILONE_HOST_CA_BUNDLE", DefaultHostCABundle)
}

// NodeHasWalg is node_has_walg: whether this node is set up to archive: it
// takes backups and pins WAL-G. Everything here returns straight away on a
// node that is not.
func (n *Node) NodeHasWalg() bool {
	return n.NodeTakesBackups() && n.Getenv("WALG_VERSION") != ""
}

// PostgresArchiveModeWanted is postgres_archive_mode_wanted: the archive_mode
// the node's platform/versions.env starts Postgres with, which compose.yml
// interpolates from the same line. Unquoted, as the file writes it.
func (n *Node) PostgresArchiveModeWanted() string {
	data, err := n.Files.Read(n.NodeDir + "/platform/versions.env")
	if err != nil {
		return ""
	}
	value := ""
	for _, line := range sys.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, "POSTGRES_ARCHIVE_MODE="); ok {
			value = v
		}
	}
	return value
}

// NodeArchivesWAL is node_archives_wal: whether this node archives: it is set
// up to, and versions.env turns archiving on. What the running Postgres does
// can lag behind until the deploy that applies the change has restarted it.
func (n *Node) NodeArchivesWAL() bool {
	return n.NodeHasWalg() && n.PostgresArchiveModeWanted() == "on"
}

// WalgBinary is walg_binary: the host's path to the WAL-G of the node's pin.
func (n *Node) WalgBinary() string {
	return WalgLib + "/" + n.Getenv("WALG_VERSION") + "/wal-g"
}

// WalgInstalled is walg_installed: whether the WAL-G of the node's pin is
// installed. The deploys only warn when it is not: archive_command then
// fails, keeping every segment in pg_wal, and the archive alert fires, while
// the platform and the apps carry on. install-tools.sh installs it; the
// deploys never download anything.
func (n *Node) WalgInstalled() bool {
	if n.Getenv("WALG_VERSION") == "" {
		return false
	}
	// [ -x ] as root: a directory, or a file with any execute bit.
	fi, err := n.Files.Stat(n.WalgBinary())
	return err == nil && (fi.IsDir() || fi.Mode().Perm()&0o111 != 0)
}

// WarnUnlessWalgInstalled is warn_unless_walg_installed.
func (n *Node) WarnUnlessWalgInstalled() {
	if n.WalgInstalled() {
		return
	}
	n.Say("  WARNING: WAL-G %s is not installed at %s, so Postgres cannot archive WAL. Run scripts/host/install-tools.sh.",
		n.Env.Default("WALG_VERSION", "(no pin in node.env)"), n.WalgBinary())
}

// postgresDocker is postgres_docker: docker, killed after
// FILONE_POSTGRES_WAL_DOCKER_WAIT seconds, for the short reads of Postgres
// below. Reconcile makes some of them before it fetches, so a Docker daemon
// that has stopped answering must not hold the pass up ahead of its checkout
// update. Elsewhere, a deploy or a base backup, a read that runs out fails as
// any other failed read does.
func (n *Node) postgresDocker(args ...string) []string {
	wait := n.Env.Default("FILONE_POSTGRES_WAL_DOCKER_WAIT", DefaultPostgresWALDockerWait)
	return append([]string{"timeout", "-s", "KILL", wait, "docker"}, args...)
}

// PostgresContainer is postgres_container: the ID of the platform project's
// running Postgres container, found by its Compose labels as
// stamp_postgres_wal finds it. Empty when none runs; ok false when Docker
// cannot be asked or does not answer in time.
func (n *Node) PostgresContainer() (string, bool) {
	ids, ok := n.OutOK(n.postgresDocker("ps", "-q", "--filter", "label=com.docker.compose.project=filone-platform",
		"--filter", "label=com.docker.compose.service=postgres")...)
	if !ok {
		return "", false
	}
	return sys.TrimSuffixLongest(ids, "\n"), true
}

var sysidPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

// PostgresSystemIdentifier is postgres_system_identifier: the system
// identifier of the cluster in the given Postgres container: initdb picks it,
// and it stays with the cluster for life, through restarts, restores and a
// standby's promotion. Read with pg_controldata, from the data directory the
// image names in PGDATA, so it answers while the server is starting too, as
// archive_command's wrapper reads it.
func (n *Node) PostgresSystemIdentifier(container string) (string, bool) {
	r := n.Cmd(n.postgresDocker("exec", "-e", "LC_ALL=C", container, "sh", "-c", `pg_controldata -D "$PGDATA"`)...)
	if !r.OK() {
		return "", false
	}
	var found []string
	for _, line := range sys.Lines(string(r.Stdout)) {
		if rest, ok := strings.CutPrefix(line, "Database system identifier:"); ok {
			found = append(found, strings.TrimLeft(rest, " "))
		}
	}
	sysid := sys.TrimNewlines(strings.Join(found, "\n"))
	if !sysidPattern.MatchString(sysid) {
		return "", false
	}
	return sysid, true
}

// LoadWalgPgpKey is load_walg_pgp_key: the public key WAL-G encrypts to, from
// the optional pgp_public_key field of filone/backup-target: empty when the
// field is absent. ok is false when OpenBao cannot be read, so that a failed
// read is never taken for an absent key and the archive never falls back to
// plaintext. Refuses anything but one ASCII-armoured public key block: WAL-G
// would take a private key just as well, and the node must never hold one.
//
// Not set anywhere yet. Encryption waits on the overwrite check WAL-G makes on
// a timeline history file, which reads the existing file back and so needs the
// private key; the decision record says what breaks.
func (n *Node) LoadWalgPgpKey() (string, bool) {
	r := n.baoLoud(nil, "kv", "get", "-mount="+BaoMount, "-format=json", BackupPath)
	if !r.OK() {
		return "", false
	}
	// The document holds the backup key too, so it is parsed here, never
	// handed to another process.
	key, ok := pgpKeyOf(r.Out())
	if !ok {
		return "", false
	}
	if key == "" {
		return "", true
	}

	lines := sys.Lines(key + "\n")
	first, last := "", ""
	begins := 0
	for _, l := range lines {
		if l != "" {
			if first == "" {
				first = l
			}
			last = l
		}
		if strings.Contains(l, "-----BEGIN ") {
			begins++
		}
	}
	if first != "-----BEGIN PGP PUBLIC KEY BLOCK-----" || last != "-----END PGP PUBLIC KEY BLOCK-----" ||
		begins != 1 || strings.Contains(key, "PRIVATE") {
		n.Warn("  %s/%s#pgp_public_key is not one ASCII-armoured PGP public key block", BaoMount, BackupPath)
		return "", false
	}
	return key, true
}

// pgpKeyOf is the Python load_walg_pgp_key ran on `bao kv get -format=json`:
// data.data.pgp_public_key, or empty when it is absent. The value is the
// variable $(...) assigned, trailing newlines stripped.
func pgpKeyOf(doc string) (string, bool) {
	v, ok := pyLoad([]byte(doc))
	if !ok {
		return "", false
	}
	for _, k := range []string{"data", "data"} {
		obj, isObj := v.(map[string]any)
		if !isObj {
			return "", false
		}
		if v, ok = obj[k]; !ok {
			return "", false
		}
	}
	obj, isObj := v.(map[string]any)
	if !isObj {
		return "", false
	}
	field, has := obj["pgp_public_key"]
	if !has {
		return "", true
	}
	s, ok := pyStr(field)
	if !ok {
		return "", false
	}
	return sys.TrimNewlines(s), true
}

// WalgArchiveName is walg_archive_name: the archive a cluster's WAL and base
// backups go to, under the key prefix's postgres/: its system identifier, and
// with encryption also the first 16 hex digits of the public key's SHA-256. A
// new key or a switch to encryption starts a new archive, with a base backup
// of its own, rather than mixing segments a restore would need two keys, or
// none, to read.
func WalgArchiveName(sysid, key string) string {
	if key == "" {
		return sysid
	}
	sum := sha256.Sum256([]byte(key + "\n"))
	return sysid + "-pgp-" + hex.EncodeToString(sum[:])[:16]
}

// WalgConfigArchive is walg_config_archive: the archive the rendered config
// for a cluster writes to, from its WALG_S3_PREFIX; ok false when there is
// none.
func (n *Node) WalgConfigArchive(sysid string) (string, bool) {
	data, err := n.Files.Read(WalgDir + "/" + sysid + ".json")
	if err != nil {
		return "", false
	}
	v, ok := pyLoad(data)
	if !ok {
		return "", false
	}
	obj, isObj := v.(map[string]any)
	if !isObj {
		return "", false
	}
	prefix, isString := obj["WALG_S3_PREFIX"].(string)
	if !isString {
		return "", false
	}
	prefix = strings.TrimRight(prefix, "/")
	i := strings.LastIndex(prefix, "/")
	if i < 0 {
		return "", false
	}
	return sys.TrimNewlines(prefix[i+1:]), true
}

// RenderWalgConfig is the Python write_walg_config ran: WAL-G's config as
// JSON, from the backup target and the archive, without the trailing newline
// the command substitution stripped. The values arrive as the lines Python
// read from stdin, so a value with a newline in it shifts the ones after it
// as it did there.
func RenderWalgConfig(t BackupTarget, archive, pgpKey string) string {
	input := strings.Join([]string{t.Bucket, t.KeyPrefix, archive, t.AWSRegion, t.AccessKeyID, t.SecretAccessKey, pgpKey}, "\n") + "\n"
	lines := strings.Split(input, "\n")
	bucket, prefix, archive, region, keyID, secret := lines[0], lines[1], lines[2], lines[3], lines[4], lines[5]
	key := pyStrip(strings.Join(lines[6:], "\n"))
	config := map[string]string{
		"WALG_S3_PREFIX":        "s3://" + bucket + "/" + prefix + "postgres/" + archive,
		"AWS_REGION":            region,
		"AWS_ACCESS_KEY_ID":     keyID,
		"AWS_SECRET_ACCESS_KEY": secret,
		// A CRC32 checksum on every PUT and part, which Object Lock on the
		// bucket requires in place of Content-MD5. The SDK default today,
		// pinned so a later default cannot drop it.
		"AWS_REQUEST_CHECKSUM_CALCULATION": "WHEN_SUPPORTED",
		// List current versions only. Left unset, WAL-G first asks whether the
		// bucket keeps versions, which the key may not ask, and a refusal has
		// the same effect.
		"S3_ENABLE_VERSIONING": "disabled",
		// The CA bundle of the host, copied beside this config: the image has
		// none.
		"WALG_S3_CA_CERT_FILE": "/etc/wal-g/ca-certificates.crt",
	}
	if key != "" {
		config["WALG_PGP_KEY"] = key + "\n"
	}
	keys := make([]string, 0, len(config))
	for k := range config {
		keys = append(keys, k)
	}
	return pyDumpObject(keys, config, true)
}

// WriteWalgConfig is write_walg_config: render WAL-G's config from
// filone/backup-target, where provision-backups.sh stored the key and its
// target, into the tmpfs directory compose.yml binds, and the WAL-G version
// archive_command runs beside it. The archive goes under the key prefix's
// postgres/, the place central's writer policy gives it, in a directory
// WalgArchiveName names. A cluster initialised again, on a node rebuilt after
// losing its control volume, starts its WAL at the same segment names as the
// one before it; under one prefix its uploads would become the current
// versions of the old cluster's segments, and a restore of the old cluster
// would read them. The file is named for the identifier too, and
// archive_command (config/postgres/wal-push.sh in the node's platform) reads
// the one named for the cluster it runs, so a config left from an earlier
// cluster is never used for a later one. Configs of other clusters are
// removed. Readable by the container's postgres user alone.
//
// The config holds the storage settings only. Each command's upload
// concurrency is set where it runs: 1 for archive_command, so that WAL-G
// uploads no segments in the background, which it would check for an earlier
// copy by reading them back while it pushes a timeline history file, and the
// key may not read them; PostgresBackupConcurrency for the base backup.
func (n *Node) WriteWalgConfig() {
	container, ok := n.PostgresContainer()
	if !ok {
		n.Die("could not ask Docker for the Postgres container")
	}
	if container == "" {
		n.Die(`Postgres is not running, so its cluster's system identifier,
       which names its archive, cannot be read`)
	}
	sysid, ok := n.PostgresSystemIdentifier(container)
	if !ok {
		n.Die("could not read the Postgres cluster's system identifier, which names its archive")
	}
	target := n.LoadBackupTarget()
	pgpKey, ok := n.LoadWalgPgpKey()
	if !ok {
		n.Die("could not read the archive's encryption key from OpenBao")
	}
	archive := WalgArchiveName(sysid, pgpKey)

	if err := n.Files.InstallDir(WalgDir, 0o755); err != nil {
		n.Warn("install: cannot create directory '%s': %s", WalgDir, errText(err))
		n.Exit(1)
	}
	bundle := n.hostCABundle()
	if !n.Files.NonEmpty(bundle) {
		n.Die("the host has no CA bundle at %s, which WAL-G needs to verify the bucket", bundle)
	}
	if !n.Files.SameFiles(bundle, WalgDir+"/ca-certificates.crt") {
		data, err := n.Files.Read(bundle)
		if err == nil {
			err = n.Files.WriteAtomic(WalgDir+"/ca-certificates.crt", data, 0o444)
		}
		if err != nil {
			n.Die("could not copy the host's CA bundle for WAL-G")
		}
	}
	content := RenderWalgConfig(target, archive, pgpKey)

	config := WalgDir + "/" + sysid + ".json"
	n.WriteSecretFile(config, content)
	owner := strconv.Itoa(PostgresUID) + ":" + strconv.Itoa(PostgresUID)
	if n.Stream("chown", owner, n.Files.Path(config)) != 0 {
		n.Die("could not hand %s to the Postgres container's user", config)
	}
	for _, stale := range n.globVisible(WalgDir, ".json") {
		if stale != config {
			n.rmFOrExit(stale)
		}
	}

	// The version archive_command runs, so a new pin applies without
	// restarting Postgres. Only once it is installed: until then the one
	// before goes on archiving.
	if n.WalgInstalled() {
		version := n.Getenv("WALG_VERSION")
		current, _ := n.Files.ReadString(WalgDir + "/wal-g-version")
		if current != version {
			if err := n.Files.WriteAtomic(WalgDir+"/wal-g-version", []byte(version+"\n"), 0o444); err != nil {
				n.Warn("mv: cannot move to '%s': %s", WalgDir+"/wal-g-version", errText(err))
				n.Exit(1)
			}
			n.Say("  archive_command now runs WAL-G %s", version)
		}
	} else {
		n.WarnUnlessWalgInstalled()
	}
}

// globVisible is the shell's <dir>/*<suffix>: the entries not starting with a
// dot, in order, by their node path.
func (n *Node) globVisible(dir, suffix string) []string {
	names, _ := n.Files.ReadDir(dir)
	var out []string
	for _, name := range names {
		if !strings.HasPrefix(name, ".") && strings.HasSuffix(name, suffix) {
			out = append(out, dir+"/"+name)
		}
	}
	return out
}

// rmF is `rm -f` of each path: every one tried, a failure reported as rm
// reports it, and whether all went.
func (n *Node) rmF(paths ...string) bool {
	ok := true
	for _, p := range paths {
		if err := n.Files.Remove(p); err != nil {
			n.Warn("rm: cannot remove '%s': %s", p, errText(err))
			ok = false
		}
	}
	return ok
}

// rmFOrExit is rmF under errexit.
func (n *Node) rmFOrExit(paths ...string) {
	if !n.rmF(paths...) {
		n.Exit(1)
	}
}

// RefreshWalgConfig is refresh_walg_config: render WAL-G's config as
// WriteWalgConfig does, warning instead of failing. For the reconcile pass
// and the platform deploy: Postgres runs without the config, archiving fails
// and alerts, and a problem with filone/backup-target must not keep the
// platform or the apps from deploying.
func (n *Node) RefreshWalgConfig() {
	if !n.NodeArchivesWAL() {
		return
	}
	if sys.Catch(n.WriteWalgConfig) == 0 {
		return
	}
	n.Say("  WARNING: could not render WAL-G's config this pass. Postgres archives with the " +
		"one an earlier pass rendered for its cluster, and cannot archive without one. " +
		"scripts/host/check-backup-target.sh tests the key.")
}

// PostgresArchiveState is postgres_archive_state: archive_mode and whether
// the cluster is a standby, from the running server, as "<archive_mode>
// <t|f>"; ok false when it cannot be asked.
func (n *Node) PostgresArchiveState(container string) (string, bool) {
	r := n.Cmd(n.postgresDocker("exec", "-e", "PGOPTIONS=-c statement_timeout=8s", container, "timeout", "10",
		"psql", "-X", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "-At", "-F", " ",
		"-c", "SELECT current_setting('archive_mode'), pg_is_in_recovery()")...)
	return r.Out(), r.OK()
}

// PostgresBackupRecord is postgres_backup_record: where backup-postgres
// records the archive its last good base backup went to, which
// RequestPostgresBackup compares with the current archive. On tmpfs beside
// the off switch, so that whatever clears the switch before a reconcile pass
// has seen it, a reboot, clears the record too, and the first pass after a
// boot starts a base backup. Whatever else leaves a gap in the archive drops
// it (ForgetPostgresBaseBackup).
func PostgresBackupRecord() string { return WalgDir + "/basebackup-archive" }

// PostgresBackupClaim is postgres_backup_claim: a base backup's claim on the
// record, made before it starts. Whatever drops the record drops the claim
// with it, and a run whose claim has gone records nothing
// (StampPostgresBackupSuccess).
func PostgresBackupClaim() string { return WalgDir + "/basebackup-running" }

// ClaimPostgresBackup is claim_postgres_backup: place the claim, then fail if
// the off switch is set. Checked after the claim rather than before, so that
// a switch set at any point once this returns is either still set when the
// backup finishes or was seen by a pass, which drops the claim; but for one
// set and cleared between two passes.
func (n *Node) ClaimPostgresBackup() bool {
	if err := n.Files.WriteAtomic(PostgresBackupClaim(), nil, 0o644); err != nil {
		n.Warn("%s: %s", PostgresBackupClaim(), errText(err))
	}
	return !n.Files.Exists(WalgDiscard)
}

// ForgetPostgresBaseBackup is forget_postgres_base_backup: drop the record of
// the archive's last base backup, and the claim of one running, when the
// archive gains a gap: the off switch is set, or the node or the running
// server stops archiving. A restore cannot replay WAL across the gap, so
// restores after it need a base backup taken after it, and
// RequestPostgresBackup starts one once the node archives again. It reports
// whether both went; the callers that ran it under errexit exit when not.
func (n *Node) ForgetPostgresBaseBackup() bool {
	return n.rmF(PostgresBackupRecord(), PostgresBackupClaim())
}

// SyncPostgresBackups is sync_postgres_backups, at the end of every platform
// deploy and every reconcile pass: enable the daily base backup while the
// node archives, and ask for a first one into the current archive; disable it
// while the node does not, and forget the archive's base backup, as
// StampPostgresArchive does on the next pass. A deploy that turns archiving
// off and on again before that pass would otherwise leave the archive's
// record standing across the gap. Failures only warn, since they come after
// the work the caller is there for.
func (n *Node) SyncPostgresBackups() {
	if !n.NodeHasWalg() {
		return
	}
	if !n.NodeArchivesWAL() {
		if !n.ForgetPostgresBaseBackup() {
			n.Exit(1)
		}
		if n.Quiet("systemctl", "is-enabled", "--quiet", PostgresBackupTimer) {
			if n.Exec(sys.Cmd{Argv: []string{"systemctl", "disable", "--now", PostgresBackupTimer}, Stderr: n.Stderr}).OK() {
				n.Say("  versions.env turns archiving off, so %s is disabled", PostgresBackupTimer)
			} else {
				n.Say("  WARNING: could not disable %s", PostgresBackupTimer)
			}
		}
		return
	}
	if !n.Quiet("systemctl", "is-enabled", "--quiet", PostgresBackupTimer) {
		// The unit may not be on the box yet when this runs by hand, before a
		// reconcile pass has installed the checkout's units.
		n.SyncSystemdUnits()
		if !n.Exec(sys.Cmd{Argv: []string{"systemctl", "enable", "--now", PostgresBackupTimer}, Stderr: n.Stderr}).OK() {
			n.Say("  WARNING: could not enable %s; the next pass retries", PostgresBackupTimer)
			return
		}
		n.Say("  %s enabled", PostgresBackupTimer)
	}
	n.RequestPostgresBackup()
}

// RequestPostgresBackup is request_postgres_backup: start a base backup in
// the background while the current archive has none: WAL is no use for a
// restore without a base backup in the same archive to replay it onto, so the
// first one does not wait for the timer. Every reconcile pass asks, so a first
// backup that fails is retried within a pass rather than a day; one that keeps
// failing shows in the unit's journal. Only on a primary that archives, and
// not while the off switch is set, when the WAL a backup needs would be
// thrown away.
func (n *Node) RequestPostgresBackup() {
	if !n.NodeArchivesWAL() {
		return
	}
	if !n.Quiet("systemctl", "is-enabled", "--quiet", PostgresBackupTimer) {
		return
	}
	if n.Files.Exists(WalgDiscard) {
		return
	}
	container, ok := n.PostgresContainer()
	if !ok || container == "" {
		return
	}
	sysid, ok := n.PostgresSystemIdentifier(container)
	if !ok {
		return
	}
	archive, ok := n.WalgConfigArchive(sysid)
	if !ok {
		return
	}
	if recorded, _ := n.Files.ReadString(PostgresBackupRecord()); recorded == archive {
		return
	}
	state, ok := n.PostgresArchiveState(container)
	if !ok || state != "on f" {
		return
	}
	// A oneshot unit is activating, not active, for as long as it runs.
	switch n.Cmd("systemctl", "show", "-P", "ActiveState", PostgresBackupService).Out() {
	case "active", "activating", "deactivating", "reloading":
		return
	}
	// A run by hand holds the lock without the unit being active. Started
	// now, the unit would wait behind it and then take a second backup.
	if n.Files.Exists(PostgresBackupLock) {
		unlock, err := n.Locks.Lock(n.Files.Path(PostgresBackupLock), 0)
		if err != nil {
			return
		}
		unlock()
	}

	n.Say("  archive %s has no base backup yet; starting one", archive)
	if n.Stream("systemctl", "start", "--no-block", PostgresBackupService) != 0 {
		n.Say("  WARNING: could not start %s; the next reconcile pass retries", PostgresBackupService)
	}
}

// PostgresBaseBackup is postgres_base_backup: take a base backup of the
// cluster in the given Postgres container into the archive its rendered
// config names, and return WAL-G's exit status. WAL-G runs from the Postgres
// container's own image, in a container of its own:
//
//	--volumes-from <postgres>:ro    every mount of the Postgres container, at
//	                                the same paths and read-only: the data
//	                                directory, WAL-G and its config
//	--network container:<postgres>  Postgres's network namespace, so WAL-G
//	                                reaches it on 127.0.0.1, which the image's
//	                                pg_hba.conf trusts; no password is involved
//	--memory, --cpus                its own bounds, apart from Postgres's
//	timeout                         inside the container, under the unit's
//	                                TimeoutStartSec, so a run systemd gives up
//	                                on does not go on uploading past the lock;
//	                                the unit removes the container when it stops
//
// The docker client does not hold backup-postgres's lock, whose descriptor is
// close-on-exec, so the lock goes when the command does, and the unit's
// cleanup still runs while a client outlives a stopped command.
func (n *Node) PostgresBaseBackup(container, sysid string) int {
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "inspect", "-f", "{{.Image}}", container}, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not read the Postgres container's image")
	}
	image := r.Out()
	r = n.Exec(sys.Cmd{Argv: []string{"docker", "exec", container, "printenv", "PGDATA"}, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not read PGDATA from the Postgres container")
	}
	pgdata := r.Out()
	// Left behind only by a run killed with the host; the lock rules out a
	// live one.
	n.Quiet("docker", "rm", "-f", PostgresBackupContainer)
	user := strconv.Itoa(PostgresUID) + ":" + strconv.Itoa(PostgresUID)
	return n.Stream("docker", "run", "--rm", "--name", PostgresBackupContainer,
		"--volumes-from", container+":ro",
		"--network", "container:"+container,
		"--user", user,
		"--read-only", "--tmpfs", "/tmp",
		"--memory", PostgresBackupMemory, "--memory-swap", PostgresBackupMemory,
		"--cpus", PostgresBackupCPUs,
		"-e", "PGHOST=127.0.0.1", "-e", "PGUSER=admin", "-e", "PGDATABASE=admin",
		"-e", "WALG_UPLOAD_CONCURRENCY="+PostgresBackupConcurrency,
		"--entrypoint", "timeout", image, "-k", "300", "41400",
		"/opt/wal-g/"+n.Getenv("WALG_VERSION")+"/wal-g", "--config", "/etc/wal-g/"+sysid+".json", "backup-push", pgdata)
}

// StampPostgresBackupSuccess is stamp_postgres_backup_success: stamp a base
// backup into the given archive that reached the backup bucket. The deadman
// for the base backups, in the shape of the OpenBao snapshot stamp.
//
// Records nothing, and fails, when the off switch is set, or when the run's
// claim has gone because a reconcile pass, or a platform deploy that turns
// archiving off, found the archive gaining a gap while the backup ran
// (ForgetPostgresBaseBackup): segments the backup needs may not have been
// archived, so it may not restore. The record goes too, so a pass starts a
// base backup once the node archives again.
//
// bash ran it as the left side of ||, with errexit off, so a step that fails
// is reported and the next one still runs; the result is the last step's.
func (n *Node) StampPostgresBackupSuccess(archive string) bool {
	if n.Files.Exists(WalgDiscard) || !n.Files.Exists(PostgresBackupClaim()) {
		n.ForgetPostgresBaseBackup()
		return false
	}
	record := PostgresBackupRecord()
	if err := n.Files.WriteAtomic(record, []byte(archive+"\n"), 0o644); err != nil {
		n.Warn("mv: cannot move '%s.tmp' to '%s': %s", record, record, errText(err))
	}
	n.rmF(PostgresBackupClaim())
	return n.writeStamp("postgres-backup.prom", "postgres_basebackup_last_success_timestamp",
		"Unix time of the last Postgres base backup uploaded to the backup target.")
}

// StampPostgresArchive is stamp_postgres_archive: write the WAL archiver's
// state for the textfile collector, from pg_stat_archiver and the segments
// waiting in pg_wal/archive_status. Every reconcile pass calls it, before
// anything that could fail the pass, so the figures are at most five minutes
// old.
//
// The archive alert reads the oldest waiting segment's age, computed in
// Grafana from when it became ready, so the age goes on growing even if these
// figures stop being refreshed. It does not read the failure count: Postgres
// counts only an archive_command that exits 1 to 125, and an archiver that a
// missing binary (126, 127) or a signal kills leaves the count alone while the
// segments pile up.
//
// While the off switch is set, postgres_wal_archive_discarding_since_timestamp
// says since when, from the file's modification time, so touching it again
// restarts the alert's clock. The record of the last base backup is dropped,
// so a new one starts once the switch is cleared: the archive cannot be
// replayed across the gap.
//
// Nothing is written while the node does not archive, or while the running
// server has archiving off or is a standby, so a node never reports an archive
// it does not have; a file an earlier pass wrote is removed, so the alert does
// not read it. The record of the last base backup is dropped then too, since
// WAL written meanwhile is not archived. Only reads, and only warns.
func (n *Node) StampPostgresArchive() {
	prom := n.MetricsDir + "/postgres-archive.prom"
	if !n.NodeHasWalg() {
		return
	}
	dropReport := func() {
		if !n.rmF(prom) {
			n.Warn("  WARNING: could not remove %s, which keeps its last values", prom)
		}
		if !n.ForgetPostgresBaseBackup() {
			n.Exit(1)
		}
	}
	if !n.NodeArchivesWAL() {
		dropReport()
		return
	}
	container, ok := n.PostgresContainer()
	if !ok {
		n.Warn("  WARNING: could not ask Docker whether Postgres is running; the WAL archiver's state goes unreported this pass")
		return
	}
	if container == "" {
		n.Warn("  WARNING: Postgres is not running; the WAL archiver's state goes unreported this pass")
		return
	}

	r := n.Cmd(n.postgresDocker("exec", "-e", "PGOPTIONS=-c statement_timeout=8s", container, "timeout", "10",
		"psql", "-X", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "-At", "-F", " ", "-c", `
    SELECT current_setting('archive_mode'), pg_is_in_recovery(),
           a.archived_count, a.failed_count,
           coalesce(extract(epoch FROM a.last_archived_time)::bigint, 0),
           coalesce(extract(epoch FROM a.last_failed_time)::bigint, 0),
           r.pending, coalesce(extract(epoch FROM r.oldest)::bigint, 0)
    FROM pg_stat_archiver a,
         (SELECT count(*) AS pending, min(modification) AS oldest
          FROM pg_ls_archive_statusdir() WHERE name LIKE '%.ready') r`)...)
	if !r.OK() {
		n.Warn("  WARNING: could not read the WAL archiver's state from Postgres (status %d)", r.Code)
		return
	}
	f := readFields(r.Out(), 8)
	on, recovery, archived, failed, lastArchived, lastFailed, pending, oldest := f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7]
	// A standby archives nothing with archive_mode=on, and its primary
	// reports.
	if on != "on" || recovery != "f" {
		dropReport()
		return
	}

	since := ""
	if n.Files.Exists(WalgDiscard) {
		if fi, err := n.Files.Stat(WalgDiscard); err == nil {
			since = strconv.FormatInt(fi.ModTime().Unix(), 10)
		} else {
			since = strconv.FormatInt(n.Now().Unix(), 10)
		}
		if !n.ForgetPostgresBaseBackup() {
			n.Exit(1)
		}
	}

	var b strings.Builder
	line := func(s string) { b.WriteString(s + "\n") }
	line("# HELP postgres_wal_archived_total WAL segments archived since the archiver's statistics were last reset, discarded ones included.")
	line("# TYPE postgres_wal_archived_total counter")
	line("postgres_wal_archived_total " + archived)
	line("# HELP postgres_wal_archive_failed_total Failed attempts to archive a WAL segment since the statistics were last reset. Attempts that killed the archiver are not counted.")
	line("# TYPE postgres_wal_archive_failed_total counter")
	line("postgres_wal_archive_failed_total " + failed)
	line("# HELP postgres_wal_last_archived_timestamp Unix time of the last WAL segment archived, 0 if none.")
	line("# TYPE postgres_wal_last_archived_timestamp gauge")
	line("postgres_wal_last_archived_timestamp " + lastArchived)
	line("# HELP postgres_wal_last_failed_timestamp Unix time of the last failed archive attempt, 0 if none.")
	line("# TYPE postgres_wal_last_failed_timestamp gauge")
	line("postgres_wal_last_failed_timestamp " + lastFailed)
	line("# HELP postgres_wal_archive_pending WAL segments waiting in pg_wal to be archived.")
	line("# TYPE postgres_wal_archive_pending gauge")
	line("postgres_wal_archive_pending " + pending)
	// Absent while nothing waits, so the alert has no age to read.
	if n.testGreater(pending, 0) {
		line("# HELP postgres_wal_archive_oldest_pending_timestamp Unix time the oldest WAL segment waiting to be archived became ready.")
		line("# TYPE postgres_wal_archive_oldest_pending_timestamp gauge")
		line("postgres_wal_archive_oldest_pending_timestamp " + oldest)
	}
	// Absent while the off switch is clear.
	if since != "" {
		line("# HELP postgres_wal_archive_discarding_since_timestamp Unix time the off switch was set: WAL segments are discarded, not archived.")
		line("# TYPE postgres_wal_archive_discarding_since_timestamp gauge")
		line("postgres_wal_archive_discarding_since_timestamp " + since)
	}

	// Written aside and moved, as postgres.prom is, so a scrape never reads
	// half a file. reconcile calls this before it fetches, so a write that
	// fails (a full disk, say) warns and leaves the last report rather than
	// ending the pass.
	if err := n.Files.MkdirAll(n.MetricsDir, 0o755); err != nil {
		n.Warn("mkdir: cannot create directory '%s': %s", n.MetricsDir, errText(err))
		n.Warn("  WARNING: could not create a file in %s; the WAL archiver's state goes unreported this pass", n.MetricsDir)
		return
	}
	tmp, err := n.createTemp(n.MetricsDir + "/.postgres-archive.")
	if err != nil {
		n.Warn("mktemp: failed to create file via template '%s': %s", n.MetricsDir+"/.postgres-archive.XXXXXX", errText(err))
		n.Warn("  WARNING: could not create a file in %s; the WAL archiver's state goes unreported this pass", n.MetricsDir)
		return
	}
	if err := n.Files.WriteAtomic(tmp, []byte(b.String()), 0o644); err != nil {
		n.writeFailed(tmp, prom, err)
		return
	}
	if err := n.Files.Rename(tmp, prom); err != nil {
		n.writeFailed(tmp, prom, err)
	}
}

func (n *Node) writeFailed(tmp, prom string, err error) {
	n.Warn("mv: cannot move '%s' to '%s': %s", tmp, prom, errText(err))
	_ = n.Files.Remove(tmp)
	n.Warn("  WARNING: could not write %s; the WAL archiver's state goes unreported this pass", prom)
}

// createTemp is mktemp <prefix>XXXXXX: a new empty file of a name nothing
// else has.
func (n *Node) createTemp(prefix string) (string, error) {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for i := 0; i < 100; i++ {
		suffix := make([]byte, 6)
		for j := range suffix {
			suffix[j] = letters[rand.Intn(len(letters))]
		}
		p := prefix + string(suffix)
		if n.Files.Exists(p) {
			continue
		}
		if err := n.Files.Touch(p); err != nil {
			return "", err
		}
		return p, nil
	}
	return "", errors.New("File exists")
}

// testGreater is [ "$a" -gt b ] in a condition: false, with test's complaint
// on stderr, for a value that is not an integer.
func (n *Node) testGreater(a string, b int64) bool {
	v, err := strconv.ParseInt(strings.Trim(a, " \t\n"), 10, 64)
	if err != nil {
		n.Warn("[: %s: integer expression expected", a)
		return false
	}
	return v > b
}

// readFields is `read -r v1 ... vN <<<"$text"` with the default IFS: the
// first line split on blanks, the last variable taking the rest of the line
// with its trailing blanks removed.
func readFields(text string, count int) []string {
	line, _, _ := strings.Cut(text, "\n")
	out := make([]string, count)
	isBlank := func(c byte) bool { return c == ' ' || c == '\t' }
	i := 0
	for k := 0; k < count; k++ {
		for i < len(line) && isBlank(line[i]) {
			i++
		}
		if k == count-1 {
			out[k] = strings.TrimRight(line[i:], " \t")
			break
		}
		j := i
		for j < len(line) && !isBlank(line[j]) {
			j++
		}
		out[k] = line[i:j]
		i = j
	}
	return out
}
