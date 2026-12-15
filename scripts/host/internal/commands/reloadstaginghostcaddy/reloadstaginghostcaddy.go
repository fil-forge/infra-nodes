// Package reloadstaginghostcaddy is the port of reload-staging-host-caddy.sh:
// validate and reload the host-owned Caddy configuration for the staging
// node.
package reloadstaginghostcaddy

import (
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "reload-staging-host-caddy"

// Caddyfile is the host Caddy's configuration, which imports the staging
// node's snippet from the checkout.
const Caddyfile = "/root/storacha/caddy/Caddyfile"

// Main validates the host Caddy's configuration and reloads caddy-guppy, on a
// node whose node.env sets FILONE_HOST_CADDY=true.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	if n.Env.Default("FILONE_HOST_CADDY", "false") != "true" {
		return
	}

	if !n.Files.Exists(Caddyfile) {
		n.Die("host Caddyfile is missing: %s", Caddyfile)
	}
	if !onPath(n, "caddy") {
		n.Die("caddy is not installed on the host")
	}

	n.StreamOK("caddy", "validate", "--config", Caddyfile, "--adapter", "caddyfile")
	n.StreamOK("systemctl", "reload", "caddy-guppy")
	n.Say("host Caddy validated and caddy-guppy reloaded")
}

// onPath is `command -v tool`: an executable file of that name in a
// directory of PATH.
func onPath(n *node.Node, tool string) bool {
	for _, dir := range strings.Split(n.Getenv("PATH"), ":") {
		if dir == "" {
			dir = "."
		}
		fi, err := n.Files.Stat(dir + "/" + tool)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}
