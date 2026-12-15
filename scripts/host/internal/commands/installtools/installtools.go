// Package installtools is the port of scripts/host/install-tools.sh: install
// the tools pinned in the node's node.env, ucantool and cast for the identity
// tooling, and WAL-G on a node that pins it.
//
// Run by provision-platform, and directly for a version bump: upgrading a tool
// is a new pin merged to this repository and a re-run of this command, never a
// replaced instance. Each binary is fetched from a pinned release and
// checksum-verified, and an installed copy that already matches its pin is
// left alone, so re-runs are cheap and offline-safe.
//
// Key generation uses ucantool and cast. WAL-G runs inside the Postgres
// container and the base backup's, which mount the directory each version is
// installed under. The deploy commands never call this, so the unattended
// reconcile path gains no dependency on GitHub releases. Until this has run
// for a new WAL-G pin, archive_command goes on running the version before it,
// or, on a node archiving for the first time, fails, and the archive alert
// fires; the deploys carry on.
package installtools

import (
	"os"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "install-tools"

// Main runs the command.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	h.Say("=== install tools (%s) ===", n.Name)

	arch, _ := h.OutOK("uname", "-m")
	var hostPlatform string
	switch arch {
	case "x86_64":
		hostPlatform = "linux_amd64"
	case "aarch64", "arm64":
		hostPlatform = "linux_arm64"
	default:
		again, _ := h.OutOK("uname", "-m")
		h.Die("unsupported host architecture '%s'; expected x86_64 or aarch64", again)
	}

	target := n.Getenv("TARGET_PLATFORM")
	if target != hostPlatform {
		h.Die("node target platform '%s' does not match host platform '%s'", n.Env.Default("TARGET_PLATFORM", "unset"), hostPlatform)
	}
	h.Say("  target platform: %s", target)

	// Only cast. forge, anvil and chisel are a compiler and two test tools
	// that this node has no use for.
	foundry := n.Getenv("FOUNDRY_VERSION")
	installFromArchive(n, "cast", foundry, n.Getenv("FOUNDRY_SHA256"),
		"https://github.com/foundry-rs/foundry/releases/download/"+foundry+"/foundry_"+foundry+"_"+target+".tar.gz",
		"cast", "")
	h.StreamOK("cast", "--version")

	// The release tag carries a leading v; the asset name does not.
	ucantool := n.Getenv("UCANTOOL_VERSION")
	installFromArchive(n, "ucantool", ucantool, n.Getenv("UCANTOOL_SHA256"),
		"https://github.com/fil-forge/ucantool/releases/download/"+ucantool+"/ucantool_"+strings.TrimPrefix(ucantool, "v")+"_"+target+".tar.gz",
		"ucantool", "")
	if r := h.Exec(sys.Cmd{Argv: []string{"ucantool", "--help"}, Stderr: h.Stderr}); !r.OK() {
		h.Exit(r.Code)
	}

	// WAL-G publishes its Postgres builds by Ubuntu release and by
	// architecture, with aarch64 where the node says arm64. Each version goes
	// in a directory of its own; the earlier ones stay, and are removed by
	// hand once nothing runs them (docs/RUNBOOK.md).
	if n.NodeHasWalg() {
		walgArch := "amd64"
		if target == "linux_arm64" {
			walgArch = "aarch64"
		}
		asset := "wal-g-pg-22.04-" + walgArch
		version := n.Getenv("WALG_VERSION")
		installFromArchive(n, "wal-g", version, n.Getenv("WALG_SHA256"),
			"https://github.com/wal-g/wal-g/releases/download/"+version+"/"+asset+".tar.gz",
			asset, n.WalgBinary())
		h.StreamOK(h.Files.Path(n.WalgBinary()), "--version")
	}

	h.Say("=== tools installed ===")
}

// installFromArchive is install_from_archive <name> <version> <sha256> <url>
// <member> [<path>]: path is where the binary goes, /usr/local/bin/<name>
// unless given.
//
// The pinned checksums cover the release archives, not the extracted
// binaries, so a version-and-platform stamp next to each binary records which
// pin installed it.
func installFromArchive(n *node.Node, name, version, sha256, url, member, path string) {
	if path == "" {
		path = "/usr/local/bin/" + name
	}
	stamp := "/etc/fil-one/" + name + ".version"
	expected := version + " " + n.Getenv("TARGET_PLATFORM")

	if version == "" || sha256 == "" {
		n.Die("no %s pin: set its version and sha256 in nodes/%s/node.env", name, n.Name)
	}

	if fi, err := n.Files.Stat(path); err == nil && (fi.IsDir() || fi.Mode().Perm()&0o111 != 0) {
		if got, _ := n.Files.ReadString(stamp); got == expected {
			n.Say("  %s already at %s", name, expected)
			return
		}
	}

	tmp := mktempDir(n.Host)
	// bash left the directory behind when a step failed; it goes either way
	// here.
	defer os.RemoveAll(tmp)
	n.Say("  fetching %s %s", name, version)
	archive := tmp + "/archive.tar.gz"
	n.StreamOK("curl", "-fsSL", "-o", archive, url)
	if r := n.Exec(sys.Cmd{Argv: []string{"sha256sum", "-c", "-"}, Stdin: []byte(sha256 + "  " + archive + "\n"),
		Stdout: n.Stdout, Stderr: n.Stderr}); !r.OK() {
		n.Exit(r.Code)
	}
	n.StreamOK("tar", "-xzf", archive, "-C", tmp, member)
	n.StreamOK("install", "-D", "-m", "0755", tmp+"/"+member, n.Files.Path(path))
	if err := n.Files.WriteAtomic(stamp, []byte(expected+"\n"), 0o644); err != nil {
		n.Warn("%s: %v", stamp, err)
		n.Exit(1)
	}
}

// mktempDir is mktemp -d: a new directory in TMPDIR, or /tmp, under the
// Files root.
func mktempDir(h *sys.Host) string {
	base := h.Env.Default("TMPDIR", "/tmp")
	if err := h.Files.MkdirAll(base, 0o755); err != nil {
		h.Warn("mktemp: failed to create directory via template '%s/tmp.XXXXXXXXXX': %v", base, err)
		h.Exit(1)
	}
	dir, err := os.MkdirTemp(h.Files.Path(base), "tmp.")
	if err != nil {
		h.Warn("mktemp: failed to create directory via template '%s/tmp.XXXXXXXXXX': %v", base, err)
		h.Exit(1)
	}
	return dir
}
