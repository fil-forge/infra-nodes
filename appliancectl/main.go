// appliancectl runs the operations of a storage appliance that need more than a
// few commands in order. It runs as root, on the machine it acts on.
package main

import (
	"bufio"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/activerole"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/blobsync"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/openbaorole"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/postgresrole"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/standby"
)

// version is the commit a published build was made from.
var version = "dev"

//go:embed help.txt
var help string

const usage = `Usage:
  appliancectl openbao promote
  appliancectl openbao switchover <letter of the machine to hand over to>
  appliancectl openbao rejoin <letter of the machine to join>
  appliancectl postgres promote [--after <position>]
  appliancectl postgres step-down
  appliancectl postgres rejoin <letter of the machine to follow>
  appliancectl active-role status | stand-down | resume
  appliancectl active-role boot | reclaim | claim | release
  appliancectl blob-sync keygen | pull
  appliancectl blob-sync install | serve
  appliancectl standby status
  appliancectl standby check
  appliancectl version
  appliancectl --help
`

func main() { os.Exit(run(node.New(), os.Args[1:])) }

// run returns the exit code: 0, 1 for a refusal or a failure, 2 for a command
// line it does not know, and rrsync's own status when blob-sync serve ran it.
func run(h *node.Host, args []string) int {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			fmt.Fprint(h.Out, help)
			return 0
		}
	}
	command := parse(h, args)
	if command == nil {
		fmt.Fprint(h.Err, usage)
		return 2
	}
	return exitCode(h, command())
}

func exitCode(h *node.Host, err error) int {
	var rsync blobsync.RsyncStatus
	switch {
	case err == nil:
		return 0
	case errors.Is(err, standby.ErrNotReady):
		return 1 // its screen says why
	case errors.As(err, &rsync):
		return int(rsync) // rsync has said why, on the machine that pulls
	}
	fmt.Fprintf(h.Err, "ERROR: %v\n", err)
	return 1
}

func parse(h *node.Host, args []string) func() error {
	if len(args) == 1 && args[0] == "version" {
		return func() error { h.Printf("%s", version); return nil }
	}
	if len(args) < 2 {
		return nil
	}
	rest := args[2:]
	switch args[0] {
	case "active-role":
		if command, ok := activerole.Commands[args[1]]; ok && len(rest) == 0 {
			return func() error { return command(h) }
		}
	case "blob-sync":
		if command, ok := blobsync.Commands[args[1]]; ok && len(rest) == 0 {
			return func() error { return command(h) }
		}
	case "standby":
		if command, ok := standby.Commands[args[1]]; ok && len(rest) == 0 {
			return func() error { return command(h) }
		}
	case "openbao":
		switch args[1] {
		case "promote":
			if len(rest) == 0 {
				return func() error { return openbaorole.Promote(h) }
			}
		case "switchover":
			return func() error {
				return openbaorole.Switchover(h, rest, func() (string, error) { return readSecret(h, "root token: ") })
			}
		case "rejoin":
			return func() error { return openbaorole.Rejoin(h, rest) }
		}
	case "postgres":
		switch args[1] {
		case "promote":
			return func() error { return postgresrole.Promote(h, rest) }
		case "step-down":
			if len(rest) == 0 {
				return func() error { return postgresrole.StepDown(h, rest) }
			}
		case "rejoin":
			return func() error { return postgresrole.Rejoin(h, rest) }
		}
	}
	return nil
}

// readSecret reads a line without echoing it. An interrupt restores the terminal
// before the process ends.
func readSecret(h *node.Host, prompt string) (string, error) {
	file, ok := h.In.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		line, err := bufio.NewReader(h.In).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return strings.TrimSpace(line), nil
	}
	fd := int(file.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	defer close(done)
	defer signal.Stop(interrupted)
	go func() {
		select {
		case <-interrupted:
			_ = term.Restore(fd, before)
			fmt.Fprintln(h.Err)
			os.Exit(130)
		case <-done:
		}
	}()
	fmt.Fprint(h.Err, prompt)
	secret, err := term.ReadPassword(fd)
	fmt.Fprintln(h.Err)
	return strings.TrimSpace(string(secret)), err
}
