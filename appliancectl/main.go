// appliancectl runs the operations of a storage appliance that need more than a
// few commands in order. It runs as root, on the machine it acts on.
package main

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// version is the commit a published build was made from.
var version = "dev"

//go:embed help.txt
var help string

const usage = `Usage:
  appliancectl version
  appliancectl --help
`

func main() { os.Exit(run(node.New(), os.Args[1:])) }

// run returns the exit code: 0, 1 for a refusal or a failure, 2 for a command
// line it does not know.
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
	if err := command(); err != nil {
		fmt.Fprintf(h.Err, "ERROR: %v\n", err)
		return 1
	}
	return 0
}

func parse(h *node.Host, args []string) func() error {
	if len(args) == 1 && args[0] == "version" {
		return func() error { h.Printf("%s", version); return nil }
	}
	return nil
}
