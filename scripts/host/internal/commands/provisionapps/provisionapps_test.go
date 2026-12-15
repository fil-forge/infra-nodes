package provisionapps

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/appstest"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

type prov struct {
	*appstest.Node
	deployCode int
	// markersAtDeploy is which Piris had a marker when the deploy ran.
	markersAtDeploy []string
	deployStreamed  bool
	failing         map[string]bool // acceptance commands that fail, by a word of their line
	sealedPolls     int             // bao status answers sealed this many times after the restart
	restarted       bool
}

// setup is an onboarded staging node whose two Piris have data directories
// and have never run init, and whose checks all pass.
func setup(t *testing.T, nodeEnv string) *prov {
	t.Helper()
	p := &prov{Node: appstest.New(t, nodeEnv), failing: map[string]bool{}}
	p.Onboarded()
	p.Mkdir("/mnt/fil-one/piri-0/piri")
	p.Mkdir("/mnt/fil-one/piri-1/piri")
	p.Write(appstest.Checkout+"/systemd/filone-reconcile.timer", "[Timer]\n")
	p.Mkdir(node.SystemdDir)
	p.Run.Handle(p.answer)
	return p
}

func (p *prov) answer(c sys.Cmd) (sys.Result, bool) {
	argv := c.Argv
	line := strings.Join(argv, " ")
	switch {
	case systest.HasPrefix(argv, p.Self, DeployCommand):
		p.markersAtDeploy = nil
		for _, s := range []string{"piri-0", "piri-1"} {
			if p.Exists("/mnt/fil-one/" + s + "/piri/allow-new-proof-set") {
				p.markersAtDeploy = append(p.markersAtDeploy, s)
			}
		}
		p.deployStreamed = c.Stdout != p.Stdout
		if c.Stdout != nil {
			c.Stdout.Write([]byte("deploying\n"))
		}
		return sys.Result{Code: p.deployCode}, true
	case systest.HasPrefix(argv, "docker", "logs", "--since"):
		return sys.Result{Stdout: []byte("init: registering\nwaiting"), Stderr: []byte("")}, true
	case systest.HasPrefix(argv, "docker", "restart", node.BaoContainer):
		p.restarted = true
		return systest.OK(node.BaoContainer + "\n"), true
	case p.restarted && strings.HasSuffix(line, "filone-openbao bao status") && p.sealedPolls > 0:
		p.sealedPolls--
		return sys.Result{Code: 2}, true
	}
	for word := range p.failing {
		if strings.Contains(line, word) {
			return sys.Result{Code: 22}, true
		}
	}
	return sys.Result{}, false
}

// streamedLog is the deploy's output among passes of the log drain, the
// last of them after the deploy.
var streamedLog = regexp.MustCompile(`^(  piri-0 \| init: registering\n  piri-0 \| waiting)*deploying\n(  piri-0 \| init: registering\n  piri-0 \| waiting)+$`)

func (p *prov) provision() int { return p.Status(func() { Main(p.Host, nil) }) }

// secrets is what the operator types for the three prompts.
const secrets = "rpc-token\n"

// TestLibChecks ports lib.test.sh's check of provision-apps.sh.
func TestLibChecks(t *testing.T) {
	t.Parallel()
	t.Run("provision-apps.sh", func(t *testing.T) {
		t.Parallel()
		p := setup(t, strings.Replace(appstest.DefaultEnv, "INGOT_LOCAL_BLOB_MAX_BYTES=1000000", "INGOT_LOCAL_BLOB_MAX_BYTES=0", 1))
		p.Stdin = strings.NewReader(secrets)
		status := p.provision()
		p.Check(status == 1 && strings.HasPrefix(p.Err.String(), "ERROR: INGOT_LOCAL_BLOB_MAX_BYTES in ") &&
			len(p.BaoLines()) == 0 && !strings.Contains(p.Out.String(), "[1/4]"),
			"checks the apps' inputs before it asks for anything")
	})
}

// TestProofSetGuard ports proof-set-guard.test.sh's checks of
// provision-apps.sh.
func TestProofSetGuard(t *testing.T) {
	t.Parallel()
	t.Run("provision-apps.sh", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Stdin = strings.NewReader(secrets)
		p.provision()
		p.Check(len(p.markersAtDeploy) == 2, "writes the markers before its deploy")
		p.Check(onlyProvisionWritesMarkers(t), "is the only host script that writes them")
	})
}

// onlyProvisionWritesMarkers reports whether the Go host commands that
// write the proof set markers, or name the marker file, are this one and the
// node package that defines the function.
func onlyProvisionWritesMarkers(t *testing.T) bool {
	internal, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var writers []string
	err = filepath.WalkDir(internal, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "WriteNewProofSetMarkers") || strings.Contains(string(data), "allow-new-proof-set") {
			rel, _ := filepath.Rel(internal, path)
			writers = append(writers, filepath.Dir(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"node": true, "commands/provisionapps": true}
	for _, w := range writers {
		if !want[w] {
			t.Logf("%s names the proof set markers", w)
			return false
		}
	}
	return len(writers) >= 2
}

func TestProvisionApps(t *testing.T) {
	t.Parallel()

	t.Run("provisions a new node, streaming the Piri logs", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Containers["filone-piri-0"] = true
		p.Mkdir("/proc/spl/kstat/zfs")
		p.Stdin = strings.NewReader(secrets)
		status := p.provision()
		p.Check(status == 0, "succeeds, status %d", status)
		out := p.Out.String()
		p.Check(strings.HasPrefix(out, `=== provision apps (test/node) ===
[1/4] Checking onboarding completed
  piri-0: did:web:piri-0.piri.example.test (key: did:key:zpiri0)
  piri-1: did:web:piri-1.piri.example.test (key: did:key:zpiri1)
  Ingot: did:web:ingot.example.test (key: did:key:zingot)
[2/4] Operator-supplied secrets

  external#chain_rpc_token written
  node.env names no object storage, so no object storage credentials are needed
[3/4] Starting
  piri-0: allowed to create a proof set on its first init
  piri-1: allowed to create a proof set on its first init
  first Piri start; the Piri logs follow, each prefixed with its service name
`), "prints each step: got\n%s", out)
		// The deploy runs beside the log drain, which passes as often as
		// the deploy takes, and once more after it.
		streamed := out[strings.Index(out, "service name\n")+len("service name\n") : strings.Index(out, "[4/4]")]
		p.Check(streamedLog.MatchString(streamed), "prints piri-0's log while the deploy runs and after it, each line prefixed: %q", streamed)
		p.Check(!strings.Contains(out, "piri-1 |"), "skips a Piri whose container does not exist")
		p.Check(strings.HasSuffix(out, `[4/4] Acceptance checks
  ok    OpenBao restarts and unseals against central
  ok    piri-0 answers /readyz
  ok    piri-1 answers /readyz
  ok    Ingot answers /health
  ok    Caddy serves https://piri-0.piri.example.test with an issued certificate
  ok    Caddy serves the node status document at https://piri-0.piri.example.test
  ok    Caddy serves https://piri-1.piri.example.test with an issued certificate
  ok    Caddy serves the node status document at https://piri-1.piri.example.test
  ok    Caddy serves ingot.example.test with an issued certificate

Installing the systemd units
  installed filone-reconcile.timer

=== node provisioned ===
Last step, the timers:
  systemctl enable --now filone-reconcile.timer
  systemctl enable --now filone-seal-token-renew.timer
  systemctl enable --now filone-pool-health.timer
`), "ends with the checks and the timers: got\n%s", out)
		p.Check(p.deployStreamed, "runs the deploy beside the log")
		token, _ := p.Get("external", "chain_rpc_token")
		p.Check(token == "rpc-token", "stores the token it was given")
		p.Check(p.Exists("/etc/systemd/system/filone-reconcile.timer"), "installs the units")
		for _, l := range []string{
			"docker exec filone-piri-1 wget -q -O - http://localhost:3000/readyz",
			"docker exec filone-ingot curl -sf http://localhost:9000/health",
			"curl -sf --max-time 20 https://piri-0.piri.example.test/.well-known/filone-node-status.json",
			"curl -sf --max-time 20 https://ingot.example.test/health",
			"docker restart filone-openbao",
		} {
			p.Check(p.Run.Ran(l), "runs %s", l)
		}
	})

	t.Run("deploys plainly once every Piri has a proof set", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Put("external", "chain_rpc_token", "kept")
		p.Write("/mnt/fil-one/piri-0/piri/piri-config.toml", "[pdp]\nproof_set = 3\n")
		p.Write("/mnt/fil-one/piri-1/piri/piri-config.toml", "[pdp]\nproof_set = 4\n")
		status := p.provision()
		p.Check(status == 0, "succeeds")
		p.Check(p.Said("[2/4] Operator-supplied secrets\n  chain.love access token already stored\n"), "keeps a stored secret")
		p.Check(p.Said("[3/4] Starting\ndeploying\n[4/4]"), "writes no marker and streams no log")
		p.Check(!p.deployStreamed && len(p.markersAtDeploy) == 0, "runs the deploy in the foreground")
		p.Check(!p.Said("filone-pool-health.timer"), "names no pool timer on a node without ZFS")
	})

	t.Run("asks for the object storage credentials", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv+"PIRI_S3_ENDPOINT=https://s3.example.test\nPIRI_S3_PATH=bucket/piri\n")
		p.Stdin = strings.NewReader("rpc\nAKID\nSECRET\n")
		status := p.provision()
		p.Check(status == 0, "succeeds, status %d", status)
		id, _ := p.Get("external", "piri_s3_access_key_id")
		secret, _ := p.Get("external", "piri_s3_secret_access_key")
		p.Check(id == "AKID" && secret == "SECRET", "stores both")
		p.Check(!p.Said("no object storage credentials are needed"), "does not say none are needed")
	})

	t.Run("creates a Piri's data directory on a new volume", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Files.RemoveAll("/mnt/fil-one/piri-1/piri")
		p.Mkdir("/mnt/fil-one/piri-1/lost+found")
		dev := p.Files.DeviceOf
		p.Files.DeviceOf = func(path string) (uint64, error) {
			if p.Files.Unroot(p.Files.Path(path)) == "/mnt/fil-one/piri-1" {
				return 7, nil
			}
			return dev(path)
		}
		p.Stdin = strings.NewReader(secrets)
		status := p.provision()
		p.Check(status == 0, "succeeds, status %d", status)
		p.Check(p.Said("  Ingot: did:web:ingot.example.test (key: did:key:zingot)\n  created /mnt/fil-one/piri-1/piri\n[2/4]"), "says so")
		p.Check(p.Mode("/mnt/fil-one/piri-1/piri") == 0o755, "at 0755")
	})

	t.Run("refuses a new volume that holds data at its root", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Files.RemoveAll("/mnt/fil-one/piri-1/piri")
		p.Write("/mnt/fil-one/piri-1/blobs/x", "x")
		dev := p.Files.DeviceOf
		p.Files.DeviceOf = func(path string) (uint64, error) {
			if p.Files.Unroot(p.Files.Path(path)) == "/mnt/fil-one/piri-1" {
				return 7, nil
			}
			return dev(path)
		}
		status := p.provision()
		p.Check(status == 1, "exits 1")
		p.Check(p.Err.String() == "ERROR: /mnt/fil-one/piri-1 holds data outside /mnt/fil-one/piri-1/piri; move it into /mnt/fil-one/piri-1/piri first\n", "says why: %q", p.Err.String())
		p.Check(!p.Exists("/mnt/fil-one/piri-1/piri"), "creates nothing")
	})

	t.Run("leaves a missing directory on a volume that is not mounted", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Files.RemoveAll("/mnt/fil-one/piri-1")
		p.Stdin = strings.NewReader(secrets)
		status := p.provision()
		p.Check(status == 0, "succeeds")
		p.Check(p.Err.String() == "stat: cannot statx '/mnt/fil-one/piri-1': No such file or directory\n"+
			"  piri-1: /mnt/fil-one/piri-1/piri does not exist, so no permission to create a proof set\n", "says what stat and the markers say: %q", p.Err.String())
		p.Check(!p.Exists("/mnt/fil-one/piri-1"), "creates nothing")
	})

	t.Run("waits for OpenBao to unseal after its restart", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Stdin = strings.NewReader(secrets)
		p.sealedPolls = 3
		status := p.provision()
		p.Check(status == 0, "succeeds")
		p.Check(len(p.Clock.Slept) >= 3 && p.Clock.Slept[len(p.Clock.Slept)-1] == 2*time.Second, "polls every 2s")
	})

	t.Run("counts the checks that fail", func(t *testing.T) {
		t.Parallel()
		p := setup(t, appstest.DefaultEnv)
		p.Stdin = strings.NewReader(secrets)
		p.sealedPolls = 1000
		p.failing["wget"] = true
		p.failing["https://ingot.example.test/health"] = true
		status := p.provision()
		p.Check(status == 1, "exits 1")
		p.Check(p.Said("  FAIL  OpenBao restarts and unseals against central\n  FAIL  piri-0 answers /readyz\n  FAIL  piri-1 answers /readyz\n  ok    Ingot answers /health\n"), "says which")
		p.Check(p.Err.String() == "ERROR: 4 acceptance check(s) failed. The node is running but not finished;\n       docs/RUNBOOK.md has what each check means when it fails.\n", "counts them: %q", p.Err.String())
		p.Check(p.Run.Count("docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 filone-openbao bao status") == 31, "polls OpenBao 30 times after the restart")
		p.Check(!p.Exists("/etc/systemd/system/filone-reconcile.timer"), "installs no unit")
	})

	for _, tc := range []struct {
		name   string
		prep   func(p *prov)
		status int
		stderr string
	}{
		{"refuses a sealed OpenBao", func(p *prov) { p.Sealed = true }, 1,
			"ERROR: OpenBao is sealed; run provision-platform.sh first\n"},
		{"refuses a Piri without a DID", func(p *prov) { delete(p.Bao["piri-1"].Fields, "did") }, 1,
			"ERROR: no piri-1 DID in OpenBao; run keygen.sh\n"},
		{"refuses a node that has no hilt delegation", func(p *prov) { delete(p.Bao["ingot"].Fields, "hilt_proof") }, 1,
			"ERROR: OpenBao has no hilt-to-ingot delegation, so onboarding has not finished.\n" +
				"       onboarding-request.sh prints what Forge Central needs; store-hilt-proof.sh\n" +
				"       installs the delegation they send back.\n"},
		{"refuses a node.env without INGOT_DID", func(p *prov) {
			p.Write(appstest.NodeDir+"/node.env", strings.Replace(appstest.DefaultEnv, "INGOT_DID=did:web:ingot.example.test\n", "", 1))
		}, 1, "provision-apps.sh: line 57: INGOT_DID: unbound variable\n"},
		{"refuses an empty secret", func(p *prov) { p.Stdin = strings.NewReader("\n") }, 1,
			"ERROR: no value given for chain.love access token\n"},
		{"stops at the end of input", func(p *prov) { p.Stdin = strings.NewReader("") }, 1, ""},
		{"fails when the streamed deploy fails", func(p *prov) { p.deployCode = 3 }, 1,
			"ERROR: deploy-apps.sh failed\n"},
		{"fails as the deploy does", func(p *prov) {
			p.deployCode = 3
			p.Write("/mnt/fil-one/piri-0/piri/piri-config.toml", "proof_set = 1\n")
			p.Write("/mnt/fil-one/piri-1/piri/piri-config.toml", "proof_set = 2\n")
		}, 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := setup(t, appstest.DefaultEnv)
			p.Stdin = strings.NewReader(secrets)
			tc.prep(p)
			status := p.provision()
			p.Check(status == tc.status, "exits %d, got %d", tc.status, status)
			p.Check(p.Err.String() == tc.stderr, "says why: got %q", p.Err.String())
			p.Check(!p.Run.RanPrefix("curl"), "checks nothing")
		})
	}
}
