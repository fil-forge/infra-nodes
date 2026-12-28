// Package node is what the commands share.
package node

import (
	"fmt"
	"io"
	"os"
)

// Host is the machine a command runs on. New returns the real one.
type Host struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer

	Docker  Docker
	Systemd Systemd
}

func New() *Host {
	return &Host{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
		Docker:  newDocker(),
		Systemd: newSystemd(),
	}
}

func (h *Host) Printf(format string, args ...any) { fmt.Fprintf(h.Out, format+"\n", args...) }
