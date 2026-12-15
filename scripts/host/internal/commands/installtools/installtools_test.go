package installtools

// The port of scripts/host/tests/install-tools.test.sh. The fake runner stands
// in for the stubs: uname answers the case's architecture, curl serves each
// release archive from a fixture named for the archive the URL ends in,
// sha256sum checks the pin against the fixture's bytes, tar and install unpack
// and copy as the real ones do, and the binaries record that they ran.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const nodeDir = "/opt/fil-one/nodes/test/node"

// archive is a fixture release archive's bytes: here, its own name.
func archive(name string) string { return "archive " + name }

func sha(name string) string {
	s := sha256.Sum256([]byte(archive(name)))
	return hex.EncodeToString(s[:])
}

type tc struct {
	*systest.Env
	settings map[string]string
	order    []string
	status   int
}

// setup is a node with cast and ucantool pinned to the fixtures, and WAL-G
// too when walg is given, on an x86_64 or aarch64 host.
func setup(t *testing.T, arch, walg string) *tc {
	t.Helper()
	c := &tc{Env: systest.New(t), settings: map[string]string{}}
	platform, walgArch := "linux_amd64", "amd64"
	if arch == "aarch64" {
		platform, walgArch = "linux_arm64", "aarch64"
	}
	c.set("FILONE_NODE", "test/node")
	c.set("FILONE_TAKES_BACKUPS", "true")
	c.set("TARGET_PLATFORM", platform)
	c.set("FOUNDRY_VERSION", "v1.7.1")
	c.set("FOUNDRY_SHA256", sha("foundry_v1.7.1_"+platform+".tar.gz"))
	c.set("UCANTOOL_VERSION", "v0.1.0")
	c.set("UCANTOOL_SHA256", sha("ucantool_0.1.0_"+platform+".tar.gz"))
	if walg != "" {
		c.set("WALG_VERSION", walg)
		c.set("WALG_SHA256", sha("wal-g-pg-22.04-"+walgArch+".tar.gz"))
	}
	c.Write(node.NodeConf, "FILONE_NODE=test/node\nFILONE_CHECKOUT=/opt/fil-one\n")
	c.Mkdir("/mnt/fil-one/control")
	c.Mkdir("/usr/local/bin")
	c.Run.OnFunc(func(sys.Cmd) sys.Result { return systest.OK(arch + "\n") }, "uname", "-m")
	c.Run.OnFunc(c.curl, "curl")
	c.Run.OnFunc(c.sha256sum, "sha256sum")
	c.Run.OnFunc(c.tar, "tar")
	c.Run.OnFunc(c.install, "install")
	return c
}

func (c *tc) set(k, v string) {
	if _, ok := c.settings[k]; !ok {
		c.order = append(c.order, k)
	}
	c.settings[k] = v
}

func (c *tc) run() {
	var b strings.Builder
	for _, k := range c.order {
		fmt.Fprintf(&b, "%s=%s\n", k, c.settings[k])
	}
	c.Write(nodeDir+"/node.env", b.String())
	c.Output.Reset()
	c.Host.Env = sys.NewEnv("PATH=/usr/sbin:/usr/bin:/sbin:/bin")
	c.status = sys.Main(func() { Main(c.Host, nil) })
}

func (c *tc) curl(cmd sys.Cmd) sys.Result {
	out, url := "", ""
	for i := 1; i < len(cmd.Argv); i++ {
		switch a := cmd.Argv[i]; {
		case a == "-o":
			out = cmd.Argv[i+1]
			i++
		case strings.HasPrefix(a, "-"):
		default:
			url = a
		}
	}
	name := url[strings.LastIndex(url, "/")+1:]
	if err := os.WriteFile(out, []byte(archive(name)), 0o644); err != nil {
		return systest.Fail(23, err.Error()+"\n")
	}
	return sys.Result{}
}

func (c *tc) sha256sum(cmd sys.Cmd) sys.Result {
	want, file, _ := strings.Cut(strings.TrimSuffix(string(cmd.Stdin), "\n"), "  ")
	data, err := os.ReadFile(file)
	got := sha256.Sum256(data)
	if err != nil || hex.EncodeToString(got[:]) != want {
		return sys.Result{Code: 1, Stdout: []byte(file + ": FAILED\n"),
			Stderr: []byte("sha256sum: WARNING: 1 computed checksum did NOT match\n")}
	}
	return systest.OK(file + ": OK\n")
}

// tar -xzf <archive> -C <dir> <member>: the fixture holds one binary,
// <member>, that records how it was run.
func (c *tc) tar(cmd sys.Cmd) sys.Result {
	dir, member := cmd.Argv[4], cmd.Argv[5]
	if err := os.WriteFile(filepath.Join(dir, member), []byte("#!/bin/sh\n# "+member+"\n"), 0o755); err != nil {
		return systest.Fail(2, err.Error()+"\n")
	}
	return sys.Result{}
}

// install -D -m 0755 <source> <path>, which creates the parents 0755.
func (c *tc) install(cmd sys.Cmd) sys.Result {
	src, dst := cmd.Argv[4], cmd.Argv[5]
	data, err := os.ReadFile(src)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(dst), 0o755)
	}
	if err == nil {
		err = os.WriteFile(dst, data, 0o755)
	}
	if err == nil {
		err = os.Chmod(dst, 0o755)
	}
	if err != nil {
		return systest.Fail(1, err.Error()+"\n")
	}
	return sys.Result{}
}

func (c *tc) called(prefix string) bool { return c.Run.RanPrefix(prefix) }
func (c *tc) calledAny(part string) bool {
	for _, l := range c.Run.Lines() {
		if strings.Contains(l, part) {
			return true
		}
	}
	return false
}
func (c *tc) walgAt(version string) string { return node.WalgLib + "/" + version + "/wal-g" }
func (c *tc) executable(p string) bool     { return c.Mode(p)&0o111 != 0 && c.Files.IsFile(p) }

func TestInstallTools(t *testing.T) {
	t.Parallel()

	t.Run("a node that pins no WAL-G", func(t *testing.T) {
		t.Parallel()
		c := setup(t, "x86_64", "")
		c.run()
		c.Check(c.status == 0, "succeeds")
		c.Check(c.executable("/usr/local/bin/cast"), "installs cast")
		c.Check(c.executable("/usr/local/bin/ucantool"), "installs ucantool")
		c.Check(!c.calledAny("wal-g"), "downloads no WAL-G")
		c.Check(!c.Exists("/usr/local/lib/fil-one/wal-g"), "creates no WAL-G directory")
	})

	t.Run("a node that pins WAL-G", func(t *testing.T) {
		t.Parallel()
		c := setup(t, "x86_64", "v3.0.10")
		c.run()
		c.Check(c.status == 0, "succeeds")
		c.Check(c.downloaded("https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-amd64.tar.gz"),
			"downloads the Postgres build for its release and architecture")
		c.Check(c.executable(c.walgAt("v3.0.10")), "installs it under a directory of its version")
		c.Check(c.Mode(c.walgAt("v3.0.10")) == 0o755, "executable by all, written by its owner")
		c.Check(c.Mode(filepath.Dir(c.walgAt("v3.0.10")))%8 >= 5,
			"in a directory every user may read, the container's postgres user among them")
		c.Check(!c.Exists("/usr/local/bin/wal-g"), "puts nothing named wal-g on PATH")
		c.Check(c.Read("/etc/fil-one/wal-g.version") == "v3.0.10 linux_amd64\n", "stamps the version and platform")
		c.Check(c.Run.Ran(c.Files.Path(c.walgAt("v3.0.10"))+" --version"), "runs it once installed")
		c.Check(c.executable("/usr/local/bin/cast") && c.executable("/usr/local/bin/ucantool"),
			"still installs cast and ucantool where they were")
		c.Run.Reset()
		c.run()
		c.Check(c.status == 0, "a re-run succeeds")
		c.Check(!c.called("curl "), "downloading nothing")
		c.Check(c.Said("wal-g already at v3.0.10 linux_amd64"), "and says so")
	})

	t.Run("a new WAL-G pin", func(t *testing.T) {
		t.Parallel()
		c := setup(t, "x86_64", "v3.0.10")
		c.run()
		c.set("WALG_VERSION", "v3.0.11")
		c.run()
		c.Check(c.status == 0, "succeeds")
		c.Check(c.downloaded("https://github.com/wal-g/wal-g/releases/download/v3.0.11/wal-g-pg-22.04-amd64.tar.gz"),
			"downloads the new version")
		c.Check(c.executable(c.walgAt("v3.0.11")), "installs it beside the old one")
		c.Check(c.executable(c.walgAt("v3.0.10")), "and leaves the old one for archive_command until a pass moves it on")
	})

	t.Run("an arm64 node that pins WAL-G", func(t *testing.T) {
		t.Parallel()
		c := setup(t, "aarch64", "v3.0.10")
		c.run()
		c.Check(c.status == 0, "succeeds")
		c.Check(c.downloaded("https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-aarch64.tar.gz"),
			"downloads the aarch64 build")
		c.Check(c.executable(c.walgAt("v3.0.10")), "installs it")
	})

	t.Run("a WAL-G archive that does not match its pin", func(t *testing.T) {
		t.Parallel()
		c := setup(t, "x86_64", "v3.0.10")
		c.set("WALG_SHA256", strings.Repeat("0", 64))
		c.run()
		c.Check(c.status != 0, "fails")
		c.Check(!c.Exists(c.walgAt("v3.0.10")), "installs nothing")
		c.Check(!c.Exists("/etc/fil-one/wal-g.version"), "and stamps nothing")
	})
}

// downloaded reports whether curl fetched url.
func (c *tc) downloaded(url string) bool {
	for _, call := range c.Run.Calls() {
		if call.Argv[0] == "curl" && call.Argv[len(call.Argv)-1] == url {
			return true
		}
	}
	return false
}
