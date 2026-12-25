// Package node is what the commands share: this machine's configuration, its
// OpenBao, its gates and the containers on it.
//
// scripts/host/lib.sh and lib/openbao.sh hold the same rules for the scripts
// that are still bash. Until those are ported, a change to a rule here, such as
// where the permit is or what a gate is, has to be made there too.
package node

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/journal"
)

const (
	BaoContainer = "filone-openbao"
	ActiveTarget = "filone-active.target"

	OpenBaoAPIPort     = "8210"
	OpenBaoClusterPort = "8201"
)

// Host is the machine a command runs on. New returns the real one. The function
// fields are what a test replaces: everything that needs root, a second
// filesystem or time to pass.
type Host struct {
	// Root is put in front of /etc/fil-one, /run/fil-one and /mnt/fil-one. It is
	// empty outside tests.
	Root string
	In   io.Reader
	Out  io.Writer
	Err  io.Writer

	// Run runs what has no Go client: docker compose, bash for the
	// configuration, the host scripts, cp, mv, sshd, rsync and rrsync.
	Run      func(Command) Result
	Docker   Docker
	Systemd  Systemd
	Postgres Postgres
	// Dial opens every connection to OpenBao, Postgres and a peer's sshd:
	// ("unix", <socket>) for this machine's, ("tcp", "<address>:<port>") for a
	// peer's.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Roots are the authorities trusted for requests to public names. The
	// system's when nil.
	Roots  *x509.CertPool
	Euid   func() int
	Device func(path string) (uint64, error)
	Chown  func(path string, uid, gid int) error
	Sleep  func(time.Duration)
	Now    func() time.Time
	// Answers says whether something listens on an address and port. Refused
	// and not answered within three seconds both count as no.
	Answers func(address, port string) bool
	// Journal writes a line to the machine's journal, which the node's Alloy
	// ships off the machine.
	Journal func(message string) error
	// FreeBytes is the space left on the filesystem a path is on.
	FreeBytes func(path string) (uint64, error)

	// BaoToken is what calls to OpenBao run under. The host token when empty.
	BaoToken string

	// Set by Init.
	Node       string
	Checkout   string
	Machine    string
	NodeDir    string
	MachineDir string // empty on a node without machines/
	ControlDir string

	limits baoLimits
	vars   map[string]string
	env    []string
	lock   *os.File
}

func New() *Host {
	h := &Host{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
		Run:       runCommand,
		Docker:    newDocker(),
		Systemd:   newSystemd(),
		Dial:      (&net.Dialer{}).DialContext,
		Euid:      os.Geteuid,
		Device:    device,
		Chown:     os.Chown,
		Sleep:     time.Sleep,
		Now:       time.Now,
		Answers:   answers,
		Journal:   toJournal,
		FreeBytes: freeBytes,
		BaoToken:  os.Getenv("BAO_TOKEN"),
		env:       os.Environ(),
		limits:    defaultBaoLimits,
	}
	h.Postgres = postgresServers{h}
	return h
}

// Command is one call of another program. Its output is captured unless Stream
// is set, which connects it to the terminal.
type Command struct {
	Name   string
	Args   []string
	Env    []string // added to this process's own environment
	Stdin  io.Reader
	Stream bool
	// ExtraFiles stay open in the program, from descriptor 3 on.
	ExtraFiles []*os.File
	// Context, when set, stops the program with SIGTERM once it is done.
	Context context.Context

	stdout, stderr io.Writer
	base           []string
}

// Result is how a Command ended. Code is -1 when it did not start or a signal
// ended it.
type Result struct {
	Stdout, Stderr string
	Code           int
}

func (r Result) OK() bool { return r.Code == 0 }

func runCommand(c Command) Result {
	var stdout, stderr strings.Builder
	cmd := exec.Command(c.Name, c.Args...)
	if c.Context != nil {
		cmd = exec.CommandContext(c.Context, c.Name, c.Args...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	}
	cmd.Env = append(append([]string{}, c.base...), c.Env...)
	cmd.Stdin = c.Stdin
	cmd.ExtraFiles = c.ExtraFiles
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if c.Stream {
		cmd.Stdout, cmd.Stderr = c.stdout, c.stderr
	}
	err := cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		result.Code = exit.ExitCode()
	case err != nil:
		result.Code = -1
		result.Stderr += err.Error()
	}
	return result
}

func (h *Host) run(c Command) Result {
	c.base, c.stdout, c.stderr = h.env, h.Out, h.Err
	return h.Run(c)
}

// Exec runs a command for a package outside this one, with this machine's
// environment and, when it streams, this process's output.
func (h *Host) Exec(c Command) Result { return h.run(c) }

func (h *Host) exec(name string, args ...string) Result {
	return h.run(Command{Name: name, Args: args})
}

func (h *Host) Printf(format string, args ...any) { fmt.Fprintf(h.Out, format+"\n", args...) }

func (h *Host) path(absolute string) string { return h.Root + absolute }

// Path is where an absolute path of the machine is: the path itself outside
// tests.
func (h *Host) Path(absolute string) string { return h.path(absolute) }

// Pause waits some seconds.
func (h *Host) Pause(n int) { h.Sleep(time.Duration(n) * time.Second) }

// detail is what a failed command said, to end an error message with.
func detail(r Result) string {
	if text := strings.TrimSpace(r.Stderr); text != "" {
		return ": " + text
	}
	return ""
}

func answers(address, port string) bool {
	connection, err := net.DialTimeout("tcp", net.JoinHostPort(address, port), 3*time.Second)
	if err != nil {
		return false
	}
	connection.Close()
	return true
}

func freeBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func device(path string) (uint64, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Dev), nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ensureRootDir makes a directory that only root can enter.
func (h *Host) ensureRootDir(path string) error { return h.ensurePrivateDir(path, 0) }

// ensurePrivateDir makes a directory that only root and its owner can enter.
func (h *Host) ensurePrivateDir(path string, owner int) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return err
	}
	return h.Chown(path, owner, owner)
}

// syncPath flushes a file or a directory to disk.
func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// WriteDurably replaces a file whole and flushes it and its directory, so that
// a crash leaves either the old file or the new one.
func WriteDurably(path, content string, mode os.FileMode, owner func(path string) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		return err
	}
	if owner != nil {
		if err := owner(tmp.Name()); err != nil {
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncPath(filepath.Dir(path))
}

func toJournal(message string) error {
	return journal.Send(message, journal.PriNotice, map[string]string{"SYSLOG_IDENTIFIER": "appliancectl"})
}
