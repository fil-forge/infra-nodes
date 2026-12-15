// Package bootstrapprod is bootstrap-prod-us-east-2: prepare the IST-1 host
// for the prod/us-east-2 FilOne appliance.
//
// One host, as with bootstrap-staging-eu-central-3: the pool, the dataset
// layout and the checks below are this machine's, and another node gets a
// command of its own.
//
// Run as root from the node's checkout, once before anything holds state and
// again whenever in doubt. A second run changes nothing:
//
//	cd /opt/fil-one/infra-nodes
//	JUMP_HOST_ADDRESS=<jump host address> bin/filone-host bootstrap-prod-us-east-2
//
// The checkout is at /opt/fil-one/infra-nodes on the OS disk, as on the cloud
// nodes, and section 1 refuses to run from anywhere else. It holds no state, so
// it needs nothing the pool gives, and on the OS disk the program is still
// there for whoever repairs a pool that is locked or missing.
//
// The host arrives with its ZFS pool built, its key unit and Docker drop-in in
// place, and SSH admitted from the jump host only, all as
// docs/decisions/2026-11-prod-us-east-2.md records. Section 1 checks all of
// that, and everything the later sections would refuse, before anything
// changes; a failed check stops the run and names itself. Section 2 creates
// the node's datasets, section 3 sets Docker's log rotation, section 4 caps
// the ZFS ARC from the next boot on, and section 5 does what the staging
// bootstrap does for FilOne's own paths, network, node.conf and units.
//
// It never adds, removes or reorders a firewall rule. The host has no
// out-of-band console, so a lost SSH rule leaves a provider ticket as the only
// way back in. UFW does not filter ports Docker publishes; the node's compose
// files decide those.
//
// It does not enable the timers: provision-platform needs to run first, and
// the runbook enables them after it.
package bootstrapprod

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "bootstrap-prod-us-east-2"

const (
	checkout        = "/opt/fil-one/infra-nodes"
	nodeName        = "prod/us-east-2"
	machine         = "a"
	pool            = "data"
	poolMountpoint  = "/mnt/data"
	poolKeylocation = "file:///etc/zfs/keys/data.key"
	keyUnit         = "zfs-load-key-data.service"
	dockerDropin    = "/etc/systemd/system/docker.service.d/10-zfs-mounted.conf"
	keyUnitFile     = "/etc/systemd/system/" + keyUnit
	daemonJSONFile  = "/etc/docker/daemon.json"
	zfsModprobeConf = "/etc/modprobe.d/zfs.conf"
	stamp           = "/etc/fil-one/bootstrap-complete"
	// The same fixed subnet as staging. Nothing on this host filters by it
	// today; it is fixed so that a later rule can.
	filoneSubnet = "172.18.0.0/16"

	mib int64 = 1048576
	gib       = 1024 * mib
	// The ZFS ARC's ceiling, sized in docs/decisions/2026-11-prod-us-east-2.md
	// from the memory everything else on the host needs.
	arcMax = 300 * gib
)

// Docker's log rotation: json-file for every container this Docker creates.
// A change applies only to containers created after the restart, so it is
// made before the first one exists.
const daemonJSON = `{
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "50m",
    "max-file": "5"
  }
}
`

// The ARC cap: the zfs module reads it when it loads, at boot. The file holds
// this one line, exactly what the runbook's hand-run command writes, so a run
// after that command finds it the same.
var zfsModprobe = fmt.Sprintf("options zfs zfs_arc_max=%d\n", arcMax)

// The key unit, as docs/decisions/2026-11-prod-us-east-2.md gives it: it loads
// the pool's key before zfs-mount.service mounts the pool.
const keyUnitText = `[Unit]
Description=Load the ZFS encryption key for the data pool
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'

[Install]
WantedBy=zfs-mount.service
`

// The Docker drop-in, as docs/decisions/2026-11-prod-us-east-2.md gives it:
// Docker waits for the pool to mount and refuses to start while the pool is
// missing or any dataset on it is unmounted.
const dockerDropinText = `[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c 'zfs list -H -o name data >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes'
`

const tmpfilesConf = `d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
`

// The datasets, and the one property each sets. Following the appliance
// layout RFC's fast pool: control state is reserved or capped, Ingot's two
// are capped.
//
// piri holds what piri init writes and the config provision-apps renders; its
// blobs go to object storage.
//
// caddy holds Caddy's certificates, ACME account keys and autosaved config,
// and alloy the write-ahead log Alloy buffers telemetry in while Grafana Cloud
// is unreachable. Each has a quota of its own so that neither can grow into
// the pool the other datasets share. The two sizes are this command's choice;
// no record sets them.
//
// nodes/prod/us-east-2 binds these mount points, under /mnt/data/fil-one, into
// the containers, and the tests check that every bind there under /mnt lies
// in one of them. Two things there depend on this layout. Its node.env sets
// FILONE_CONTROL_DIR=/mnt/data/fil-one/control and
// FILONE_DATA_DIR=/mnt/data/fil-one/ingot, because lib's defaults are the
// cloud nodes' /mnt/fil-one paths, and FILONE_STATE_DIR_IS_MOUNT=true, so that
// filone_init refuses to run while control/state is unmounted as well as while
// the control directory is. And Ingot keeps its segments and cache under one
// data directory, so its compose file binds ingot/blobs as that directory, for
// the cache, and ingot/segments over its segments.
type dataset struct {
	name, property string
	want           int64
}

// The datasets zfs create -p makes on the way, which set nothing of their own.
var parents = []string{"fil-one", "fil-one/control", "fil-one/ingot"}

type bootstrap struct {
	h *sys.Host
	// Where this program runs from, which section 1 checks is checkout.
	runningFrom string
	jump        string
}

// Main runs bootstrap-prod-us-east-2.
func Main(h *sys.Host, args []string) {
	// The program is bin/filone-host in the checkout. os.Executable has
	// already resolved the symlinks to it, as readlink -f did for the script.
	b := &bootstrap{h: h, runningFrom: filepath.Dir(filepath.Dir(h.Self))}
	b.run()
}

func (b *bootstrap) fail(check, format string, args ...any) {
	b.h.Die("check '%s' failed: %s", check, fmt.Sprintf(format, args...))
}

// compareFile compares data with a file: same, differs or absent. A file
// that cannot be read is absent, as cmp's status 2 was taken to mean.
func (b *bootstrap) compareFile(p string, data string) string {
	got, err := b.h.Files.Read(p)
	switch {
	case err != nil:
		return "absent"
	case string(got) == data:
		return "same"
	}
	return "differs"
}

// showDiff shows on stderr how a file differs from what it should hold.
func (b *bootstrap) showDiff(p, data string) {
	b.h.Exec(sys.Cmd{Argv: []string{"diff", "-u", b.h.Files.Path(p), "-"}, Stdin: []byte(data), Stdout: b.h.Stderr, Stderr: b.h.Stderr})
}

// installIfChanged installs data at a path, mode 0644, unless the path
// already holds exactly that. Says so when it writes.
func (b *bootstrap) installIfChanged(p, data string) {
	if b.h.Files.Same(p, []byte(data)) {
		return
	}
	if err := b.h.Files.WriteAtomic(p, []byte(data), 0o644); err != nil {
		b.h.Warn("install: cannot create regular file '%s': %v", p, err)
		b.h.Die("could not write %s", p)
	}
	b.h.Say("  wrote %s", p)
}

// installDirs is install -d -m mode: every directory is tried, and a failure
// ends the run after the rest, as set -e does with install's status.
func (b *bootstrap) installDirs(mode fs.FileMode, dirs ...string) {
	failed := false
	for _, d := range dirs {
		if err := b.h.Files.InstallDir(d, mode); err != nil {
			b.h.Warn("install: cannot create directory '%s': %v", d, err)
			failed = true
		}
	}
	if failed {
		b.h.Exit(1)
	}
}

// capture runs argv with stdout captured and stderr passed through.
func (b *bootstrap) capture(argv ...string) (string, bool) { return b.h.OutOK(argv...) }

// poolValue is a pool property, failing the named check when zfs cannot read
// it.
func (b *bootstrap) poolValue(check, property string) string {
	v, ok := b.capture("zfs", "get", "-H", "-o", "value", property, pool)
	if !ok {
		b.fail(check, "cannot read %s of %s", property, pool)
	}
	return v
}

// datasetValue is a dataset's property in bytes where it is a size.
func (b *bootstrap) datasetValue(property, ds string) string {
	v, ok := b.capture("zfs", "get", "-Hp", "-o", "value", property, ds)
	if !ok {
		b.fail("datasets", "cannot read %s of %s", property, ds)
	}
	return v
}

// datasetValueInTest is datasetValue where bash called it inside a test's
// argument, [ "$(dataset_value ...)" = yes ]: its failure printed the error
// from the subshell and left the run going with what zfs printed.
func (b *bootstrap) datasetValueInTest(property, ds string) string {
	v, ok := b.capture("zfs", "get", "-Hp", "-o", "value", property, ds)
	if !ok {
		b.h.Warn("ERROR: check 'datasets' failed: cannot read %s of %s", property, ds)
	}
	return v
}

func (b *bootstrap) run() {
	h := b.h

	// --- 1. Verify, changing nothing -------------------------------------------

	if h.UID != 0 {
		b.fail("root", "must run as root")
	}
	// git prints the real path, so a symlink at checkout that leads to the
	// pool is refused as well. Its own message stays visible: it also refuses
	// a checkout another user owns.
	toplevel, ok := b.capture("git", "-C", b.runningFrom, "rev-parse", "--show-toplevel")
	if !ok {
		b.fail("checkout", "expected a git checkout at %s", b.runningFrom)
	}
	if toplevel != checkout {
		b.fail("checkout", "this script runs from the checkout at %s; the node's checkout belongs at %s, on the OS disk. Clone the repository there and run it from there", toplevel, checkout)
	}

	// The address SSH is admitted from. Read at run time rather than
	// committed: this repository is public.
	b.jump = h.Env.Get("JUMP_HOST_ADDRESS")
	if b.jump == "" {
		b.fail("jump host address", "set JUMP_HOST_ADDRESS to the jump host's public IPv4 address")
	}
	if _, ok := ipv4ToInt(b.jump); !ok {
		b.fail("jump host address", "JUMP_HOST_ADDRESS is '%s', not an IPv4 address", b.jump)
	}

	// command -v docker, then `docker info`, asked first so that a later
	// failed `docker network inspect` means the network is missing rather
	// than that the daemon is down. A docker that cannot be started is 127.
	switch h.Cmd("docker", "info").Code {
	case 0:
	case 127:
		b.fail("docker", "docker is not installed")
	default:
		b.fail("docker daemon", "the Docker daemon is not answering")
	}
	// deploy-apps runs `pull --policy missing`, and 2.40 is the oldest
	// Compose verified to have it. Only the major and minor are compared, as
	// on staging.
	r := h.Cmd("docker", "compose", "version", "--short")
	if !r.OK() {
		b.fail("compose version", "the docker compose plugin is not installed")
	}
	composeVersion := r.Out()
	m := composeVersionRE.FindStringSubmatch(composeVersion)
	if m == nil {
		b.fail("compose version", "cannot read the Compose version from '%s'", composeVersion)
	}
	if major, minor := bashInt(m[1]), bashInt(m[2]); major < 2 || (major == 2 && minor < 40) {
		b.fail("compose version", "Docker Compose %s is installed; FilOne needs 2.40 or later", composeVersion)
	}

	if !h.Quiet("zpool", "list", "-H", "-o", "name", pool) {
		b.fail("pool imported", "pool '%s' is not imported", pool)
	}

	if v := b.poolValue("pool mountpoint", "mountpoint"); v != poolMountpoint {
		b.fail("pool mountpoint", "%s is mounted at '%s', expected %s", pool, v, poolMountpoint)
	}
	if v := b.poolValue("pool mounted", "mounted"); v != "yes" {
		b.fail("pool mounted", "%s is not mounted", pool)
	}
	// A dataset with canmount=noauto or off can be mounted by hand, and still
	// stays unmounted at boot, where the Docker drop-in then refuses to start
	// Docker.
	if v := b.poolValue("pool canmount", "canmount"); v != "on" {
		b.fail("pool canmount", "%s canmount is '%s', expected on; it would not mount at boot", pool, v)
	}

	v, ok := b.capture("zpool", "get", "-H", "-o", "value", "health", pool)
	if !ok {
		b.fail("pool health", "cannot read the health of %s", pool)
	}
	if v != "ONLINE" {
		b.fail("pool health", "%s is %s, expected ONLINE", pool, v)
	}

	b.checkMirror()

	// The properties the storage record creates the pool with. ashift is fixed
	// when the pool is created, so a pool built without it must be built
	// again.
	for _, s := range [][2]string{{"ashift", "12"}, {"autotrim", "on"}} {
		v, ok := b.capture("zpool", "get", "-H", "-o", "value", s[0], pool)
		if !ok {
			b.fail("pool properties", "cannot read %s of %s", s[0], pool)
		}
		if v != s[1] {
			b.fail("pool properties", "%s %s is '%s', expected %s", pool, s[0], v, s[1])
		}
	}
	// OpenZFS reads acltype=posixacl back as posix.
	for _, s := range [][2]string{{"compression", "lz4"}, {"atime", "off"}, {"xattr", "sa"}, {"acltype", "posix"}} {
		v := b.poolValue("pool properties", s[0])
		if v == "posixacl" {
			v = "posix"
		}
		if v != s[1] {
			b.fail("pool properties", "%s %s is '%s', expected %s", pool, s[0], v, s[1])
		}
	}

	if v := b.poolValue("pool encryption", "encryption"); v != "aes-256-gcm" {
		b.fail("pool encryption", "%s encryption is '%s', expected aes-256-gcm", pool, v)
	}
	if v := b.poolValue("pool key status", "keystatus"); v != "available" {
		b.fail("pool key status", "%s key status is '%s', expected available", pool, v)
	}
	if v := b.poolValue("pool key location", "keylocation"); v != poolKeylocation {
		b.fail("pool key location", "%s key location is '%s', expected %s; the key would not load at boot", pool, v, poolKeylocation)
	}
	// The key status stays available when the key file goes after the pool is
	// unlocked. A dry-run load reads the file and tests it against the pool
	// without loading anything.
	if h.Exec(sys.Cmd{Argv: []string{"zfs", "load-key", "-n", pool}, Stderr: h.Stderr}).Code != 0 {
		b.fail("pool key file", "%s does not unlock %s, so the pool would stay locked after a reboot", strings.TrimPrefix(poolKeylocation, "file://"), pool)
	}

	// Sizes come from the pool's size, which `zpool get size` reports as a
	// fixed number of bytes for a mirror, so every run computes the same
	// values.
	poolSizeText, ok := b.capture("zpool", "get", "-Hp", "-o", "value", "size", pool)
	if !ok {
		b.fail("pool size", "cannot read the size of %s", pool)
	}
	if !digitsRE.MatchString(poolSizeText) {
		b.fail("pool size", "cannot read the size of %s from '%s'", pool, poolSizeText)
	}

	b.checkUnits()
	b.checkSSH()

	// An existing filone network must be the one staging uses.
	if h.Quiet("docker", "network", "inspect", "filone") {
		subnet, ok := b.capture("docker", "network", "inspect", "-f", "{{(index .IPAM.Config 0).Subnet}}", "filone")
		if !ok {
			b.fail("filone network", "cannot read the subnet of the filone network")
		}
		if subnet != filoneSubnet {
			b.fail("filone network", "the filone network uses %s, expected %s", subnet, filoneSubnet)
		}
	}

	// daemon.json is written only where none exists. A file someone else
	// wrote may hold settings of theirs, so a different one is shown and left
	// alone rather than replaced. Writing means restarting Docker, so it needs
	// Docker idle.
	daemonJSONState := b.compareFile(daemonJSONFile, daemonJSON)
	switch daemonJSONState {
	case "differs":
		b.showDiff(daemonJSONFile, daemonJSON)
		b.fail("docker log config", "%s differs from the log rotation above. Merge the rotation into it by hand and restart Docker, then run this again", daemonJSONFile)
	case "absent":
		// Stopped containers count too: they keep the log settings they were
		// created with, so they would start again without rotation.
		containers, ok := b.capture("docker", "ps", "-aq")
		if !ok {
			b.fail("docker idle", "cannot list containers, so cannot tell whether restarting Docker is safe")
		}
		if containers != "" {
			b.fail("docker idle", "%s needs writing and Docker restarting, but containers exist, and they would keep logging without rotation. Remove them first", daemonJSONFile)
		}
	}

	// zfs.conf is written only where none exists. A file someone else wrote
	// may hold other zfs module options, so a different one is shown and left
	// alone.
	zfsConfState := b.compareFile(zfsModprobeConf, zfsModprobe)
	if zfsConfState == "differs" {
		b.showDiff(zfsModprobeConf, zfsModprobe)
		b.fail("zfs arc cap", "%s differs from the ARC cap above. Move any other zfs options to a file of their own under /etc/modprobe.d, leave only the line above in it, then run this again", zfsModprobeConf)
	}

	poolSize := b.bashArith(poolSizeText)
	percent := func(p int64) int64 { return poolSize * p / 100 / mib * mib }
	blobsQuota := percent(50)
	datasets := []dataset{
		{"control/postgres", "reservation", percent(20)},
		{"control/openbao", "reservation", 10 * gib},
		{"control/state", "quota", 50 * gib},
		{"control/caddy", "quota", 1 * gib},
		{"control/alloy", "quota", 10 * gib},
		{"piri", "quota", 50 * gib},
		{"ingot/segments", "quota", percent(5)},
		{"ingot/blobs", "quota", blobsQuota},
	}
	b.checkDatasets(datasets)

	// --- 2. Datasets -------------------------------------------------------------

	for _, d := range datasets {
		ds := pool + "/fil-one/" + d.name
		if h.Quiet("zfs", "list", "-H", "-o", "name", ds) {
			continue
		}
		h.Say("  creating %s (%s %d)", ds, d.property, d.want)
		if h.Stream("zfs", "create", "-p", "-o", fmt.Sprintf("%s=%d", d.property, d.want), ds) != 0 {
			b.fail("datasets", "could not create %s", ds)
		}
	}

	// Each one where the bind mounts will look for it, and mounted there, so
	// that nothing lands on the pool's root dataset instead.
	names := append([]string(nil), parents...)
	for _, d := range datasets {
		names = append(names, "fil-one/"+d.name)
	}
	for _, name := range names {
		ds := pool + "/" + name
		actual := b.datasetValue("mountpoint", ds)
		if actual != poolMountpoint+"/"+name {
			b.fail("datasets mounted", "%s is at '%s', expected %s/%s", ds, actual, poolMountpoint, name)
		}
		if b.datasetValueInTest("mounted", ds) != "yes" {
			b.fail("datasets mounted", "%s is not mounted", ds)
		}
	}

	// --- 3. Docker's log rotation ------------------------------------------------

	if daemonJSONState == "absent" {
		b.installDirs(0o755, "/etc/docker")
		b.installIfChanged(daemonJSONFile, daemonJSON)
		h.Say("  restarting Docker")
		if h.Stream("systemctl", "restart", "docker.service") != 0 {
			b.fail("docker restart", "Docker did not restart with the new %s", daemonJSONFile)
		}
		if h.Exec(sys.Cmd{Argv: []string{"docker", "info"}, Stderr: h.Stderr}).Code != 0 {
			b.fail("docker restart", "Docker did not come back after the restart")
		}
	}

	// --- 4. The ZFS ARC cap ------------------------------------------------------

	// Applies from the next time the zfs module loads. The running ARC keeps
	// its ceiling until then; docs/decisions/2026-11-prod-us-east-2.md gives
	// the command that lowers it on a live host. An initramfs that holds the
	// module loads it before the root filesystem, with the copy of zfs.conf it
	// was built with, so it is built again, for every installed kernel: a
	// kernel update waiting for a reboot boots from its own initramfs.
	if zfsConfState == "absent" {
		b.installDirs(0o755, "/etc/modprobe.d")
		b.installIfChanged(zfsModprobeConf, zfsModprobe)
		initramfs := "/boot/initrd.img-" + h.Out("uname", "-r")
		files, ok := b.capture("lsinitramfs", initramfs)
		if !ok {
			b.fail("zfs arc cap", "cannot list %s. If it holds zfs.ko, run 'update-initramfs -u -k all', or the cap will not apply at boot", initramfs)
		}
		if strings.Contains(files, "/zfs.ko") {
			h.Say("  updating the initramfs, which holds the zfs module")
			if h.Stream("update-initramfs", "-u", "-k", "all") != 0 {
				b.fail("zfs arc cap", "update-initramfs failed. Run 'update-initramfs -u -k all' by hand, or the cap will not apply at boot")
			}
		}
	}

	// --- 5. FilOne's paths, network, node.conf and units -------------------------

	b.installDirs(0o700, "/run/fil-one", "/run/fil-one/secrets", "/run/fil-one/bao")
	b.installDirs(0o755, "/etc/fil-one", "/etc/tmpfiles.d")
	b.installIfChanged("/etc/tmpfiles.d/filone.conf", tmpfilesConf)

	// Section 1 checked the subnet of one that exists.
	if !h.Quiet("docker", "network", "inspect", "filone") &&
		h.Stream("docker", "network", "create", "--subnet", filoneSubnet, "filone") != 0 {
		b.fail("filone network", "could not create the filone network")
	}

	// filone_init reads this and then nodes/$NODE/node.env.
	b.installIfChanged(node.NodeConf, "FILONE_NODE="+nodeName+"\nFILONE_MACHINE="+machine+"\nFILONE_CHECKOUT="+checkout+"\nFILONE_GIT_REF=main\n")

	n := node.New(h)
	n.Checkout = b.runningFrom
	n.SyncSystemdUnits()

	// When bootstrap first finished. Written once, so a later run changes
	// nothing.
	if b.compareFile(stamp, "") == "absent" {
		b.installIfChanged(stamp, h.Now().UTC().Format("2006-01-02T15:04:05Z")+"\n")
	}

	// node.env commits this value, so it is printed rather than written: 80%
	// of the blobs quota, leaving room above the budget for bodies in flight
	// and under the 10%-free alert. provision-apps refuses to start until it
	// is set.
	h.Say("prod/us-east-2 bootstrap complete")
	h.Say("Set this in nodes/%s/node.env:", nodeName)
	h.Say("  INGOT_LOCAL_BLOB_MAX_BYTES=%d", blobsQuota*80/100)
}

var (
	composeVersionRE = regexp.MustCompilePOSIX(`^v?([0-9]+)\.([0-9]+)`)
	digitsRE         = regexp.MustCompile(`^[0-9]+$`)
	kernelNameRE     = regexp.MustCompilePOSIX(`^(nvme[0-9]+n[0-9]+|sd[a-z]+)`)
	extractCommandRE = regexp.MustCompile(`^ExecStart(?:Pre)?=/bin/sh -c '(.*)'$`)
)

// checkMirror: one mirror of two ONLINE drives, each named by
// /dev/disk/by-id, and nothing else. zpool status indents the config by two
// spaces per level after a tab: the pool, its top-level vdevs, then their
// members. Sections such as logs, cache, special or spares sit at the pool's
// level after the pool's own tree. A pool and its drives stay ONLINE while
// they count read, write or checksum errors, so every row of the pool's tree
// must count none.
func (b *bootstrap) checkMirror() {
	status, ok := b.capture("zpool", "status", pool)
	if !ok {
		b.fail("pool mirror", "cannot read zpool status %s", pool)
	}
	l := readLayout(status, pool)
	if !(l.vdevs == "1" && strings.HasPrefix(l.vdev, "mirror-") && l.members == "2") {
		b.fail("pool mirror", "%s should be one mirror of two drives; zpool status shows %s top-level vdev(s), the last '%s', with %s member(s)", pool, l.vdevs, l.vdev, l.members)
	}
	if l.bad != "" {
		b.fail("pool mirror", "mirror members not ONLINE:%s", l.bad)
	}
	if l.kernel != "" {
		b.fail("pool mirror", "members named by kernel name, which can change between boots:%s", l.kernel)
	}
	if l.extra != "" {
		b.fail("pool mirror", "%s has devices outside its mirror, which the storage record does not describe:%s", pool, l.extra)
	}
	if l.errors != "" {
		b.fail("pool errors", "%s counts read/write/checksum errors:%s. Find the cause, then clear them with 'zpool clear %s'", pool, l.errors, pool)
	}
	found := false
	for _, line := range sys.Lines(status) {
		if line == "errors: No known data errors" {
			found = true
			break
		}
	}
	if !found {
		b.fail("pool errors", "zpool status %s does not report 'No known data errors'", pool)
	}
}

// layout is what the awk program of the bash version printed, field by
// field, read back with IFS='|'.
type layout struct {
	vdevs, vdev, members, bad, kernel, extra, errors string
}

// awkFields splits a line as awk's default FS does: on runs of spaces, tabs
// and newlines.
func awkFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' })
}

func readLayout(status, pool string) layout {
	var (
		inConfig          bool
		section           string
		vdevs, members    int
		vdev, bad, kernel string
		extra, errors     string
	)
	field := func(f []string, i int) string {
		if i <= len(f) {
			return f[i-1]
		}
		return ""
	}
	countErrors := func(f []string) {
		if field(f, 3) != "0" || field(f, 4) != "0" || field(f, 5) != "0" {
			errors += " " + field(f, 1) + "=" + field(f, 3) + "/" + field(f, 4) + "/" + field(f, 5)
		}
	}
	for _, line := range sys.Lines(status) {
		f := awkFields(line)
		if strings.HasPrefix(line, "\tNAME") {
			inConfig = true
			continue
		}
		if inConfig && line == "" {
			inConfig = false
		}
		if !inConfig {
			continue
		}
		if len(line) > 1 && line[0] == '\t' && line[1] != ' ' && line[1] != '\t' {
			section = field(f, 1)
			if section != pool {
				extra += " " + section
			} else {
				countErrors(f)
			}
			continue
		}
		if section != pool {
			continue
		}
		if len(line) > 3 && strings.HasPrefix(line, "\t  ") && line[3] != ' ' {
			vdevs++
			vdev = field(f, 1)
			countErrors(f)
		}
		if len(line) > 5 && strings.HasPrefix(line, "\t    ") && line[5] != ' ' {
			members++
			if field(f, 2) != "ONLINE" {
				bad += " " + field(f, 1) + "=" + field(f, 2)
			}
			if kernelNameRE.MatchString(field(f, 1)) {
				kernel += " " + field(f, 1)
			}
			countErrors(f)
		}
	}
	out := fmt.Sprintf("%d|%s|%d|%s|%s|%s|%s", vdevs, vdev, members, bad, kernel, extra, errors)
	p := strings.SplitN(out, "|", 7)
	for len(p) < 7 {
		p = append(p, "")
	}
	return layout{p[0], p[1], p[2], p[3], p[4], p[5], p[6]}
}

// checkUnits checks the key unit and the Docker drop-in.
func (b *bootstrap) checkUnits() {
	h := b.h
	// The key unit must hold exactly what the storage record gives, and be
	// enabled in its own right. is-enabled also exits 0 for a static or
	// indirect unit, which nothing starts at boot, so its answer is read
	// rather than its status.
	switch b.compareFile(keyUnitFile, keyUnitText) {
	case "absent":
		b.fail("key unit", "%s is missing, so the pool would stay locked after a reboot", keyUnitFile)
	case "differs":
		b.showDiff(keyUnitFile, keyUnitText)
		b.fail("key unit", "%s differs from the storage record's unit above, so the pool may stay locked after a reboot", keyUnitFile)
	}
	value := h.Cmd("systemctl", "is-enabled", keyUnit).Out()
	if value != "enabled" {
		shown := value
		if shown == "" {
			shown = "unknown"
		}
		b.fail("key unit", "%s is '%s', not enabled, so the pool would stay locked after a reboot", keyUnit, shown)
	}
	// A drop-in can empty ExecStart and put another command in its place, so
	// the key-loading command must be among the commands systemd will run,
	// with its failure failing the unit.
	loadKey := shellCommand(keyUnitText)
	shown, _ := b.capture("systemctl", "show", "-p", "ExecStart", "--value", keyUnit)
	if !strings.Contains(shown, "argv[]=/bin/sh -c "+loadKey+" ; ignore_errors=no") {
		b.fail("key unit", "%s does not run the key-loading command, so a drop-in overrides %s and the pool would stay locked after a reboot", keyUnit, keyUnitFile)
	}
	// The drop-in must hold exactly what the storage record gives, and systemd
	// must have loaded it.
	switch b.compareFile(dockerDropin, dockerDropinText) {
	case "absent":
		b.fail("docker drop-in", "%s is missing, so Docker could start before the pool mounts", dockerDropin)
	case "differs":
		b.showDiff(dockerDropin, dockerDropinText)
		b.fail("docker drop-in", "%s differs from the storage record's drop-in above, so Docker could start before the pool mounts", dockerDropin)
	}
	paths, _ := b.capture("systemctl", "show", "-p", "DropInPaths", "--value", "docker.service")
	loaded := false
	for _, p := range strings.FieldsFunc(paths, func(r rune) bool { return r == ' ' || r == '\n' }) {
		if p == dockerDropin {
			loaded = true
		}
	}
	if !loaded {
		b.fail("docker drop-in", "systemd does not load %s for docker.service, so Docker could start before the pool mounts", dockerDropin)
	}
	// A later drop-in can empty ExecStartPre and drop the guard with it, or
	// add it back with a "-" prefix that ignores its failure, so the guard
	// must be among the commands systemd will run, with its failure stopping
	// the start.
	guard := shellCommand(dockerDropinText)
	shown, _ = b.capture("systemctl", "show", "-p", "ExecStartPre", "--value", "docker.service")
	if !strings.Contains(shown, "argv[]=/bin/sh -c "+guard+" ; ignore_errors=no") {
		b.fail("docker drop-in", "docker.service does not run the mount guard before it starts, so another drop-in overrides %s", dockerDropin)
	}
}

// shellCommand is the command of a unit's ExecStart= or ExecStartPre=/bin/sh
// -c '...' line.
func shellCommand(unit string) string {
	for _, line := range sys.Lines(unit) {
		if m := extractCommandRE.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

var (
	// Port 22 from the jump host: `22`, `22/tcp` or the OpenSSH profile,
	// allowed or rate-limited, from the address itself or a network that
	// holds it. A rule scoped to one interface or one destination address may
	// not admit the address SSH arrives on, so it does not count.
	sshRuleRE = regexp.MustCompilePOSIX(`^(22(/tcp)?|OpenSSH) +(ALLOW|LIMIT)( IN)? +([0-9.]+(/[0-9]+)?)( |$)`)
	// Any rule: To, action, direction and the first word of From.
	ufwRuleRE = regexp.MustCompilePOSIX(`^(.*[^ ]) +(ALLOW|DENY|REJECT|LIMIT)( (IN|OUT|FWD))? +([^ ]+)`)
	portsRE   = regexp.MustCompile(`^[0-9][0-9,:]*$`)
)

func (b *bootstrap) checkSSH() {
	h := b.h
	r := h.Cmd("ufw", "status")
	if r.Code == 127 {
		b.fail("ufw active", "ufw is not installed")
	}
	h.Stderr.Write(r.Stderr)
	if !r.OK() {
		b.fail("ufw active", "could not read ufw status")
	}
	ufwStatus := r.Out()
	active := false
	for _, line := range sys.Lines(ufwStatus) {
		if line == "Status: active" {
			active = true
		}
	}
	if !active {
		b.fail("ufw active", "ufw is not active")
	}

	// UFW applies the first rule that matches, so a rule that denies or
	// rejects the jump host's SSH above the one admitting it shuts SSH out,
	// however the current session survives. Rules are read in order up to the
	// first of either.
	admitted := false
	denied := ""
	for _, line := range sys.Lines(ufwStatus) {
		// A rule's comment can hold any word, an action among them.
		line = sys.TrimSuffixLongest(line, " # ")
		if m := sshRuleRE.FindStringSubmatch(line); m != nil {
			if inNetwork(b.jump, m[5]) {
				admitted = true
				break
			}
			continue
		}
		m := ufwRuleRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if m[2] != "DENY" && m[2] != "REJECT" {
			continue
		}
		if dir := m[4]; dir != "" && dir != "IN" {
			continue
		}
		if strings.Contains(line, "(v6)") {
			continue
		}
		if m[5] != "Anywhere" && !inNetwork(b.jump, m[5]) {
			continue
		}
		if !mayCoverSSH(m[1]) {
			continue
		}
		denied = line
		break
	}
	if denied != "" {
		b.fail("ssh rule", "the UFW rule '%s' comes before any rule admitting port 22 from %s, and UFW applies the first that matches. This script changes no firewall rule; fix it by hand, keeping your current session open", denied, b.jump)
	}
	if !admitted {
		b.fail("ssh rule", "no UFW rule admits port 22 from %s on every interface and local address. This script changes no firewall rule; fix it by hand, keeping your current session open", b.jump)
	}
}

// mayCoverSSH is whether a UFW rule's To column may take in TCP port 22. Only
// a port list or range that leaves 22 out, or a UDP rule, is taken not to; an
// address alone, Anywhere and any application profile are taken to.
func mayCoverSSH(to string) bool {
	to = sys.TrimSuffixLongest(to, " on ")
	ports := sys.TrimPrefixLongest(to, " ")
	if strings.HasSuffix(ports, "/udp") {
		return false
	}
	ports = strings.TrimSuffix(ports, "/tcp")
	if !portsRE.MatchString(ports) {
		return true
	}
	// read -a with IFS=, drops one trailing empty field.
	items := strings.Split(strings.TrimSuffix(ports, ","), ",")
	for _, item := range items {
		if lo, hi, ok := strings.Cut(item, ":"); ok {
			// A bound test cannot read is an error, which the `||` chain
			// takes as false, as it does a bound that holds 22.
			if l, err := strconv.ParseInt(lo, 10, 64); err == nil && l > 22 {
				continue
			}
			if h, err := strconv.ParseInt(hi, 10, 64); err == nil && h < 22 {
				continue
			}
			return true
		}
		n, err := strconv.ParseInt(item, 10, 64)
		if err != nil || n == 22 {
			return true
		}
	}
	return false
}

var ipv4RE = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)

// ipv4ToInt is the address as a number. Octets are decimal, leading zeros
// and all, as 10# read them.
func ipv4ToInt(s string) (uint64, bool) {
	if !ipv4RE.MatchString(s) {
		return 0, false
	}
	var n uint64
	for _, o := range strings.Split(s, ".") {
		v, _ := strconv.ParseUint(o, 10, 64)
		if v > 255 {
			return 0, false
		}
		n = n<<8 | v
	}
	return n, true
}

var prefixRE = regexp.MustCompile(`^[0-9]{1,2}$`)

// inNetwork is whether an address is inside an address or network as UFW
// prints it.
func inNetwork(address, network string) bool {
	a, ok := ipv4ToInt(address)
	if !ok {
		return false
	}
	prefix := uint64(32)
	if strings.Contains(network, "/") {
		p := sys.TrimPrefixShortest(network, "/")
		if !prefixRE.MatchString(p) {
			return false
		}
		prefix, _ = strconv.ParseUint(p, 10, 64)
	}
	if prefix > 32 {
		return false
	}
	nw, ok := ipv4ToInt(sys.TrimSuffixShortest(network, "/"))
	if !ok {
		return false
	}
	mask := (uint64(0xFFFFFFFF) << (32 - prefix)) & 0xFFFFFFFF
	return a&mask == nw&mask
}

// checkDatasets: an existing dataset is never changed: a smaller quota on one
// that holds data is not something to apply unattended. Every difference is
// reported before the run stops, and nothing is created while any remains.
func (b *bootstrap) checkDatasets(datasets []dataset) {
	h := b.h
	mismatches := 0
	mismatch := func(ds, property, actual, expected string) {
		h.Warn("ERROR: %s: %s is %s, expected %s", ds, property, actual, expected)
		mismatches++
	}
	// What every existing dataset must be, parent or not: mounted where it
	// belongs, so that a dataset created under it lands on it, mounted again
	// at boot, and unlocked by the pool's key, the only one the key unit
	// loads at boot.
	checkExisting := func(ds, mountpoint string) {
		if a := b.datasetValue("mountpoint", ds); a != mountpoint {
			mismatch(ds, "mountpoint", a, mountpoint)
		}
		if a := b.datasetValue("mounted", ds); a != "yes" {
			mismatch(ds, "mounted", a, "yes")
		}
		if a := b.datasetValue("canmount", ds); a != "on" {
			mismatch(ds, "canmount", a, "on")
		}
		if a := b.datasetValue("encryptionroot", ds); a != pool {
			mismatch(ds, "encryptionroot", a, pool)
		}
	}
	// A quota above the six datasets caps them all together, and a
	// reservation there takes space they were promised, so the pool's root
	// dataset and the parents must set neither. zfs get -p reads none as 0.
	for _, name := range append([]string{""}, parents...) {
		ds := pool
		if name != "" {
			ds += "/" + name
		}
		if !h.Quiet("zfs", "list", "-H", "-o", "name", ds) {
			continue
		}
		for _, p := range []string{"quota", "reservation"} {
			if a := b.datasetValue(p, ds); a != "0" {
				mismatch(ds, p, a, "0")
			}
		}
		// The pool checks above cover the root dataset's mount and key.
		if name != "" {
			checkExisting(ds, poolMountpoint+"/"+name)
		}
	}
	for _, d := range datasets {
		ds := pool + "/fil-one/" + d.name
		if !h.Quiet("zfs", "list", "-H", "-o", "name", ds) {
			continue
		}
		// Its other size property must be none, which zfs get -p reads as 0.
		for _, p := range []string{"quota", "reservation"} {
			expected := "0"
			if p == d.property {
				expected = strconv.FormatInt(d.want, 10)
			}
			if a := b.datasetValue(p, ds); a != expected {
				mismatch(ds, p, a, expected)
			}
		}
		checkExisting(ds, poolMountpoint+"/fil-one/"+d.name)
	}
	if mismatches != 0 {
		b.fail("datasets", "%d dataset value(s) differ from this script's and were left alone.\n"+
			"       Change them by hand with 'zfs set' or 'zfs mount', or change this script, then run it again.\n"+
			"       A quota or reservation expected to be 0 is cleared with 'zfs set <property>=none'.\n"+
			"       A dataset with an encryption root of its own must be created again under the pool's key.", mismatches)
	}
}

// bashInt reads a decimal the way test's -lt does, leading zeros and all; a
// number too long for it compares as the largest.
func bashInt(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 1<<63 - 1
	}
	return n
}

// bashArith is the value of a string of digits in $((...)): octal with a
// leading zero, and wrapping at 64 bits.
func (b *bootstrap) bashArith(s string) int64 {
	base := uint64(10)
	if len(s) > 1 && s[0] == '0' {
		base = 8
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		d := uint64(s[i] - '0')
		if d >= base {
			b.h.Warn("%s: value too great for base (error token is \"%s\")", s, s)
			b.h.Exit(1)
		}
		n = n*base + d
	}
	return int64(n)
}
