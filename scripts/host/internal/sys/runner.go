package sys

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// Cmd is one command to run.
type Cmd struct {
	Argv []string
	// Env is the complete environment, KEY=value. Host.Exec fills it from the
	// Host's Env when it is nil.
	Env []string
	// Stdin is the command's input; nil means none.
	Stdin []byte
	// Input, when set, is the command's input in place of Stdin: the Host's
	// own stdin, say, so a child can prompt the operator at the terminal.
	Input io.Reader
	// Dir is the working directory; empty means the caller's.
	Dir string
	// Timeout kills the command after this long, as timeout(1) does, and the
	// result's Code is then 124. Zero means no limit.
	Timeout time.Duration
	// Stdout and Stderr receive the output as it is written. Nil captures it
	// into the Result instead.
	Stdout, Stderr io.Writer
	// Stop, when closed, takes the command down with everything it started:
	// it runs in a process group of its own, which gets SIGTERM and, after
	// StopGrace, SIGKILL, as `kill -- -pid` does in a shell. Ctrl+C at a
	// terminal then no longer reaches it directly, so the caller forwards it
	// by closing Stop.
	Stop <-chan struct{}
}

// StopGrace is how long a stopped command has between SIGTERM and SIGKILL.
const StopGrace = 10 * time.Second

// Result is how a command ended.
type Result struct {
	Stdout, Stderr []byte
	// Code is the exit status: 127 when the command could not be started, 124
	// when Timeout killed it, 128+n when signal n killed it.
	Code int
}

// OK reports a zero exit status.
func (r Result) OK() bool { return r.Code == 0 }

// Out is the captured stdout with trailing newlines stripped, as $(...) gives.
func (r Result) Out() string { return TrimNewlines(string(r.Stdout)) }

// Runner runs a system tool. Every process a host command starts goes through
// one, so a test replaces it with an in-process fake.
type Runner interface {
	Run(c Cmd) Result
}

// RunnerFunc adapts a function to a Runner.
type RunnerFunc func(c Cmd) Result

// Run calls f.
func (f RunnerFunc) Run(c Cmd) Result { return f(c) }

// ExecRunner runs real processes.
type ExecRunner struct{}

// Run starts c.Argv[0], found on PATH, and waits for it.
func (ExecRunner) Run(c Cmd) Result {
	if len(c.Argv) == 0 {
		return Result{Code: 127, Stderr: []byte("empty command\n")}
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if c.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Env = c.Env
	cmd.Dir = c.Dir
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	if c.Input != nil {
		cmd.Stdin = c.Input
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	}
	if c.Stderr != nil {
		cmd.Stderr = c.Stderr
	}
	// The command's own children, such as a sleep a stub execs, die with it
	// on a timeout rather than holding its output open.
	group := c.Timeout > 0 || c.Stop != nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: group}
	cmd.Cancel = func() error {
		if group && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = time.Second
	err := cmd.Start()
	if err == nil {
		finished := make(chan struct{})
		if c.Stop != nil {
			go stopGroup(cmd.Process.Pid, c.Stop, finished)
		}
		err = cmd.Wait()
		close(finished)
	}
	r := Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	switch {
	case err == nil:
	case ctx.Err() == context.DeadlineExceeded:
		r.Code = 124
	default:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				r.Code = 128 + int(ws.Signal())
			} else {
				r.Code = exitErr.ExitCode()
			}
		} else {
			r.Code = 127
			r.Stderr = append(r.Stderr, []byte(err.Error()+"\n")...)
		}
	}
	return r
}

// stopGroup signals process group pid once stop is closed: SIGTERM, then
// SIGKILL to whatever is left after StopGrace, unless the command finished.
func stopGroup(pid int, stop <-chan struct{}, finished <-chan struct{}) {
	select {
	case <-finished:
		return
	case <-stop:
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-finished:
	case <-time.After(StopGrace):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
