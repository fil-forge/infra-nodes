package blobsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// machine is one machine of a node with machines a and b, at documentation
// addresses (RFC 5737), as the commands on it see it. The fields a case does
// not set are a standby whose peer has committed its keys.
type machine struct {
	t    *testing.T
	own  string
	root string
	host *node.Host
	out  bytes.Buffer
	errs bytes.Buffer

	calls []string // every call that changes something, in order

	active       bool   // filone-active.target runs
	roleEnforced bool   // FILONE_ACTIVE_ROLE in node.conf
	unmounted    bool   // the data directory is on the root disk
	sshd         string // what sshd -T prints
	original     string // SSH_ORIGINAL_COMMAND

	claim        string   // filone-claim.service's state
	compose      string   // the apps project, as docker compose config prints it
	containers   []string // the ones that run
	dockerDown   bool     // Docker does not answer
	timerFails   bool     // systemd refuses to enable or disable the timer
	rsyncExit    int
	rrsyncExit   int
	timerEnabled bool
	timerStopped bool // it is enabled and does not run
	// What the other machine answers when asked what it is; "" is no answer.
	peerState string
	// The other machine's forced command, in place of that answer.
	peerServe forcedCommand
	// The data directory's free space at each reading, in GiB; the last one
	// stays. A machine with none set has room.
	free []uint64
	// rsync runs until it is stopped.
	rsyncHangs bool
	// What rsync found when it ran: whether the seeding marker was there, and
	// the report's series.
	seedingAtRsync bool
	reportAtRsync  string
}

// noon is when a test's first clock reading is. Each reading is seven seconds
// after the one before.
var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

const (
	peerKey = "ssh-ed25519 AAAAPEERKEY"
	hostKey = "ssh-ed25519 AAAAHOSTKEY"
)

var addresses = map[string]string{"a": "192.0.2.10", "b": "192.0.2.20"}

func newMachine(t *testing.T, own string) *machine {
	m := &machine{t: t, own: own, root: t.TempDir(), roleEnforced: true, claim: "inactive",
		sshd: "authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2\n"}
	// piri-0's source is as compose prints one that starts with a variable: with
	// the project directory in front. piri-1's is a plain path.
	m.compose = fmt.Sprintf(`{"services": {
		"ingot": {"volumes": [{"type": "bind", "source": "/var/lib/fil-one/ingot", "target": "/data"}]},
		"piri-1": {"volumes": [{"type": "bind", "source": "%s/piri-1", "target": "/data/piri"}]},
		"piri-0": {"volumes": [{"type": "bind", "source": "%s/${FILONE_DATA_DIR}/piri-0", "target": "/data/piri"}]}}}`,
		m.path("data"), m.path("checkout/nodes/staging/test/apps"))
	m.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\n")
	for letter, address := range addresses {
		m.write(m.machineFile(letter, "machine.env"), fmt.Sprintf(
			"FILONE_CONTROL_DIR=%s\nFILONE_DATA_DIR=%s\nOPENBAO_ADDRESS=%s\n", m.path("control"), m.path("data"), address))
		m.write(m.machineFile(letter, "blob-sync.pub"), "ssh-ed25519 AAAA"+strings.ToUpper(letter)+"KEY any comment\n")
		m.write(m.machineFile(letter, "ssh_host_ed25519_key.pub"), "ssh-ed25519 AAAA"+strings.ToUpper(letter)+"HOST root@host\n")
	}
	m.write("etc/ssh/ssh_host_ed25519_key.pub", hostKey+" root@host\n")
	for _, store := range []string{"piri-0/pdp/datastore", "piri-0/ipni", "piri-1/pdp/datastore", "piri-1/ipni"} {
		m.write("data/"+store+"/SHARDING", "/repo/flatfs/shard/v1/next-to-last/2\n")
	}
	if err := os.MkdirAll(m.path("control"), 0o755); err != nil {
		t.Fatal(err)
	}

	h := node.New()
	run := h.Run
	h.Root, h.Out, h.Err = m.root, &m.out, &m.errs
	h.Docker, h.Systemd = docker{machine: m}, systemd{machine: m}
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	readings := 0
	h.Now = func() time.Time {
		readings++
		return noon.Add(time.Duration(readings-1) * 7 * time.Second)
	}
	h.Device = func(path string) (uint64, error) {
		if path == "/" || m.unmounted && path == m.path("data") {
			return 1, nil
		}
		return 2, nil
	}
	h.Run = func(command node.Command) node.Result {
		if command.Name == "bash" {
			return run(command) // reads the configuration
		}
		return m.answer(command)
	}
	h.FreeBytes = func(path string) (uint64, error) {
		if path != m.path("data") {
			t.Errorf("asked for the free space of %s", path)
		}
		if len(m.free) == 0 {
			return 1 << 50, nil
		}
		free := m.free[0]
		if len(m.free) > 1 {
			m.free = m.free[1:]
		}
		return free << 30, nil
	}
	m.host = h
	return m
}

func (m *machine) path(name string) string { return filepath.Join(m.root, name) }
func (m *machine) peer() string            { return strings.Trim("ab", m.own) }
func (m *machine) machineFile(letter, name string) string {
	return "checkout/nodes/staging/test/machines/" + letter + "/" + name
}

func (m *machine) write(name, content string) {
	m.t.Helper()
	path := m.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) read(name string) string {
	content, err := os.ReadFile(m.path(name))
	if err != nil && !os.IsNotExist(err) {
		m.t.Fatal(err)
	}
	return string(content)
}

// at sets when a file under the control directory was written, in minutes
// before the test's noon.
func (m *machine) at(name string, minutesAgo int) {
	m.t.Helper()
	m.write("control/"+name, "")
	when := noon.Add(-time.Duration(minutesAgo) * time.Minute)
	if err := os.Chtimes(m.path("control/"+name), when, when); err != nil {
		m.t.Fatal(err)
	}
}

func ok(output string) node.Result { return node.Result{Stdout: output} }

func fails(code int, message string) node.Result { return node.Result{Code: code, Stderr: message} }

func (m *machine) answer(command node.Command) node.Result {
	line := strings.Join(append([]string{filepath.Base(command.Name)}, command.Args...), " ")
	switch {
	case strings.HasPrefix(line, "docker compose ") && strings.HasSuffix(line, " config --no-interpolate --format json"):
		return ok(m.compose)
	case strings.HasPrefix(line, "rsync "):
		m.calls = append(m.calls, line)
		// The lock, so that it lasts as long as rsync does.
		if len(command.ExtraFiles) != 1 || command.ExtraFiles[0].Name() != m.path("run/fil-one/blob-sync.lock") {
			m.t.Errorf("rsync ran without the pass's lock")
		}
		// The statistics are read in English.
		if !slices.Contains(command.Env, "LC_ALL=C") {
			m.t.Errorf("rsync ran without LC_ALL=C: %q", command.Env)
		}
		_, err := os.Stat(m.path("control/blob-sync-seeding"))
		m.seedingAtRsync = err == nil
		m.reportAtRsync = m.samples()
		if m.rsyncHangs {
			select {
			case <-command.Context.Done():
				return fails(-1, "")
			case <-time.After(10 * time.Second):
				m.t.Error("rsync was not stopped")
			}
		}
		return node.Result{Code: m.rsyncExit, Stderr: "rsync's own words\n",
			Stdout: "Number of files: 10\nTotal transferred file size: 1234 bytes\n"}
	case line == "sshd -T":
		return ok(m.sshd)
	case strings.HasPrefix(line, "rrsync "):
		m.calls = append(m.calls, line)
		if !slices.Contains(command.Env, "SSH_ORIGINAL_COMMAND="+m.original) {
			m.t.Errorf("rrsync did not get the peer's command: %q", command.Env)
		}
		return node.Result{Code: m.rrsyncExit}
	}
	m.t.Errorf("unexpected command: %s", line)
	return fails(127, "")
}

// docker and systemd answer what no case expects to be asked with a panic.
type docker struct {
	node.Docker
	*machine
}

func (d docker) ListRunning() ([]string, error) {
	if d.dockerDown {
		return nil, errors.New("Cannot connect to the Docker daemon")
	}
	return d.containers, nil
}

type systemd struct {
	node.Systemd
	*machine
}

func (s systemd) IsActive(unit string) bool {
	if unit == timer {
		return s.ActiveState(unit) == "active"
	}
	if unit != node.ActiveTarget {
		s.t.Errorf("asked whether %s is active", unit)
	}
	return s.active
}

func (s systemd) IsEnabled(unit string) bool {
	if unit != timer {
		s.t.Errorf("asked whether %s is enabled", unit)
	}
	return s.timerEnabled
}

func (s systemd) ActiveState(unit string) string {
	if unit == timer {
		if s.timerEnabled && !s.timerStopped {
			return "active"
		}
		return "inactive"
	}
	if unit != claimService {
		s.t.Errorf("asked for the state of %s", unit)
	}
	return s.claim
}

func (s systemd) EnableNow(unit string) error {
	if s.timerFails {
		return errors.New("access denied")
	}
	s.calls = append(s.calls, "systemctl enable --now "+unit)
	return nil
}

// Stop fails, as for a unit that systemd has not loaded.
func (s systemd) Stop(units ...string) error {
	s.calls = append(s.calls, "systemctl stop "+strings.Join(units, " "))
	return errors.New("not loaded")
}

func (s systemd) DisableNow(unit string) error {
	if s.timerFails {
		return errors.New("access denied")
	}
	s.calls = append(s.calls, "systemctl disable --now "+unit)
	return nil
}

func (m *machine) run(command func(*node.Host) error) error {
	m.t.Helper()
	m.write("etc/fil-one/node.conf", fmt.Sprintf(
		"FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=%s\nFILONE_ACTIVE_ROLE=%t\n",
		m.path("checkout"), m.own, m.roleEnforced))
	m.t.Setenv("SSH_ORIGINAL_COMMAND", m.original)
	return command(m.host)
}

func (m *machine) refuses(err error, message string) {
	m.t.Helper()
	if err == nil {
		m.t.Fatalf("succeeded, and should have failed with %q\n%s", message, m.out.String())
	}
	if !strings.Contains(err.Error(), message) {
		m.t.Errorf("failed with %q, not %q", err, message)
	}
}

func (m *machine) says(message string) {
	m.t.Helper()
	if !strings.Contains(m.out.String()+m.errs.String(), message) {
		m.t.Errorf("did not say %q:\n%s%s", message, m.out.String(), m.errs.String())
	}
}

func (m *machine) made(calls ...string) {
	m.t.Helper()
	if !slices.Equal(m.calls, calls) {
		m.t.Errorf("made the calls\n  %s\nnot\n  %s", strings.Join(m.calls, "\n  "), strings.Join(calls, "\n  "))
	}
}

// --- keygen ------------------------------------------------------------------

func TestKeygenMakesAKeyOnlyRootReadsAndPrintsWhatToCommit(t *testing.T) {
	m := newMachine(t, "b")
	if err := m.run(Keygen); err != nil {
		t.Fatal(err)
	}
	m.made()
	for name, mode := range map[string]os.FileMode{"blob-sync-key": 0o400, "blob-sync-key.pub": 0o644} {
		if info, err := os.Stat(m.path("etc/fil-one/" + name)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v (%v), and its mode should be %v", name, info, err, mode)
		}
	}
	private := m.read("etc/fil-one/blob-sync-key")
	key, err := ssh.ParsePrivateKey([]byte(private))
	if err != nil {
		t.Fatal(err)
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key.PublicKey())))
	if got, want := m.read("etc/fil-one/blob-sync-key.pub"), public+" filone-blob-sync-b\n"; got != want {
		t.Errorf("the public key is %q, not %q", got, want)
	}
	want := "nodes/staging/test/machines/b/blob-sync.pub\n" + public + "\n" +
		"nodes/staging/test/machines/b/ssh_host_ed25519_key.pub\n" + hostKey + "\n"
	if !strings.Contains(m.out.String(), want) {
		t.Errorf("printed\n%s\nwithout\n%s", m.out.String(), want)
	}
	for _, line := range strings.Fields(private) {
		if strings.Contains(m.out.String()+m.errs.String(), line) {
			t.Fatal("printed a part of the private key")
		}
	}
}

func TestKeygenMakesAKeyThatOpenSSHReads(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("needs ssh-keygen")
	}
	m := newMachine(t, "b")
	if err := m.run(Keygen); err != nil {
		t.Fatal(err)
	}
	// Alone, so that ssh-keygen reads the private key and not the file next to it.
	alone := filepath.Join(t.TempDir(), "key")
	if err := os.Rename(m.path("etc/fil-one/blob-sync-key"), alone); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", alone).CombinedOutput()
	if want := m.read("etc/fil-one/blob-sync-key.pub"); err != nil || string(out) != want {
		t.Errorf("ssh-keygen reads the public key %q (%v), not %q", out, err, want)
	}
}

func TestKeygenLeavesNoKeyWhosePublicHalfItCouldNotWrite(t *testing.T) {
	m := newMachine(t, "b")
	// A directory in the public key's place.
	m.write("etc/fil-one/blob-sync-key.pub/any", "")
	m.refuses(m.run(Keygen), "could not write "+m.path("etc/fil-one/blob-sync-key"))
	if exists(m.path("etc/fil-one/blob-sync-key")) {
		t.Error("left a private key, which the next run would keep")
	}
}

func TestKeygenKeepsAKeyThatExistsAndPrintsItAgain(t *testing.T) {
	m := newMachine(t, "b")
	m.write("etc/fil-one/blob-sync-key", "PRIVATE\n")
	m.write("etc/fil-one/blob-sync-key.pub", "ssh-ed25519 AAAAEARLIER comment\n")
	if err := m.run(Keygen); err != nil {
		t.Fatal(err)
	}
	if got := m.read("etc/fil-one/blob-sync-key"); got != "PRIVATE\n" {
		t.Error("replaced the key")
	}
	m.says("ssh-ed25519 AAAAEARLIER\n")
}

func TestKeygenRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*machine)
		message string
	}{
		"a machine with no SSH host key": {func(m *machine) { os.Remove(m.path("etc/ssh/ssh_host_ed25519_key.pub")) },
			"ssh_host_ed25519_key.pub"},
		"a node with one machine": {func(m *machine) { os.RemoveAll(m.path("checkout/nodes/staging/test/machines/a")) },
			"no other machine"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "b")
			test.change(m)
			m.refuses(m.run(Keygen), test.message)
			if exists(m.path("etc/fil-one/blob-sync-key")) {
				t.Error("made a key")
			}
		})
	}
}

// --- install -----------------------------------------------------------------

const (
	authorized = "root/.ssh/authorized_keys2"
	knownHosts = "etc/fil-one/blob-sync-known-hosts"
)

func TestInstallTrustsThePeersCommittedKeys(t *testing.T) {
	m := newMachine(t, "b")
	m.write("root/.ssh/authorized_keys", "ssh-ed25519 AAAAOPERATOR operator\n")
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	want := header + `restrict,from="192.0.2.10",command="/usr/local/bin/appliancectl blob-sync serve" ssh-ed25519 AAAAAKEY filone-blob-sync-a` + "\n"
	if got := m.read(authorized); got != want {
		t.Errorf("authorized_keys2 is\n%s\nnot\n%s", got, want)
	}
	if info, err := os.Stat(m.path(authorized)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("authorized_keys2's mode is %v (%v), not 0600", info.Mode().Perm(), err)
	}
	if got, want := m.read(knownHosts), "192.0.2.10 ssh-ed25519 AAAAAHOST\n"; got != want {
		t.Errorf("the known hosts are %q, not %q", got, want)
	}
	if got := m.read("root/.ssh/authorized_keys"); got != "ssh-ed25519 AAAAOPERATOR operator\n" {
		t.Errorf("the operators' authorized_keys changed to %q", got)
	}
}

func TestInstallLeavesAnAuthorizedKeysFileItDidNotWrite(t *testing.T) {
	m := newMachine(t, "b")
	m.write(authorized, "ssh-ed25519 AAAAOPERATOR operator\n")
	m.refuses(m.run(Install), "was not written by appliancectl")
	if got := m.read(authorized); got != "ssh-ed25519 AAAAOPERATOR operator\n" {
		t.Errorf("authorized_keys2 changed to %q", got)
	}
}

func TestInstallRefusesACommittedKeyThatIsNotOneEd25519Key(t *testing.T) {
	for name, content := range map[string]string{
		// Options in front of the key would widen what the peer may do.
		"a key with options":    `command="/bin/sh" ssh-ed25519 AAAAAKEY` + "\n",
		"two keys":              "ssh-ed25519 AAAAAKEY\nssh-ed25519 AAAAOTHER\n",
		"a key of another type": "ssh-rsa AAAAAKEY\n",
		// A quote would end the options this file is written with.
		"a key with a quote": "ssh-ed25519 AAAA\"KEY\n",
		"an empty file":      "",
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "b")
			m.write(m.machineFile("a", "blob-sync.pub"), content)
			m.refuses(m.run(Install), "machines/a/blob-sync.pub")
			if got := m.read(authorized); got != "" {
				t.Errorf("wrote authorized_keys2: %q", got)
			}
		})
	}
}

func TestInstallStopsTrustingAPeerWhoseCommittedKeyIsRefused(t *testing.T) {
	m := newMachine(t, "b")
	m.write(authorized, header+"an earlier line\n")
	m.write(knownHosts, "an earlier line\n")
	m.write(m.machineFile("a", "blob-sync.pub"), "ssh-rsa AAAAAKEY\n")
	m.refuses(m.run(Install), "machines/a/blob-sync.pub")
	if got := m.read(authorized) + m.read(knownHosts); got != "" {
		t.Errorf("left %q", got)
	}
}

func TestInstallRefusesAPeerAddressThatIsNoAddress(t *testing.T) {
	m := newMachine(t, "b")
	// A quote would end the from= option the address is written into.
	m.write(m.machineFile("a", "machine.env"), `OPENBAO_ADDRESS=192.0.2.10",command="/bin/sh`+"\n")
	m.refuses(m.run(Install), "is not an IP address")
	if got := m.read(authorized); got != "" {
		t.Errorf("wrote authorized_keys2: %q", got)
	}
}

func TestInstallRemovesItsFilesWhereThePeerIsNotTrusted(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*machine)
		message string
	}{
		"a peer that committed no key": {func(m *machine) { os.Remove(m.path(m.machineFile("a", "blob-sync.pub"))) },
			"machine a has committed no blob-sync.pub"},
		"a peer that committed no host key": {func(m *machine) { os.Remove(m.path(m.machineFile("a", "ssh_host_ed25519_key.pub"))) },
			"machine a has committed no ssh_host_ed25519_key.pub"},
		"a machine without the role switch": {func(m *machine) { m.roleEnforced = false },
			"FILONE_ACTIVE_ROLE is not true"},
		"a node whose Piris keep blobs in object storage": {func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\nPIRI_S3_ENDPOINT=\n")
		}, "object storage"},
		"a node with one machine": {func(m *machine) { os.RemoveAll(m.path("checkout/nodes/staging/test/machines/a")) },
			"no other machine"},
		"a node that lost its machines directory": {func(m *machine) { os.RemoveAll(m.path("checkout/nodes/staging/test/machines")) },
			"no other machine"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "b")
			m.write(authorized, header+"an earlier line\n")
			m.write(knownHosts, "an earlier line\n")
			test.change(m)
			if err := m.run(Install); err != nil {
				t.Fatal(err)
			}
			m.says(test.message)
			if got := m.read(authorized) + m.read(knownHosts); got != "" {
				t.Errorf("left %q", got)
			}
		})
	}
}

func TestInstallRecordsTheClaimOfAMachineThatHoldsTheRoleWithoutOne(t *testing.T) {
	m := newMachine(t, "b")
	// It took the role before claims were recorded.
	m.active = true
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	if !exists(m.path("control/active-role-claimed")) {
		t.Error("recorded no claim")
	}
}

func TestInstallLeavesTheClaimOfAMachineWithoutTheRoleAlone(t *testing.T) {
	m := newMachine(t, "b")
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	if got := m.read("control/active-role-claimed"); got != "" {
		t.Errorf("recorded a claim: %q", got)
	}
}

func TestInstallWarnsWhenSshdDoesNotReadItsFile(t *testing.T) {
	m := newMachine(t, "b")
	m.sshd = "authorizedkeysfile .ssh/authorized_keys\n"
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.says("sshd does not read .ssh/authorized_keys2")
}

func TestInstallSaysWhenThisMachineHasNoKey(t *testing.T) {
	m := newMachine(t, "b")
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.says("'appliancectl blob-sync keygen' makes this machine's key")
	// Every pass would fail.
	m.made()
}

// --- serve -------------------------------------------------------------------

// What rsync 3.2.8 sends for a pull, up to the paths.
const sender = "rsync --server --sender -WtrRe.LsfxCIvu --timeout=120 . "

const pulls = sender + "piri-0/pdp/datastore/ piri-0/ipni/ piri-1/pdp/datastore/ piri-1/ipni/"

func TestRanAppsLastTellsAMachinesOwnBlobsFromACopy(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*machine)
		want   bool
	}{
		"holds the role":                   {func(m *machine) { m.active = true }, true},
		"claimed the role since its pull":  {func(m *machine) { m.at("blob-sync-pulled", 10); m.at("active-role-claimed", 5) }, true},
		"pulled since it claimed the role": {func(m *machine) { m.at("blob-sync-pulled", 5) }, false},
		"never claimed the role":           {func(*machine) {}, false},
	} {
		m := newMachine(t, "b")
		test.change(m)
		var ran bool
		err := m.run(func(h *node.Host) (err error) {
			if err = h.Init(); err == nil {
				ran, err = RanAppsLast(h)
			}
			return err
		})
		if err != nil || ran != test.want {
			t.Errorf("%s: %t %v, not %t", name, ran, err, test.want)
		}
	}
}

func TestServeHandsThePeerTheStoresOfTheMachineThatRanTheAppsLast(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"the machine that holds the role": func(m *machine) { m.active = true },
		"a machine that claimed the role since it last pulled": func(m *machine) {
			m.at("blob-sync-pulled", 10)
			m.at("active-role-claimed", 5)
		},
		"a machine that claimed the role and never pulled": func(m *machine) { m.at("active-role-claimed", 5) },
		// Its clock was set back between the pull and the claim.
		"a machine whose claim reads as older than its last pull": func(m *machine) {
			m.at("active-role-claimed", 10)
			m.at("blob-sync-pulled", 5)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "a")
			m.original = pulls
			change(m)
			if err := m.run(Serve); err != nil {
				t.Fatal(err)
			}
			m.made("rrsync -ro " + m.path("data"))
			// The rsync protocol runs on stdout.
			if m.out.Len() != 0 {
				t.Errorf("wrote to stdout: %q", m.out.String())
			}
		})
	}
}

// The rsync that pulls takes the status of the command it ran here for the
// sender's, so serve has to end as rrsync did: with any other status a pass
// that met vanished files reads as one that failed.
func TestServeEndsWithTheStatusRrsyncEndedWith(t *testing.T) {
	for name, status := range map[string]int{
		"files that were gone before they were sent": 24,
		"a transfer that failed in part":             23,
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "a")
			m.original = pulls
			m.active = true
			m.rrsyncExit = status
			err := m.run(Serve)
			var got RsyncStatus
			if !errors.As(err, &got) || int(got) != status {
				t.Errorf("serve ended with %v, not with rrsync's status %d", err, status)
			}
		})
	}
}

func TestServeRefuses(t *testing.T) {
	served := func(m *machine) { m.active = true }
	for name, test := range map[string]struct {
		change   func(*machine)
		original string
		message  string
	}{
		"a machine that never held the role": {func(*machine) {}, pulls, "did not run the apps last"},
		"a machine whose first copy never finished": {func(m *machine) {
			m.active = true
			m.at("blob-sync-seeding", 5)
		}, pulls, "never finished its first copy"},
		"a machine without the role switch": {func(m *machine) { m.active, m.roleEnforced = true, false },
			pulls, "FILONE_ACTIVE_ROLE is not true"},
		"an unmounted data directory": {func(m *machine) { m.active, m.unmounted = true, true },
			pulls, "is not mounted"},
		"a store Piri has not opened": {func(m *machine) {
			m.active = true
			os.Remove(m.path("data/piri-1/ipni/SHARDING"))
		}, pulls, "piri-1/ipni holds no SHARDING file"},
		"no command":      {served, "", "only answers a blob-sync pull"},
		"another command": {served, "cat /etc/shadow", "only answers a blob-sync pull"},
		// Without --sender the peer would write here.
		"a push":  {served, "rsync --server -WtrRe.LsfxCIvu --timeout=120 . piri-0/ipni/", "only answers a blob-sync pull"},
		"no path": {served, strings.TrimSpace(sender), "only answers a blob-sync pull"},
		// rsync would read the names of the files to send from the keystore, and
		// say which of them it could not find.
		"a list of files to send": {served, "rsync --server --sender -WtrRe.LsfxCIvu --timeout=120 --files-from=piri-0/wallet/key . piri-0/ipni/",
			"only answers a blob-sync pull"},
		"an option in place of the timeout": {served, "rsync --server --sender -WtrRe.LsfxCIvu --files-from=piri-0/wallet/key . piri-0/ipni/",
			"only answers a blob-sync pull"},
		// -L follows a symlink out of a store.
		"short options a pull does not send": {served, "rsync --server --sender -WtrRLe.LsfxCIvu --timeout=120 . piri-0/ipni/",
			"only answers a blob-sync pull"},
		"a Piri's directory": {served, sender + "piri-0/", "piri-0/ is not a blob store"},
		// The keystore holds the wallet's private key.
		"a Piri's keystore":              {served, sender + "piri-0/wallet/", "piri-0/wallet/ is not a blob store"},
		"a path that climbs":             {served, sender + "piri-0/ipni/../wallet/", "is not a blob store"},
		"a store named after a good one": {served, sender + "piri-0/ipni/ /etc/", "/etc/ is not a blob store"},
		"a command for a shell":          {served, sender + "piri-0/ipni/;id", "is not a blob store"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "a")
			m.original = test.original
			test.change(m)
			m.refuses(m.run(Serve), test.message)
			m.made()
			if m.out.Len() != 0 {
				t.Errorf("wrote to stdout: %q", m.out.String())
			}
		})
	}
}

// --- pull --------------------------------------------------------------------

const (
	prom    = "control/state/metrics/piri_blob_sync.prom"
	pulled  = "control/blob-sync-pulled"
	seeding = "control/blob-sync-seeding"
)

// trusted is a machine that has its key and its peer's host key, with the
// peer's sshd behind the peer's address.
func trusted(t *testing.T, own string) *machine {
	m := newMachine(t, own)
	key, signer := newKey(t)
	_, hostKey := newKey(t)
	peer := addresses[m.peer()]
	m.write("etc/fil-one/blob-sync-key", string(key))
	m.write(knownHosts, peer+" "+string(ssh.MarshalAuthorizedKey(hostKey.PublicKey())))
	sshd := startSSHD(t, hostKey, signer.PublicKey(), func(original string, in io.Reader, out, errs io.Writer) int {
		if m.peerServe != nil {
			return m.peerServe(original, in, out, errs)
		}
		return m.answerAsPeer(original, in, out, errs)
	})
	m.host.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != peer+":22" {
			return nil, fmt.Errorf("unexpected connection to %s %s", network, address)
		}
		if m.peerState == "" && m.peerServe == nil {
			return nil, errors.New("connect: connection timed out")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", sshd)
	}
	return m
}

// answerAsPeer is the other machine's forced command.
func (m *machine) answerAsPeer(original string, _ io.Reader, stdout, stderr io.Writer) int {
	if original != "state" {
		fmt.Fprintln(stderr, "ERROR: this key only answers a blob-sync pull")
		return 1
	}
	fmt.Fprintln(stdout, m.peerState)
	return 0
}

// rsync is the pass machine b runs against machine a, with these options
// between --whole-file and --exclude.
func (m *machine) rsync(mode string) string {
	return "rsync -rtR --whole-file " + mode + "--exclude=.temp/ --timeout=120 --stats --no-human-readable" +
		" -e ssh -F /dev/null -i " + m.path("etc/fil-one/blob-sync-key") + sshOptions(m) +
		" root@192.0.2.10:piri-0/pdp/datastore/ :piri-0/ipni/ :piri-1/pdp/datastore/ :piri-1/ipni/ " +
		m.path("data") + "/"
}

func sshOptions(m *machine) string {
	return " -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes" +
		" -o UserKnownHostsFile=" + m.path(knownHosts) + " -o GlobalKnownHostsFile=/dev/null" +
		" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=3"
}

// samples are the series of the metrics file, without the comments.
func (m *machine) samples() string {
	var lines []string
	for _, line := range strings.Split(m.read(prom), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (m *machine) hasFile(name string, want bool) {
	m.t.Helper()
	if _, err := os.Stat(m.path(name)); (err == nil) != want {
		m.t.Errorf("%s exists: %t, and should be %t", name, err == nil, want)
	}
}

func TestPullMirrorsEveryPirisStoresAndReportsTheCopyAsCompleteUpToItsStart(t *testing.T) {
	m := trusted(t, "b")
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made(m.rsync("--delete-before "))
	want := fmt.Sprintf(`piri_blob_sync_complete_until_timestamp_seconds %d
piri_blob_sync_seeding 0
piri_blob_sync_last_pass_timestamp_seconds %d
piri_blob_sync_last_pass_exit_code 0
piri_blob_sync_pass_duration_seconds 7
piri_blob_sync_pass_received_bytes 1234`, noon.Unix(), noon.Unix()+7)
	if got := m.samples(); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
	if info, err := os.Stat(m.path(prom)); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("the metrics file's mode is %v (%v), not 0644", info.Mode().Perm(), err)
	}
}

func TestPullMakesAMachineACopyWhateverItsClockSaid(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	// The claim is newer than the pull by the clock.
	m.at("active-role-claimed", -60)
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.original = pulls
	m.refuses(m.run(Serve), "did not run the apps last")
}

func TestPullThatFailsLeavesAMachineTheOneThatRanTheAppsLast(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	m.rsyncExit = 23
	m.refuses(m.run(Pull), "rsync ended with status 23")
	m.hasFile("control/active-role-claimed", true)
}

// A machine that ran the apps holds whole stores until a transfer changes them,
// so a pass its peer refuses leaves it able to serve once it has the role back.
func TestPullThatItsPeerRefusesLeavesAMachineThatRanTheAppsAbleToServe(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	// 12: the peer's serve refused, as it does while the sync is held on it.
	m.rsyncExit = 12
	m.refuses(m.run(Pull), "rsync ended with status 12")
	m.hasFile(seeding, false)

	m.active, m.original, m.calls = true, pulls, nil
	if err := m.run(Serve); err != nil {
		t.Fatal(err)
	}
	m.made("rrsync -ro " + m.path("data"))
}

func TestPullMirrorsOnAMachineWhoseClaimFailed(t *testing.T) {
	m := trusted(t, "b")
	m.claim = "failed"
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made(m.rsync("--delete-before "))
}

func TestPullCountsVanishedSourceFilesAsSuccess(t *testing.T) {
	m := trusted(t, "b")
	// 24: files rsync listed were gone when it came to send them, as when Piri
	// deletes blobs during a pass.
	m.rsyncExit = 24
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.hasFile(pulled, true)
}

func TestPullMarksACopyAsSeedingUntilItsFirstPassSucceeds(t *testing.T) {
	m := trusted(t, "b")
	// 23: some files could not be transferred.
	m.rsyncExit = 23
	m.refuses(m.run(Pull), "rsync ended with status 23")
	if !m.seedingAtRsync {
		t.Error("rsync ran before the copy was marked as seeding")
	}
	m.hasFile(seeding, true)
	m.hasFile(pulled, false)

	m.rsyncExit = 0
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.hasFile(seeding, false)
	m.hasFile(pulled, true)
}

func TestPullThatFailsKeepsWhatTheCopyWasCompleteUpTo(t *testing.T) {
	for name, exit := range map[string]int{
		"rsync could not transfer some files": 23,
		"ssh could not connect":               255,
	} {
		t.Run(name, func(t *testing.T) {
			m := trusted(t, "b")
			m.write(pulled, "2026-12-24T11:00:00Z\n")
			m.rsyncExit = exit
			m.refuses(m.run(Pull), fmt.Sprintf("rsync ended with status %d", exit))
			m.says("rsync's own words")
			if got := m.read(pulled); got != "2026-12-24T11:00:00Z\n" {
				t.Errorf("the stamp changed to %q", got)
			}
			m.hasFile(seeding, false)
			want := fmt.Sprintf(`piri_blob_sync_complete_until_timestamp_seconds %d
piri_blob_sync_seeding 0
piri_blob_sync_last_pass_timestamp_seconds %d
piri_blob_sync_last_pass_exit_code %d
piri_blob_sync_pass_duration_seconds 7
piri_blob_sync_pass_received_bytes 1234`, noon.Unix()-3600, noon.Unix()+7, exit)
			if got := m.samples(); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
		})
	}
}

// gaveUpTheRole is a machine that ran the apps last: it claimed the role, no
// longer holds it, and has not pulled since.
func gaveUpTheRole(t *testing.T) *machine {
	m := trusted(t, "b")
	m.at("active-role-claimed", 5)
	return m
}

func TestPullMirrorsOnAMachineThatGaveUpTheRoleOnceItsPeerHoldsIt(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made(m.rsync("--delete-before "))
}

func TestPullLeavesTheBlobsOfAMachineThatGaveUpTheRoleAloneWhileItsPeerIsACopy(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "copy"
	m.write(prom, "piri_blob_sync_last_pass_exit_code 0\n")
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made()
	m.hasFile(prom, false)
	// It still serves: its peer's last pass before taking the role needs it to.
	m.hasFile(seeding, false)
}

func TestPullRefusesOnAMachineThatGaveUpTheRole(t *testing.T) {
	for name, test := range map[string]struct{ state, message string }{
		// Neither may delete: one of them holds blobs that are nowhere else.
		"while its peer says it ran the apps last too":    {"ran-last", "both machines say they ran the apps last"},
		"while its peer gives no answer":                  {"", "could not ask machine a"},
		"while its peer gives an answer it does not know": {"primary", "could not ask machine a"},
	} {
		t.Run(name, func(t *testing.T) {
			m := gaveUpTheRole(t)
			m.peerState = test.state
			m.refuses(m.run(Pull), test.message)
			m.made()
			m.hasFile(seeding, false)
		})
	}
}

func TestPullLeavesOutWhatACopyThatIsSeedingWasCompleteUpTo(t *testing.T) {
	m := trusted(t, "b")
	// As after a reseed: the stores were emptied, and the stamp is from before.
	m.write(pulled, "2026-12-24T11:00:00Z\n")
	m.write(seeding, "")
	m.rsyncExit = 23
	m.refuses(m.run(Pull), "rsync ended with status 23")
	if got := m.samples(); strings.Contains(got, "complete_until") || !strings.Contains(got, "piri_blob_sync_seeding 1\n") {
		t.Errorf("reported\n%s", got)
	}
}

func TestPullLeavesAMachineThatRunsTheAppsAlone(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"the machine that holds the role":            func(m *machine) { m.active = true },
		"a machine whose claim is starting":          func(m *machine) { m.claim = "activating" },
		"a machine whose claim is stopping the apps": func(m *machine) { m.claim = "deactivating" },
		"a machine whose apps gate is open":          func(m *machine) { m.write("run/fil-one/gate/apps", "") },
		"a machine without the role switch":          func(m *machine) { m.roleEnforced = false },
		"a node whose Piris keep blobs in object storage": func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\nPIRI_S3_ENDPOINT=\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := trusted(t, "b")
			m.write(prom, "piri_blob_sync_last_pass_exit_code 0\n")
			change(m)
			if err := m.run(Pull); err != nil {
				t.Fatal(err)
			}
			m.made()
			m.hasFile(prom, false)
			m.hasFile(seeding, false)
		})
	}
}

func TestPullFailsAndKeepsItsReportWhenSystemdDoesNotAnswer(t *testing.T) {
	m := trusted(t, "b")
	m.write(pulled, "2026-12-24T11:00:00Z\n")
	m.write(prom, fmt.Sprintf("piri_blob_sync_complete_until_timestamp_seconds %d\npiri_blob_sync_last_pass_exit_code 0\n", noon.Unix()-3600))
	// A claim may be starting or stopping the apps.
	m.claim = ""
	m.refuses(m.run(Pull), "the pass copied and deleted nothing: systemd gave no answer about filone-claim.service")
	m.made()
	m.hasFile(seeding, false)
	want := fmt.Sprintf(`piri_blob_sync_complete_until_timestamp_seconds %d
piri_blob_sync_seeding 0
piri_blob_sync_last_pass_timestamp_seconds %d
piri_blob_sync_last_pass_exit_code -1
piri_blob_sync_pass_duration_seconds 7
piri_blob_sync_pass_received_bytes 0`, noon.Unix()-3600, noon.Unix()+7)
	if got := m.samples(); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
}

func TestPullRefusesWhileAnotherPassOrAClaimHoldsTheLock(t *testing.T) {
	m := trusted(t, "b")
	m.write("run/fil-one/blob-sync.lock", "")
	other, err := os.Open(m.path("run/fil-one/blob-sync.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	m.refuses(m.run(Pull), "another pass, or a claim of the active role, holds")
	m.made()
	m.hasFile(seeding, false)
}

func TestFenceKeepsPassesOutThoughSystemdCannotStopOne(t *testing.T) {
	m := trusted(t, "b")
	if err := os.MkdirAll(m.path("run/fil-one"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.run(Fence); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fenced.Close() })
	m.made("systemctl stop filone-blob-sync.service")
	m.refuses(m.run(Pull), "another pass, or a claim of the active role, holds")
}

func TestPullRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*machine)
		message string
	}{
		// The pass would delete under it.
		"a machine where a Piri runs without the role": {func(m *machine) { m.containers = []string{"filone-openbao", "filone-piri-1"} },
			"filone-piri-1 is running"},
		// A Piri may run.
		"a machine whose Docker does not answer": {func(m *machine) { m.dockerDown = true },
			"could not list the running containers: Cannot connect"},
		"an unmounted data directory": {func(m *machine) { m.unmounted = true }, "is not mounted"},
		"a machine without its key": {func(m *machine) { os.Remove(m.path("etc/fil-one/blob-sync-key")) },
			"appliancectl blob-sync keygen"},
		"a machine that does not know its peer's host key": {func(m *machine) { os.Remove(m.path(knownHosts)) },
			"has committed"},
		// Machine a's path, on machine b.
		"a Piri whose data is outside this machine's data directory": {func(m *machine) {
			m.compose = `{"services": {"piri-0": {"volumes": [{"type": "bind", "source": "/mnt/data/fil-one/data/piri-0", "target": "/data/piri"}]}}}`
		}, "/mnt/data/fil-one/data/piri-0, outside"},
		"a Piri whose data path names another variable": {func(m *machine) {
			m.compose = `{"services": {"piri-0": {"volumes": [{"type": "bind", "source": "${PIRI_ROOT}/piri-0", "target": "/data/piri"}]}}}`
		}, "PIRI_ROOT"},
		"a node that defines no Piri": {func(m *machine) { m.compose = `{"services": {}}` }, "defines no Piri"},
	} {
		t.Run(name, func(t *testing.T) {
			m := trusted(t, "b")
			test.change(m)
			m.refuses(m.run(Pull), test.message)
			m.made()
			m.hasFile(seeding, false)
			if got := m.samples(); !strings.Contains(got, "piri_blob_sync_last_pass_exit_code -1") {
				t.Errorf("reported\n%s\nwithout an exit code of -1", got)
			}
		})
	}
}

// --- the hold ------------------------------------------------------------------

const hold = "control/blob-sync-hold"

func TestPullTouchesNothingWhileTheSyncIsHeld(t *testing.T) {
	m := trusted(t, "b")
	m.write(pulled, "2026-12-24T11:00:00Z\n")
	m.write(hold, "")
	m.refuses(m.run(Pull), "the pass copied and deleted nothing: the blob sync is held on machine b; 'rm "+
		m.path(hold)+"' on that machine resumes it")
	m.made()
	want := fmt.Sprintf(`piri_blob_sync_complete_until_timestamp_seconds %d
piri_blob_sync_seeding 0
piri_blob_sync_last_pass_timestamp_seconds %d
piri_blob_sync_last_pass_exit_code -2
piri_blob_sync_pass_duration_seconds 7
piri_blob_sync_pass_received_bytes 0`, noon.Unix()-3600, noon.Unix()+7)
	if got := m.samples(); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}

	os.Remove(m.path(hold))
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made(m.rsync("--delete-before "))
}

func TestPullLeavesAHeldMachineThatNeverPulledAbleToServe(t *testing.T) {
	m := trusted(t, "b")
	m.write(hold, "")
	m.refuses(m.run(Pull), "the blob sync is held")
	m.hasFile(seeding, false)
}

func TestServeHandsOutNoBlobsWhileTheSyncIsHeld(t *testing.T) {
	m := newMachine(t, "a")
	m.active = true
	m.original = pulls
	m.write(hold, "")
	m.refuses(m.run(Serve), "refusing to serve blobs: the blob sync is held on machine a; 'rm "+
		m.path(hold)+"' on that machine resumes it")
	m.made()
}

func TestServeTellsItsStateWhileTheSyncIsHeld(t *testing.T) {
	m := newMachine(t, "a")
	m.active = true
	m.original = "state"
	m.write(hold, "")
	if err := m.run(Serve); err != nil {
		t.Fatal(err)
	}
	if got := m.out.String(); got != "active\n" {
		t.Errorf("answered %q", got)
	}
}

// --- the timer -----------------------------------------------------------------

func TestInstallEnablesTheTimerOnBothMachinesOfANodeThatSyncs(t *testing.T) {
	m := trusted(t, "b")
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.made("systemctl enable --now filone-blob-sync.timer")

	m.calls, m.timerEnabled = nil, true
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.made()
}

func TestInstallStartsATimerThatIsEnabledAndDoesNotRun(t *testing.T) {
	m := trusted(t, "b")
	m.timerEnabled, m.timerStopped = true, true
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.made("systemctl enable --now filone-blob-sync.timer")
}

func TestInstallSaysWhenItCannotEnableOrDisableTheTimer(t *testing.T) {
	m := trusted(t, "b")
	m.timerFails = true
	m.refuses(m.run(Install), "could not enable filone-blob-sync.timer: access denied")
	m.roleEnforced, m.timerEnabled = false, true
	m.refuses(m.run(Install), "could not disable filone-blob-sync.timer: access denied")
}

func TestInstallDisablesTheTimerAndRemovesTheReportWhereBlobsAreNotSynced(t *testing.T) {
	m := newMachine(t, "b")
	m.roleEnforced, m.timerEnabled = false, true
	m.write(prom, "piri_blob_sync_last_pass_exit_code 0\n")
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	m.made("systemctl disable --now filone-blob-sync.timer")
	m.hasFile(prom, false)
}

// --- what a machine is ---------------------------------------------------------

func TestServeRefusesWhileThisMachineIsStillStoppingItsApps(t *testing.T) {
	m := newMachine(t, "a")
	m.original = pulls
	// The target has stopped and the claim's release has not: the apps still
	// write, and a pass taken now would pass for the last one.
	m.at("active-role-claimed", 5)
	m.claim = "deactivating"
	m.refuses(m.run(Serve), "its apps are still stopping")
	m.made()
}

func TestServeRefusesWhileAPiriRunsWithoutTheRole(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*machine)
		message string
	}{
		"as after a release that failed": {func(m *machine) { m.containers = []string{"filone-openbao", "filone-piri-0"} },
			"filone-piri-0 is running on a machine without the active role"},
		// A Piri may run.
		"and Docker does not answer": {func(m *machine) { m.dockerDown = true },
			"could not list the running containers: Cannot connect"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "a")
			m.original = pulls
			m.at("active-role-claimed", 5)
			m.claim = "failed"
			test.change(m)
			m.refuses(m.run(Serve), test.message)
			m.made()
		})
	}
}

func TestServeRefusesWhenSystemdDoesNotSayWhetherItsAppsAreStopping(t *testing.T) {
	m := newMachine(t, "a")
	m.original = pulls
	m.at("active-role-claimed", 5)
	m.claim = ""
	m.refuses(m.run(Serve), "systemd does not say whether its apps have stopped")
	m.made()
}

func TestServeTellsItsPeerWhatThisMachineIs(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*machine)
		state  string
	}{
		"the machine that holds the role":                      {func(m *machine) { m.active = true }, "active"},
		"a machine that claimed the role since it last pulled": {func(m *machine) { m.at("active-role-claimed", 5) }, "ran-last"},
		"a machine that pulled since it last claimed the role": {func(m *machine) { m.at("blob-sync-pulled", 5) }, "copy"},
		"a machine that never held the role":                   {func(*machine) {}, "copy"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "a")
			m.original = "state"
			test.change(m)
			if err := m.run(Serve); err != nil {
				t.Fatal(err)
			}
			m.made()
			if got := m.out.String(); got != test.state+"\n" {
				t.Errorf("answered %q, not %q", got, test.state+"\n")
			}
		})
	}
}

func TestPullReportsACopyAsSeedingBeforeItsFirstTransferStarts(t *testing.T) {
	m := trusted(t, "b")
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	// A first copy takes hours, and a pass a claim stops never reports.
	if m.reportAtRsync != "piri_blob_sync_seeding 1" {
		t.Errorf("while rsync ran the report held\n%q", m.reportAtRsync)
	}
}

// --- the reserve ---------------------------------------------------------------

func TestPullOnlyDeletesWhileTheDiskIsUnderItsReserve(t *testing.T) {
	m := trusted(t, "b")
	m.write(pulled, "2026-12-24T11:00:00Z\n")
	// Under the reserve of 50 GiB before and after the deletions.
	m.free = []uint64{49}
	m.refuses(m.run(Pull), "49 GiB free, under the reserve of 50 GiB")
	// --existing and --ignore-existing together copy nothing.
	m.made(m.rsync("--delete-before --existing --ignore-existing "))
	if got := m.read(pulled); got != "2026-12-24T11:00:00Z\n" {
		t.Errorf("the stamp changed to %q", got)
	}
	if got := m.samples(); !strings.Contains(got, "piri_blob_sync_last_pass_exit_code -1") {
		t.Errorf("reported\n%s\nwithout an exit code of -1", got)
	}
}

func TestPullCopiesAgainOnceItsDeletionsMadeRoom(t *testing.T) {
	m := trusted(t, "b")
	m.free = []uint64{49, 80}
	if err := m.run(Pull); err != nil {
		t.Fatal(err)
	}
	m.made(m.rsync("--delete-before --existing --ignore-existing "), m.rsync("--delete-before "))
	m.hasFile(pulled, true)
}

func TestPullStopsRsyncWhenTheDiskFallsUnderItsReserve(t *testing.T) {
	m := trusted(t, "b")
	m.write(pulled, "2026-12-24T11:00:00Z\n")
	// Room at the start, and none at the first look during the pass.
	m.free = []uint64{80, 49}
	m.rsyncHangs = true
	m.refuses(m.run(Pull), "stopped the pass")
	m.made(m.rsync("--delete-before "))
	if got := m.read(pulled); got != "2026-12-24T11:00:00Z\n" {
		t.Errorf("the stamp changed to %q", got)
	}
}

func TestPullStopsRsyncWhenTheDiskCanNoLongerBeMeasured(t *testing.T) {
	m := trusted(t, "b")
	measured := false
	m.host.FreeBytes = func(string) (uint64, error) {
		if measured {
			return 0, errors.New("input/output error")
		}
		measured = true
		return 1 << 50, nil
	}
	m.rsyncHangs = true
	m.refuses(m.run(Pull), "could not be measured: input/output error")
	m.hasFile(pulled, false)
}
