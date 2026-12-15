package bootstrapprod

// The fakes and helpers the tests share, the port of
// tests/bootstrap-prod-us-east-2.testlib.sh.
//
// The command runs as root against a real pool, so here it runs against an
// in-process fake of zfs, zpool, docker, ufw, systemctl, git, lsinitramfs,
// update-initramfs, uname and diff. They answer from the fixture's fields and
// the runner records every call for the assertions. Files go to the case's
// own temporary root.

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// 7 TB, a round number so the expected values below can be checked by hand.
const (
	poolSizeBytes int64 = 7000000000000
	testMIB       int64 = 1048576
	testGIB       int64 = 1073741824
	// Documentation addresses (RFC 5737), never real ones.
	jumpAddr  = "192.0.2.10"
	otherAddr = "198.51.100.7"
)

// The values bootstrap must compute from poolSizeBytes: a percentage of the
// pool, rounded down to a whole MiB, or a fixed size.
var (
	expectPostgresReservation = poolSizeBytes * 20 / 100 / testMIB * testMIB
	expectOpenbaoReservation  = 10 * testGIB
	expectStateQuota          = 50 * testGIB
	expectCaddyQuota          = 1 * testGIB
	expectAlloyQuota          = 10 * testGIB
	expectPiriQuota           = 50 * testGIB
	expectSegmentsQuota       = poolSizeBytes * 5 / 100 / testMIB * testMIB
	expectBlobsQuota          = poolSizeBytes * 50 / 100 / testMIB * testMIB
	expectBlobBudget          = expectBlobsQuota * 80 / 100
)

// 300 GiB, written out so that a change to the arithmetic shows.
const expectZFSConf = "options zfs zfs_arc_max=322122547200"

// The command the key unit runs to load the pool's key.
const loadKeyCmd = "zfs get -H -o value keystatus data | grep -qx available || zfs load-key data"

// The mount guard the drop-in runs before Docker starts.
const guardCmd = "zfs list -H -o name data >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes"

// As systemctl show prints a command: its argv joined by spaces.
func execLine(argv, ignore string) string {
	return "{ path=/bin/sh ; argv[]=" + argv + " ; ignore_errors=" + ignore + " ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
}

// fixture is one case: a host that passes every check until the case changes
// it.
type fixture struct {
	*systest.Env

	checkout      string // what git says; "" when not in a checkout
	compose       string
	containers    string
	stopped       string
	zpoolImported bool
	zpool         map[string]string
	zpoolGetFails map[string]bool
	zpoolStatus   string
	statusFails   bool
	// Datasets and their properties. An unset quota or reservation reads 0,
	// which is what `zfs get -p` prints for none, and an unset mountpoint is
	// inherited from the nearest ancestor that sets one. An unset
	// encryptionroot reads data, as for a dataset that inherits the pool's
	// key, and an unset canmount reads on, its default.
	zfs              map[string]map[string]string
	getFails         map[string]bool
	createUnmounted  bool
	loadKeyFails     bool
	subnet           string // "" when the filone network does not exist
	daemonDown       bool
	psFails          bool
	restartFails     bool
	enabled          map[string]string
	dropins          string
	execStartPre     string
	keyExecStart     string
	ufwStatus        string
	initramfs        string
	lsinitramfsFails bool
	jump             string
	jumpUnset        bool

	status     int
	rootBefore string
}

// newCase is a fresh case: a host that passes every check, and no calls yet.
func newCase(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		Env:           systest.New(t),
		checkout:      "/opt/fil-one/infra-nodes",
		compose:       "2.40.3",
		zpoolImported: true,
		zpool: map[string]string{
			"health": "ONLINE", "size": fmt.Sprint(poolSizeBytes), "ashift": "12", "autotrim": "on",
		},
		zpoolGetFails: map[string]bool{},
		zfs:           map[string]map[string]string{},
		getFails:      map[string]bool{},
		enabled:       map[string]string{"zfs-load-key-data.service": "enabled"},
		dropins:       "/etc/systemd/system/docker.service.d/10-zfs-mounted.conf\n",
		execStartPre:  execLine("/bin/sh -c "+guardCmd, "no"),
		keyExecStart:  execLine("/bin/sh -c "+loadKeyCmd, "no"),
		jump:          jumpAddr,
	}
	f.Self = "/opt/fil-one/infra-nodes/bin/filone-host"
	f.writePoolStatus(poolStatus{}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
	for _, kv := range [][2]string{
		{"mountpoint", "/mnt/data"}, {"mounted", "yes"}, {"encryption", "aes-256-gcm"},
		{"keystatus", "available"}, {"keylocation", "file:///etc/zfs/keys/data.key"},
		{"compression", "lz4"}, {"atime", "off"}, {"xattr", "sa"}, {"acltype", "posix"},
	} {
		f.zfsSet("data", kv[0], kv[1])
	}
	f.writeKeyUnit(keyUnitText)
	f.writeDockerDropin(dockerDropinText)
	// The checkout's units, which sync_systemd_units installs.
	f.Write("/opt/fil-one/infra-nodes/systemd/filone-reconcile.service", "[Service]\nExecStart=/bin/true\n")
	f.Write("/opt/fil-one/infra-nodes/systemd/filone-reconcile.timer", "[Timer]\nOnCalendar=hourly\n")
	f.writeUFWStatus("22/tcp                     ALLOW       " + jumpAddr)
	f.Run.Default = f.answer
	f.rootBefore = f.rootTree()
	return f
}

func (f *fixture) zfsSet(ds, property, value string) {
	if f.zfs[ds] == nil {
		f.zfs[ds] = map[string]string{}
	}
	f.zfs[ds][property] = value
}

func (f *fixture) zfsProp(ds, property string) (string, bool) {
	v, ok := f.zfs[ds][property]
	return v, ok
}

func (f *fixture) writeKeyUnit(content string) {
	f.Write("/etc/systemd/system/zfs-load-key-data.service", content)
}

func (f *fixture) writeDockerDropin(content string) {
	f.Write("/etc/systemd/system/docker.service.d/10-zfs-mounted.conf", content)
}

// poolStatus varies the zpool status text: the counts of the pool's and the
// vdev's rows, a section after the pool's own tree, and the final errors
// line.
type poolStatus struct {
	poolRowCounts, vdevRowCounts, extra, dataErrors string
}

// writePoolStatus is zpool status for pool data with one mirror of the given
// members. A member is a name, name:STATE for one that is not ONLINE, or
// name:STATE:CKSUM for one that counts checksum errors. The status and scan
// lines carry tab-indented continuations, as real output does, which the
// command must not take for the config.
func (f *fixture) writePoolStatus(p poolStatus, members ...string) {
	or := func(s, def string) string {
		if s == "" {
			return def
		}
		return s
	}
	var b strings.Builder
	b.WriteString("  pool: data\n state: ONLINE\n")
	b.WriteString("status: Some supported and requested features are not enabled on the pool.\n")
	b.WriteString("\tThe pool can still be used, but some features are unavailable.\n")
	b.WriteString("  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Nov  8 00:24:02 2026\n")
	b.WriteString("config:\n\n")
	b.WriteString("\tNAME                    STATE     READ WRITE CKSUM\n")
	fmt.Fprintf(&b, "\tdata                    ONLINE       %s\n", or(p.poolRowCounts, "0     0     0"))
	fmt.Fprintf(&b, "\t  mirror-0              ONLINE       %s\n", or(p.vdevRowCounts, "0     0     0"))
	for _, m := range members {
		name, state, cksum := m, "ONLINE", "0"
		if n, rest, ok := strings.Cut(m, ":"); ok {
			name, state = n, rest
			if s, c, ok := strings.Cut(rest, ":"); ok {
				state, cksum = s, c
			}
		}
		fmt.Fprintf(&b, "\t    %-20s  %s       0     0     %s\n", name, state, cksum)
	}
	b.WriteString(p.extra)
	fmt.Fprintf(&b, "\nerrors: %s\n", or(p.dataErrors, "No known data errors"))
	f.zpoolStatus = b.String()
}

func (f *fixture) writeUFWStatus(rules ...string) {
	var b strings.Builder
	b.WriteString("Status: active\n\n")
	b.WriteString("To                         Action      From\n")
	b.WriteString("--                         ------      ----\n")
	for _, r := range rules {
		b.WriteString(r + "\n")
	}
	b.WriteString("80/tcp                     ALLOW       Anywhere\n")
	f.ufwStatus = b.String()
}

func ok(stdout string) sys.Result          { return systest.OK(stdout) }
func fail(code int, msg string) sys.Result { return systest.Fail(code, msg) }

// answer is every fake tool.
func (f *fixture) answer(c sys.Cmd) sys.Result {
	a := c.Argv
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	last := a[len(a)-1]
	switch a[0] {
	case "git":
		// Where git says the checkout the command runs from is.
		if strings.Join(a[1:], " ") != "-C /opt/fil-one/infra-nodes rev-parse --show-toplevel" || f.checkout == "" {
			return fail(1, "")
		}
		return ok(f.checkout + "\n")
	case "zfs":
		return f.answerZFS(a, last)
	case "zpool":
		if !f.zpoolImported {
			return fail(1, "cannot open 'data': no such pool\n")
		}
		switch arg(1) {
		case "list":
			return ok("data\n")
		case "get":
			prop := a[len(a)-2]
			if f.zpoolGetFails[prop] {
				return fail(1, "stub zpool: get "+prop+" failed\n")
			}
			return ok(f.zpool[prop] + "\n")
		case "status":
			if f.statusFails {
				return fail(1, "stub zpool: status failed\n")
			}
			return ok(f.zpoolStatus)
		}
		return ok("")
	case "docker":
		switch arg(1) + " " + arg(2) {
		case "compose version":
			return ok(f.compose + "\n")
		case "network inspect":
			if f.subnet == "" {
				return fail(1, "network filone not found\n")
			}
			if arg(3) == "-f" {
				return ok(f.subnet + "\n")
			}
			return ok("[]\n")
		case "network create":
			f.subnet = arg(4)
			return ok("")
		case "info ":
			if f.daemonDown {
				return fail(1, "Cannot connect to the Docker daemon\n")
			}
			return ok("")
		case "ps -aq":
			if f.psFails {
				return fail(1, "Cannot connect to the Docker daemon\n")
			}
			return ok(f.containers + f.stopped)
		}
		return ok("")
	case "systemctl":
		switch arg(1) {
		// is-enabled exits 0 for static, indirect and the other states
		// systemctl documents with 0, not only for enabled.
		case "is-enabled":
			state, found := f.enabled[arg(2)]
			if !found {
				state = "disabled"
			}
			r := ok(state + "\n")
			switch state {
			case "enabled", "enabled-runtime", "static", "indirect", "alias", "generated", "transient":
			default:
				r.Code = 1
			}
			return r
		case "show":
			line := strings.Join(a, " ")
			switch {
			case strings.Contains(line, "DropInPaths"):
				return ok(f.dropins)
			case strings.Contains(line, "ExecStartPre"):
				return ok(f.execStartPre)
			case strings.Contains(line, "ExecStart"):
				return ok(f.keyExecStart)
			}
			return fail(1, "")
		case "restart":
			if f.restartFails {
				return fail(1, "")
			}
		}
		return ok("")
	case "ufw":
		if strings.Join(a[1:], " ") == "status" {
			return ok(f.ufwStatus)
		}
		return ok("")
	case "lsinitramfs":
		if f.lsinitramfsFails {
			return fail(1, "")
		}
		return ok(f.initramfs)
	case "uname":
		if arg(1) == "-r" {
			return ok("7.0.0-1-generic\n")
		}
		return fail(1, "")
	case "diff":
		return fakeDiff(a[2], c.Stdin)
	}
	return ok("")
}

func (f *fixture) answerZFS(a []string, ds string) sys.Result {
	switch a[1] {
	case "list":
		if f.zfs[ds] == nil {
			return fail(1, "cannot open '"+ds+"': dataset does not exist\n")
		}
		return ok(ds + "\n")
	case "get":
		prop := a[len(a)-2]
		if f.getFails[prop] {
			return fail(1, "stub zfs: get "+prop+" failed\n")
		}
		if f.zfs[ds] == nil {
			return fail(1, "cannot open '"+ds+"': dataset does not exist\n")
		}
		if v, ok2 := f.zfsProp(ds, prop); ok2 {
			return ok(v + "\n")
		}
		switch prop {
		case "mountpoint":
			d, rest := ds, ""
			for {
				if v, set := f.zfsProp(d, "mountpoint"); set {
					return ok(v + rest + "\n")
				}
				if !strings.Contains(d, "/") {
					return ok("-\n")
				}
				rest = "/" + sys.TrimPrefixLongest(d, "/") + rest
				d = sys.TrimSuffixShortest(d, "/")
			}
		case "quota", "reservation":
			return ok("0\n")
		case "encryptionroot":
			return ok("data\n")
		case "canmount":
			return ok("on\n")
		}
		return ok("-\n")
	case "create":
		var props []string
		for i := 2; i < len(a)-1; i++ {
			switch a[i] {
			case "-o":
				props = append(props, a[i+1])
				i++
			case "-p":
			default:
				return fail(2, "stub zfs: unexpected create argument "+a[i]+"\n")
			}
		}
		if f.zfs[ds] != nil {
			return fail(1, "cannot create '"+ds+"': dataset already exists\n")
		}
		mounted := "yes"
		if f.createUnmounted {
			mounted = "no"
		}
		for p := ds; strings.Contains(p, "/"); p = sys.TrimSuffixShortest(p, "/") {
			if f.zfs[p] == nil {
				f.zfsSet(p, "mounted", mounted)
			}
		}
		for _, pair := range props {
			k, v, _ := strings.Cut(pair, "=")
			f.zfsSet(ds, k, v)
		}
		return ok("")
	case "load-key":
		if a[2] != "-n" {
			return fail(2, "stub zfs: load-key without -n\n")
		}
		if f.loadKeyFails {
			return fail(255, "Key load error: Failed to open key material file.\n")
		}
	}
	return ok("")
}

// fakeDiff stands in for diff -u <file> -: the lines only the file has, with
// -, and the lines only stdin has, with +.
func fakeDiff(path string, stdin []byte) sys.Result {
	old, _ := os.ReadFile(path)
	oldLines, newLines := sys.Lines(string(old)), sys.Lines(string(stdin))
	in := func(l string, set []string) bool {
		for _, s := range set {
			if s == l {
				return true
			}
		}
		return false
	}
	var b strings.Builder
	b.WriteString("--- " + path + "\n+++ -\n")
	for _, l := range oldLines {
		if !in(l, newLines) {
			b.WriteString("-" + l + "\n")
		}
	}
	for _, l := range newLines {
		if !in(l, oldLines) {
			b.WriteString("+" + l + "\n")
		}
	}
	return sys.Result{Code: 1, Stdout: []byte(b.String())}
}

// run runs the command with the case's JUMP_HOST_ADDRESS, or with none.
func (f *fixture) run() {
	if f.jumpUnset {
		f.Env.Env.Unset("JUMP_HOST_ADDRESS")
	} else {
		f.Env.Env.Set("JUMP_HOST_ADDRESS", f.jump)
	}
	f.status = f.Main(func() { Main(f.Host, nil) })
}

// --- Assertions --------------------------------------------------------------

func (f *fixture) called(pattern string) bool {
	re := regexp.MustCompile(pattern)
	for _, l := range f.Run.Lines() {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func (f *fixture) callCount(pattern string) int {
	re := regexp.MustCompile(pattern)
	n := 0
	for _, l := range f.Run.Lines() {
		if re.MatchString(l) {
			n++
		}
	}
	return n
}

func (f *fixture) failed() bool          { return f.status != 0 }
func (f *fixture) succeeded() bool       { return f.status == 0 }
func (f *fixture) said(s string) bool    { return strings.Contains(f.Err.String(), s) }
func (f *fixture) printed(s string) bool { return strings.Contains(f.Out.String(), s) }

func (f *fixture) propIs(ds, property, value string) bool {
	v, set := f.zfsProp(ds, property)
	return set && v == value
}

// rootFiles is every file under the case's root with its checksum.
func (f *fixture) rootFiles() string {
	var lines []string
	filepath.WalkDir(f.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			data, _ := os.ReadFile(p)
			lines = append(lines, fmt.Sprintf("%x %s", sha256.Sum256(data), strings.TrimPrefix(p, f.Root)))
		}
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// rootTree is every path under the case's root with its mode, then every
// file with its checksum.
func (f *fixture) rootTree() string {
	var lines []string
	filepath.WalkDir(f.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			info, _ := d.Info()
			lines = append(lines, fmt.Sprintf("%v %s", info.Mode(), strings.TrimPrefix(p, f.Root)))
		}
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n" + f.rootFiles()
}

// rootUnchanged is whether the case's root is as newCase, or the case's last
// resnapshot, left it.
func (f *fixture) rootUnchanged() bool { return f.rootTree() == f.rootBefore }

// resnapshot takes the root as the case has prepared it as the state a
// failed check must leave alone.
func (f *fixture) resnapshot() { f.rootBefore = f.rootTree() }

// changesPattern is anything that would change the host. A file the command
// writes shows in rootUnchanged instead.
const changesPattern = `^(zfs (create|set|destroy|inherit|rename)|zpool (set|export|import)|docker network (create|rm)|systemctl (restart|start|stop|enable|disable|daemon-reload)|update-initramfs)`

func (f *fixture) changedNothing() bool { return !f.called(changesPattern) && f.rootUnchanged() }

// onlyUFWStatus: the command must never change a firewall rule; only `ufw
// status` is allowed.
func (f *fixture) onlyUFWStatus() bool {
	for _, l := range f.Run.Lines() {
		if strings.HasPrefix(l, "ufw ") && l != "ufw status" {
			return false
		}
	}
	return true
}

// expectCheckFailure: a verify failure dies, names its check, and changes
// nothing.
func (f *fixture) expectCheckFailure(check string) {
	f.T.Helper()
	f.run()
	f.Check(f.failed(), "exits non-zero")
	f.Check(f.said("check '"+check+"' failed"), "names the check '%s'", check)
	f.Check(f.changedNothing(), "changes nothing")
	f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")
}

// expectSuccess is a run the checks let through.
func (f *fixture) expectSuccess() {
	f.T.Helper()
	f.run()
	f.Check(f.succeeded(), "succeeds")
	f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")
}

// cases runs each case as a parallel subtest on a fresh fixture.
func cases(t *testing.T, cs []testCase) {
	t.Parallel()
	for _, c := range cs {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.fn(newCase(t))
		})
	}
}

type testCase struct {
	name string
	fn   func(f *fixture)
}
