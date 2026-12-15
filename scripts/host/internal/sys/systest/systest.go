// Package systest builds a sys.Host for a test: an in-process fake runner, a
// temporary root owned by the test's user, a fake clock whose sleeps return at
// once, and in-process locks. A test injects a failure by giving the fake a
// handler, or by wrapping it, for the one command that should fail.
package systest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Call is one command the fake ran.
type Call struct {
	Argv  []string
	Env   []string
	Stdin []byte
	Dir   string
	// Timeout is the deadline the caller gave, which a test can check.
	Timeout time.Duration
}

// Line is the command as a shell line, arguments joined by spaces, the form
// the shell tests' call logs used.
func (c Call) Line() string { return strings.Join(c.Argv, " ") }

// Getenv is a variable of the environment the command ran with.
func (c Call) Getenv(k string) string {
	for _, kv := range c.Env {
		if strings.HasPrefix(kv, k+"=") {
			return kv[len(k)+1:]
		}
	}
	return ""
}

// Handler answers one command. Returning ok false passes it to the next
// handler, and past the last one the fake's Default.
type Handler func(c sys.Cmd) (r sys.Result, ok bool)

// Runner is an in-process fake of every system tool. Each call is recorded,
// then offered to the handlers newest first.
type Runner struct {
	mu       sync.Mutex
	calls    []Call
	handlers []Handler
	// Default answers a command no handler took: by default, exit 0 with no
	// output.
	Default func(c sys.Cmd) sys.Result
}

// Run records c and answers it.
func (r *Runner) Run(c sys.Cmd) sys.Result {
	// Input is left to the handler to read, as much as the command would:
	// a child that prompts reads a line, not the rest of the terminal.
	r.mu.Lock()
	r.calls = append(r.calls, Call{Argv: append([]string(nil), c.Argv...), Env: c.Env, Stdin: c.Stdin, Dir: c.Dir, Timeout: c.Timeout})
	handlers := append([]Handler(nil), r.handlers...)
	def := r.Default
	r.mu.Unlock()

	res := sys.Result{}
	answered := false
	for i := len(handlers) - 1; i >= 0; i-- {
		if out, ok := handlers[i](c); ok {
			res, answered = out, true
			break
		}
	}
	if !answered && def != nil {
		res = def(c)
	}
	// A streamed command writes to the caller's writers, as a real one does.
	if c.Stdout != nil && len(res.Stdout) > 0 {
		c.Stdout.Write(res.Stdout)
		res.Stdout = nil
	}
	if c.Stderr != nil && len(res.Stderr) > 0 {
		c.Stderr.Write(res.Stderr)
		res.Stderr = nil
	}
	return res
}

// Handle adds a handler, which takes precedence over those added before it.
func (r *Runner) Handle(h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers = append(r.handlers, h)
}

// On answers every command whose argv starts with prefix with res.
func (r *Runner) On(res sys.Result, prefix ...string) {
	r.Handle(func(c sys.Cmd) (sys.Result, bool) {
		return res, HasPrefix(c.Argv, prefix...)
	})
}

// OnFunc answers every command whose argv starts with prefix through fn.
func (r *Runner) OnFunc(fn func(c sys.Cmd) sys.Result, prefix ...string) {
	r.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if !HasPrefix(c.Argv, prefix...) {
			return sys.Result{}, false
		}
		return fn(c), true
	})
}

// Calls is every command run so far.
func (r *Runner) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.calls...)
}

// Lines is every command run so far, as shell lines.
func (r *Runner) Lines() []string {
	var out []string
	for _, c := range r.Calls() {
		out = append(out, c.Line())
	}
	return out
}

// Ran reports whether a command with exactly this line ran.
func (r *Runner) Ran(line string) bool {
	for _, l := range r.Lines() {
		if l == line {
			return true
		}
	}
	return false
}

// RanPrefix reports whether a command whose line starts with prefix ran.
func (r *Runner) RanPrefix(prefix string) bool {
	for _, l := range r.Lines() {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// Count is how many commands whose line starts with prefix ran.
func (r *Runner) Count(prefix string) int {
	n := 0
	for _, l := range r.Lines() {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// Reset forgets the calls, keeping the handlers.
func (r *Runner) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

// HasPrefix reports whether argv starts with prefix.
func HasPrefix(argv []string, prefix ...string) bool {
	if len(argv) < len(prefix) {
		return false
	}
	for i, p := range prefix {
		if argv[i] != p {
			return false
		}
	}
	return true
}

// Contains reports whether argv has arg anywhere.
func Contains(argv []string, arg string) bool {
	for _, a := range argv {
		if a == arg {
			return true
		}
	}
	return false
}

// OK is a successful result with stdout.
func OK(stdout string) sys.Result { return sys.Result{Stdout: []byte(stdout)} }

// Fail is a failed result with stderr.
func Fail(code int, stderr string) sys.Result {
	return sys.Result{Code: code, Stderr: []byte(stderr)}
}

// Clock is a fake clock: Sleep advances it and returns at once.
type Clock struct {
	mu  sync.Mutex
	now time.Time
	// Slept is every sleep, in order.
	Slept []time.Duration
}

// NewClock starts at a fixed time.
func NewClock() *Clock { return &Clock{now: time.Unix(1_800_000_000, 0)} }

// Now is the fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Sleep advances the fake time by d.
func (c *Clock) Sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.Slept = append(c.Slept, d)
}

// Set moves the fake time.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// Locks is an in-process Locker. A path in Held is taken by someone else for
// the whole wait.
type Locks struct {
	mu    sync.Mutex
	Held  map[string]bool
	taken map[string]bool
	// Waits records each Lock call's path and wait.
	Waits []LockWait
}

// LockWait is one Lock call.
type LockWait struct {
	Path string
	Wait time.Duration
}

// Lock takes path unless Held says another holder has it.
func (l *Locks) Lock(path string, wait time.Duration) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.Waits = append(l.Waits, LockWait{path, wait})
	if l.Held[path] || l.taken[path] {
		return nil, sys.ErrLocked
	}
	if l.taken == nil {
		l.taken = map[string]bool{}
	}
	l.taken[path] = true
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.taken, path)
	}, nil
}

// Taken reports whether path is locked now.
func (l *Locks) Taken(path string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.taken[path]
}

// Env is a test's Host and the fakes behind it.
type Env struct {
	*sys.Host
	T      testing.TB
	Root   string
	Run    *Runner
	Clock  *Clock
	Locks  *Locks
	Output *bytes.Buffer // stdout and stderr together, as 2>&1
	Out    *bytes.Buffer // stdout alone
	Err    *bytes.Buffer // stderr alone
}

// New makes a Host on a fresh temporary root, running as root (UID 0), with
// files owned by the test's user and every directory on a volume of its own
// apart from "/".
func New(t testing.TB) *Env {
	t.Helper()
	root := t.TempDir()
	run := &Runner{}
	clock := NewClock()
	locks := &Locks{}
	output, out, errb := &bytes.Buffer{}, &bytes.Buffer{}, &bytes.Buffer{}
	files := &sys.Files{Root: root, UID: os.Getuid(), GID: os.Getgid()}
	files.DeviceOf = func(p string) (uint64, error) {
		if _, err := os.Stat(files.Path(p)); err != nil {
			return 0, err
		}
		if p == "/" {
			return 1, nil
		}
		return 2, nil
	}
	h := &sys.Host{
		Runner: run,
		Files:  files,
		Env:    sys.NewEnv("PATH=/usr/sbin:/usr/bin:/sbin:/bin"),
		Clock:  clock,
		Locks:  locks,
		Stdin:  strings.NewReader(""),
		Stdout: &tee{output, out},
		Stderr: &tee{output, errb},
		Self:   "/usr/local/bin/filone-host",
		UID:    0,
	}
	return &Env{Host: h, T: t, Root: root, Run: run, Clock: clock, Locks: locks, Output: output, Out: out, Err: errb}
}

type tee struct{ a, b *bytes.Buffer }

func (t *tee) Write(p []byte) (int, error) { t.a.Write(p); return t.b.Write(p) }

// Main runs a command's entry point in-process and returns its exit status.
func (e *Env) Main(fn func()) int { return sys.Main(fn) }

// Write puts a file under the root, creating its directories.
func (e *Env) Write(p, content string) {
	e.T.Helper()
	e.WriteMode(p, content, 0o644)
}

// WriteMode puts a file under the root at mode.
func (e *Env) WriteMode(p, content string, mode os.FileMode) {
	e.T.Helper()
	full := e.Files.Path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		e.T.Fatal(err)
	}
	// A file already there may be read-only to a test that does not run as
	// root, so it is replaced rather than opened for writing.
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		e.T.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		e.T.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		e.T.Fatal(err)
	}
}

// Mkdir creates a directory under the root.
func (e *Env) Mkdir(p string) {
	e.T.Helper()
	if err := os.MkdirAll(e.Files.Path(p), 0o755); err != nil {
		e.T.Fatal(err)
	}
}

// Read is a file's content under the root, or "" when it is missing.
func (e *Env) Read(p string) string {
	b, _ := os.ReadFile(e.Files.Path(p))
	return string(b)
}

// Exists reports whether p exists under the root.
func (e *Env) Exists(p string) bool { return e.Files.Exists(p) }

// Mode is p's permission bits, or 0 when it is missing.
func (e *Env) Mode(p string) os.FileMode {
	fi, err := os.Stat(e.Files.Path(p))
	if err != nil {
		return 0
	}
	return fi.Mode().Perm()
}

// Said reports whether the output so far contains s.
func (e *Env) Said(s string) bool { return strings.Contains(e.Output.String(), s) }

// Check records a failed expectation with the command's output, the way the
// shell tests printed it under a failing check.
func (e *Env) Check(ok bool, description string, args ...any) {
	e.T.Helper()
	if !ok {
		e.T.Errorf("%s\noutput:\n%s", fmt.Sprintf(description, args...), indent(e.Output.String()))
	}
}

func indent(s string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("       | " + l + "\n")
	}
	return b.String()
}
