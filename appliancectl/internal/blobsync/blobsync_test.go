package blobsync

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
}

const (
	peerKey = "ssh-ed25519 AAAAPEERKEY"
	hostKey = "ssh-ed25519 AAAAHOSTKEY"
)

var addresses = map[string]string{"a": "192.0.2.10", "b": "192.0.2.20"}

func newMachine(t *testing.T, own string) *machine {
	m := &machine{t: t, own: own, root: t.TempDir(), roleEnforced: true,
		sshd: "authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2\n"}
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
	h.Docker, h.Systemd = nil, systemd{machine: m}
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	h.Now = func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }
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
	when := m.host.Now().Add(-time.Duration(minutesAgo) * time.Minute)
	if err := os.Chtimes(m.path("control/"+name), when, when); err != nil {
		m.t.Fatal(err)
	}
}

func ok(output string) node.Result { return node.Result{Stdout: output} }

func fails(code int, message string) node.Result { return node.Result{Code: code, Stderr: message} }

func (m *machine) answer(command node.Command) node.Result {
	line := strings.Join(append([]string{filepath.Base(command.Name)}, command.Args...), " ")
	switch {
	case line == "sshd -T":
		return ok(m.sshd)
	case strings.HasPrefix(line, "rrsync "):
		m.calls = append(m.calls, line)
		if !slices.Contains(command.Env, "SSH_ORIGINAL_COMMAND="+m.original) {
			m.t.Errorf("rrsync did not get the peer's command: %q", command.Env)
		}
		return ok("")
	}
	m.t.Errorf("unexpected command: %s", line)
	return fails(127, "")
}

// systemd answers what a case does not expect to be asked with a panic.
type systemd struct {
	node.Systemd
	*machine
}

func (s systemd) IsActive(unit string) bool {
	if unit != node.ActiveTarget {
		s.t.Errorf("asked whether %s is active", unit)
	}
	return s.active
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
	// It took the role before claims were recorded, and pulled before that.
	m.active = true
	m.at("blob-sync-pulled", 10)
	if err := m.run(Install); err != nil {
		t.Fatal(err)
	}
	claimed, err := os.Stat(m.path("control/active-role-claimed"))
	if err != nil {
		t.Fatal(err)
	}
	if pulled, _ := os.Stat(m.path("control/blob-sync-pulled")); !claimed.ModTime().After(pulled.ModTime()) {
		t.Error("the claim is not newer than the last pull")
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
}

// --- serve -------------------------------------------------------------------

// What rsync 3.2.8 sends for a pull, up to the paths.
const sender = "rsync --server --sender -WtrRe.LsfxCIvu --timeout=120 . "

const pulls = sender + "piri-0/pdp/datastore/ piri-0/ipni/ piri-1/pdp/datastore/ piri-1/ipni/"

func TestServeHandsThePeerTheStoresOfTheMachineThatRanTheAppsLast(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"the machine that holds the role": func(m *machine) { m.active = true },
		"a machine that claimed the role since it last pulled": func(m *machine) {
			m.at("blob-sync-pulled", 10)
			m.at("active-role-claimed", 5)
		},
		"a machine that claimed the role and never pulled": func(m *machine) { m.at("active-role-claimed", 5) },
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

func TestServeRefuses(t *testing.T) {
	served := func(m *machine) { m.active = true }
	for name, test := range map[string]struct {
		change   func(*machine)
		original string
		message  string
	}{
		"a machine that never held the role": {func(*machine) {}, pulls, "did not run the apps last"},
		"a machine that pulled since it last claimed the role": {func(m *machine) {
			m.at("active-role-claimed", 10)
			m.at("blob-sync-pulled", 5)
		}, pulls, "did not run the apps last"},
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
