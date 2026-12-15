// Package sys is what every host command runs on: the system tools behind a
// Runner, the filesystem behind Files, the environment, the clock and the
// locks. A command reaches the machine only through a Host, so a test builds a
// Host from fakes and a temporary root and runs the command in-process.
//
// A command stops the way a shell script does: Die prints "ERROR: <message>"
// to stderr and exits 1, Exit ends it with a status. Both unwind the stack with
// a panic that Main recovers, so deferred cleanups still run, as a bash EXIT
// trap does.
package sys

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Host bundles everything a command may touch.
type Host struct {
	Runner Runner
	Files  *Files
	Env    *Env
	Clock  Clock
	Locks  Locker

	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Self is the path of this program, used to run another host command as a
	// child process: reconcile runs the deploys this way, so they inherit the
	// deploy lock through FILONE_DEPLOY_LOCK_HELD.
	Self string

	// UID is the effective user id, which filone_init checks is root.
	UID int
}

// exit is the panic value of Die and Exit.
type exit struct{ code int }

// Exit ends the command with status code, running deferred functions on the
// way out.
func (h *Host) Exit(code int) { panic(exit{code}) }

// Die prints "ERROR: <message>" to stderr and exits 1, as lib.sh's die does.
func (h *Host) Die(format string, args ...any) {
	fmt.Fprintf(h.Stderr, "ERROR: %s\n", fmt.Sprintf(format, args...))
	h.Exit(1)
}

// Say prints a line to stdout, like echo.
func (h *Host) Say(format string, args ...any) {
	fmt.Fprintf(h.Stdout, format+"\n", args...)
}

// Warn prints a line to stderr, like echo >&2.
func (h *Host) Warn(format string, args ...any) {
	fmt.Fprintf(h.Stderr, format+"\n", args...)
}

// Main runs fn and returns the status it exited with: 0 when it returned, the
// code of an Exit or Die otherwise. Any other panic is re-raised.
func Main(fn func()) (code int) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(exit)
			if !ok {
				panic(r)
			}
			code = e.code
		}
	}()
	fn()
	return 0
}

// Catch runs fn and reports how it ended, for a caller that continues after a
// step that may die, as `if ! step; then` does in bash with a subshell.
func Catch(fn func()) (code int) { return Main(fn) }

// --- Running commands --------------------------------------------------------

// Command builds a Cmd that runs with the Host's environment.
func (h *Host) Command(argv ...string) Cmd {
	return Cmd{Argv: argv, Env: h.Env.Environ()}
}

// Exec runs c with the Host's environment when c has none.
func (h *Host) Exec(c Cmd) Result {
	if c.Env == nil {
		c.Env = h.Env.Environ()
	}
	return h.Runner.Run(c)
}

// Cmd runs argv with output captured.
func (h *Host) Cmd(argv ...string) Result { return h.Exec(Cmd{Argv: argv}) }

// Stream runs argv with its stdout and stderr going to the command's own, as
// a plain command line in a script does, and returns its status.
func (h *Host) Stream(argv ...string) int {
	return h.Exec(Cmd{Argv: argv, Stdout: h.Stdout, Stderr: h.Stderr}).Code
}

// StreamOK is Stream under `set -e`: a failure exits with the command's status.
func (h *Host) StreamOK(argv ...string) {
	if code := h.Stream(argv...); code != 0 {
		h.Exit(code)
	}
}

// Out is $(argv): stdout with trailing newlines stripped, stderr passed
// through, and a failure ending the command with its status, as `set -e` does
// for an assignment from a command substitution.
func (h *Host) Out(argv ...string) string {
	r := h.Exec(Cmd{Argv: argv, Stderr: h.Stderr})
	if r.Code != 0 {
		h.Exit(r.Code)
	}
	return TrimNewlines(string(r.Stdout))
}

// OutOK is $(argv) where the caller handles failure: stdout with trailing
// newlines stripped, stderr passed through, and whether it exited zero.
func (h *Host) OutOK(argv ...string) (string, bool) {
	r := h.Exec(Cmd{Argv: argv, Stderr: h.Stderr})
	return TrimNewlines(string(r.Stdout)), r.Code == 0
}

// Quiet runs argv with all output discarded and reports whether it exited
// zero, as `cmd >/dev/null 2>&1` in a condition does.
func (h *Host) Quiet(argv ...string) bool {
	return h.Exec(Cmd{Argv: argv}).Code == 0
}

// Sleep waits d on the Host's clock.
func (h *Host) Sleep(d time.Duration) { h.Clock.Sleep(d) }

// Now is the Host's clock.
func (h *Host) Now() time.Time { return h.Clock.Now() }

// --- Building a Host -------------------------------------------------------

// NewOSHost is the Host a command runs on in production: real commands, the
// real filesystem owned by root, the process environment, the wall clock and
// flock(2) locks.
func NewOSHost() *Host {
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	root := os.Getenv("FILONE_HOST_ROOT")
	files := &Files{Root: strings.TrimRight(root, "/"), UID: 0, GID: 0}
	if root != "" {
		// A run against a moved root, which only a test makes, keeps the
		// files owned by whoever runs it.
		files.UID, files.GID = os.Getuid(), os.Getgid()
	}
	clock := RealClock{}
	return &Host{
		Runner: ExecRunner{},
		Files:  files,
		Env:    EnvFromOS(),
		Clock:  clock,
		Locks:  &FlockLocker{Clock: clock},
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Self:   self,
		UID:    os.Geteuid(),
	}
}

// ErrNotExist reports whether err means a missing file.
func ErrNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }
