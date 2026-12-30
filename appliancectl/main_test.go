package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/blobsync"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/standby"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

// With FILONE_TEST_ROOT set, this test binary is appliancectl active-role on a
// machine whose files are under that directory: TestActiveRoleSuite passes the
// binary itself to the script's tests.
func TestMain(m *testing.M) {
	root := os.Getenv("FILONE_TEST_ROOT")
	if root == "" {
		os.Exit(m.Run())
	}
	h := node.New()
	h.Root = root
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	h.Device = func(path string) (uint64, error) {
		if path == "/" {
			return 1, nil
		}
		return 2, nil
	}
	stubs := stubPrograms{h, map[string]stubPeer{}}
	if err := stubs.certify(); err != nil {
		panic(err)
	}
	h.Docker, h.Systemd, h.Dial = stubDocker{stubPrograms: stubs}, stubSystemd{stubs}, stubs.dial
	os.Exit(run(h, append([]string{"active-role"}, os.Args[1:]...)))
}

// stubPrograms answers what the commands ask of Docker, systemd and OpenBao by
// running the docker, systemctl and curl that the suite puts on PATH, with the
// command lines active-role.sh runs. The suite holds the script and the port to
// the same calls that way.
type stubPrograms struct {
	*node.Host
	peers map[string]stubPeer // by the address of their API
}

type stubPeer struct {
	pin         string // the file with the certificate the machine committed
	certificate tls.Certificate
}

// certify gives each machine of the node a certificate of its own and commits
// it, in place of the suite's text file.
func (s stubPrograms) certify() error {
	pins, err := filepath.Glob(s.Root + "/opt/fil-one/nodes/*/*/machines/*/openbao.crt")
	if err != nil {
		return err
	}
	for _, pin := range pins {
		settings, err := os.ReadFile(filepath.Join(filepath.Dir(pin), "machine.env"))
		if err != nil {
			return err
		}
		_, address, _ := strings.Cut(string(settings), "OPENBAO_ADDRESS=")
		address, _, _ = strings.Cut(address, "\n")
		certificate, committed, err := testcert.New(address)
		if err != nil {
			return err
		}
		if err := os.WriteFile(pin, []byte(committed), 0o644); err != nil {
			return err
		}
		s.peers[address+":"+node.OpenBaoAPIPort] = stubPeer{pin, certificate}
	}
	return nil
}

func (s stubPrograms) run(stdin, name string, args ...string) (string, error) {
	r := s.Run(node.Command{Name: name, Args: args, Env: os.Environ(), Stdin: strings.NewReader(stdin)})
	if !r.OK() {
		return r.Stdout, fmt.Errorf("%s exited with %d: %s", name, r.Code, r.Stderr)
	}
	return r.Stdout, nil
}

// stubDocker answers what active-role asks; a call of another command panics.
type stubDocker struct {
	node.Docker
	stubPrograms
}

func (d stubDocker) IsRunning(container string) (bool, error) {
	output, err := d.run("", "docker", "inspect", "-f", "{{.State.Running}}", container)
	return strings.TrimSpace(output) == "true", err
}

func (d stubDocker) MountSources(container string) ([]string, error) {
	output, err := d.run("", "docker", "inspect", "-f", "{{range .Mounts}}{{println .Source}}{{end}}", container)
	return strings.Split(output, "\n"), err
}

func (d stubDocker) call(args ...string) error {
	_, err := d.run("", "docker", args...)
	return err
}

func (d stubDocker) Stop(container string) error    { return d.call("stop", container) }
func (d stubDocker) Restart(container string) error { return d.call("restart", container) }
func (d stubDocker) Remove(container string) error  { return d.call("rm", container) }

func (d stubDocker) ListProject(project string) ([]string, error) {
	output, err := d.run("", "docker", "ps", "-a", "--filter", "label=com.docker.compose.project="+project,
		"--format", "{{.Names}}")
	return strings.Fields(output), err
}

func (d stubDocker) ListRunning() ([]string, error) {
	output, err := d.run("", "docker", "ps", "--format", "{{.Names}}")
	return strings.Fields(output), err
}

func (d stubDocker) HasImage(image string) (bool, error) {
	err := d.call("image", "inspect", image)
	return err == nil, err
}

type stubSystemd struct{ stubPrograms }

func (s stubSystemd) call(args ...string) error {
	_, err := s.run("", "systemctl", args...)
	return err
}

func (s stubSystemd) Start(unit string) error { return s.call("start", unit) }
func (s stubSystemd) StartWithoutWaiting(unit string) error {
	return s.call("start", "--no-block", unit)
}
func (s stubSystemd) Stop(units ...string) error {
	return s.call(append([]string{"stop"}, units...)...)
}
func (s stubSystemd) EnableNow(unit string) error  { return s.call("enable", "--now", unit) }
func (s stubSystemd) DisableNow(unit string) error { return s.call("disable", "--now", unit) }
func (s stubSystemd) IsActive(unit string) bool    { return s.call("is-active", "--quiet", unit) == nil }
func (s stubSystemd) ActiveState(unit string) string {
	output, _ := s.run("", "systemctl", "is-active", unit)
	return strings.TrimSpace(output)
}
func (s stubSystemd) IsEnabled(unit string) bool { return s.call("is-enabled", "--quiet", unit) == nil }

// dial connects to a server that lives as long as this process and answers for
// the OpenBao at the address.
func (s stubPrograms) dial(ctx context.Context, network, address string) (net.Conn, error) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(s.bao))
	peer, isPeer := s.peers[address]
	switch {
	case network == "unix" && address == s.Root+"/run/fil-one/bao/api.sock":
		server.Start()
	case network == "tcp" && isPeer:
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.peerBao(w, r, peer.pin, address) })
		server.TLS = &tls.Config{Certificates: []tls.Certificate{peer.certificate}}
		server.StartTLS()
	default:
		return nil, fmt.Errorf("no OpenBao listens on %s %s", network, address)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
}

func (s stubPrograms) bao(w http.ResponseWriter, r *http.Request) {
	bao := func(args ...string) (string, error) {
		return s.run("", "docker", append([]string{"exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200",
			"-e", "BAO_TOKEN", node.BaoContainer, "bao"}, args...)...)
	}
	var answer string
	var err error
	switch r.URL.Path {
	case "/v1/sys/seal-status":
		_, err = bao("status")
		answer = `{"sealed":false}`
	case "/v1/sys/leader":
		answer, err = bao("read", "-field=leader_address", "sys/leader")
		answer = fmt.Sprintf(`{"leader_address":%q}`, strings.TrimSpace(answer))
	case "/v1/sys/storage/raft/configuration":
		answer, err = bao("read", "-format=json", "sys/storage/raft/configuration")
	default:
		err = fmt.Errorf("unexpected request: %s", r.URL)
	}
	reply(w, answer, err)
}

func reply(w http.ResponseWriter, answer string, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, answer)
}

func (s stubPrograms) peerBao(w http.ResponseWriter, r *http.Request, pin, address string) {
	args, header := []string{"-sS", "--cacert", pin}, ""
	if token := r.Header.Get("X-Vault-Token"); token != "" {
		args, header = append(args, "-H", "@-"), "X-Vault-Token: "+token
	}
	answer, err := s.run(header, "curl", append(args, "https://"+address+r.URL.Path)...)
	reply(w, answer, err)
}

func TestActiveRoleSuite(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	suite := exec.Command("bash", "../scripts/host/tests/active-role.test.sh")
	suite.Env = append(os.Environ(), "ACTIVE_ROLE_COMMAND="+binary)
	output, err := suite.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	t.Logf("%d checks passed", strings.Count(string(output), "  ok   "))
}

func TestCommandLine(t *testing.T) {
	for name, test := range map[string]struct {
		args       []string
		code       int
		out, error string
	}{
		"no command prints the usage":                   {nil, 2, "", usage},
		"a group alone prints the usage":                {[]string{"openbao"}, 2, "", usage},
		"an unknown command prints the usage":           {[]string{"openbao", "promotes"}, 2, "", usage},
		"an unknown role command prints the usage":      {[]string{"active-role", "claims"}, 2, "", usage},
		"promote takes no argument":                     {[]string{"openbao", "promote", "now"}, 2, "", usage},
		"a role command takes no argument":              {[]string{"active-role", "claim", "now"}, 2, "", usage},
		"help describes every command":                  {[]string{"openbao", "rejoin", "--help"}, 0, help, ""},
		"version prints the version":                    {[]string{"version"}, 0, "dev\n", ""},
		"switchover without a letter says what to pass": {[]string{"openbao", "switchover"}, 1, "", "ERROR: pass the letter of the machine to hand over to, such as b\n"},
		"a command refuses to run without root":         {[]string{"active-role", "status"}, 1, "", "ERROR: must run as root\n"},
		"an unknown postgres command prints the usage":  {[]string{"postgres", "demote"}, 2, "", usage},
		"step-down takes no argument":                   {[]string{"postgres", "step-down", "now"}, 2, "", usage},
		"rejoin without a letter says what to pass":     {[]string{"postgres", "rejoin"}, 1, "", "ERROR: pass the letter of the machine to follow, such as b\n"},
		// "soon" is no WAL position.
		"promote refuses what is no WAL position":         {[]string{"postgres", "promote", "--after", "soon"}, 1, "", "ERROR: 'soon' is not a WAL position, such as 0/5000028: pass the one step-down printed\n"},
		"promote takes only --after":                      {[]string{"postgres", "promote", "now"}, 1, "", "ERROR: promote takes only --after <position>\n"},
		"a postgres command refuses to run without root":  {[]string{"postgres", "step-down"}, 1, "", "ERROR: must run as root\n"},
		"an unknown blob-sync command prints the usage":   {[]string{"blob-sync", "push"}, 2, "", usage},
		"a blob-sync command takes no argument":           {[]string{"blob-sync", "install", "now"}, 2, "", usage},
		"an unknown standby command prints the usage":     {[]string{"standby", "checks"}, 2, "", usage},
		"standby check takes no argument":                 {[]string{"standby", "check", "now"}, 2, "", usage},
		"standby check refuses to run without root":       {[]string{"standby", "check"}, 1, "", "ERROR: must run as root\n"},
		"standby status takes no argument":                {[]string{"standby", "status", "now"}, 2, "", usage},
		"standby status refuses to run without root":      {[]string{"standby", "status"}, 1, "", "ERROR: must run as root\n"},
		"a blob-sync command refuses to run without root": {[]string{"blob-sync", "install"}, 1, "", "ERROR: must run as root\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errors bytes.Buffer
			h := node.New()
			h.Out, h.Err = &out, &errors
			h.Euid = func() int { return 1000 }
			h.Run = func(c node.Command) node.Result { t.Fatalf("ran %s", c.Name); return node.Result{} }
			h.Docker, h.Systemd, h.Postgres = nil, nil, nil
			code := run(h, test.args)
			if code != test.code || out.String() != test.out || errors.String() != test.error {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errors.String())
			}
		})
	}
}

func TestStandbyStatusExitsOneWithoutAnErrorLine(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"etc/fil-one/node.conf":       "FILONE_NODE=any\nFILONE_CHECKOUT=" + root + "/checkout\n",
		"checkout/nodes/any/node.env": "FILONE_NODE=any\n",
		"mnt/fil-one/control/any":     "",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out, errors bytes.Buffer
	h := node.New()
	h.Root, h.Out, h.Err = root, &out, &errors
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Device = func(path string) (uint64, error) { return uint64(len(path)), nil }
	code := run(h, []string{"standby", "status"})
	if code != 1 || !strings.Contains(out.String(), "is not a standby") || errors.Len() != 0 {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errors.String())
	}
}

func TestExitCodeIsRrsyncsStatusWhenServeRanIt(t *testing.T) {
	for name, test := range map[string]struct {
		err    error
		code   int
		stderr string
	}{
		"no error": {nil, 0, ""},
		// The rsync that pulls reads this status as the sender's own.
		"rrsync ended with files gone before they were sent": {blobsync.RsyncStatus(24), 24, ""},
		"rrsync ended with a transfer that failed in part":   {fmt.Errorf("serve: %w", blobsync.RsyncStatus(23)), 23, ""},
		"a standby that is not ready":                        {standby.ErrNotReady, 1, ""},
		"any other failure":                                  {errors.New("refusing to serve blobs"), 1, "ERROR: refusing to serve blobs\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			h := node.New()
			h.Err = &stderr
			if code := exitCode(h, test.err); code != test.code || stderr.String() != test.stderr {
				t.Errorf("exit %d, stderr %q", code, stderr.String())
			}
		})
	}
}
