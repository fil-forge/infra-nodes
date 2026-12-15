// Command filone-host runs the host commands of a FilOne node, one program for
// all of them:
//
//	filone-host <command> [arguments]
//
// where <command> is the name the shell script had, without .sh: reconcile,
// setup-vpn, deploy-apps and so on. systemd runs it from bin/filone-host in the
// node's checkout, and a command that starts another, as reconcile starts the
// deploys, runs this same program as a child.
package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	name := strings.TrimSuffix(os.Args[1], ".sh")
	run, ok := commands[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "filone-host: no command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	h := sys.NewOSHost()
	os.Exit(sys.Main(func() { run(h, os.Args[2:]) }))
}

func usage() {
	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintf(os.Stderr, "usage: filone-host <command> [arguments]\n\ncommands:\n  %s\n", strings.Join(names, "\n  "))
}
