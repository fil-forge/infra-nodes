package provisionplatform

import (
	"os"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/provisionbackups"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const self = "/usr/local/bin/filone-host"

const grafana = "GRAFANA_LOGS_URL=l\nGRAFANA_LOGS_USER=1\nGRAFANA_METRICS_URL=m\nGRAFANA_METRICS_USER=2\nGRAFANA_TRACES_URL=t\nGRAFANA_TRACES_USER=3\n"

// newNode is a node that has never been provisioned: no seal token, no host
// token, an OpenBao that is not initialised, no secrets.
func newNode(t *testing.T) *baofake.Node {
	t.Helper()
	f := withProvisionBackups(baofake.New(t))
	f.Files.Remove(node.SealTokenFile)
	f.Files.Remove(node.BaoTokenFile)
	f.Files.RemoveAll(baofake.RaftDir)
	f.Bao().Running = false
	f.Bao().Initialised = false
	f.Bao().Tokens = map[string]bool{}
	f.Unwrap = baofake.Response{Status: "200", Body: `{"auth":{"client_token":"claimed-seal-token"}}`}
	// What `bao operator init` prints is the store's root token.
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if strings.Contains(strings.Join(c.Argv, " "), "bao operator init -recovery-shares=1 -recovery-threshold=1") {
			ct := f.Bao()
			ct.Initialised = true
			ct.Tokens = map[string]bool{baofake.RootToken: true}
			return systest.OK("Recovery Key 1: cmVjb3Zlcnk=\n\nInitial Root Token: " + baofake.RootToken + "\n"), true
		}
		return sys.Result{}, false
	})
	// Central hands the backup key over once the seal token is claimed.
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if c.Argv[0] == "curl" && string(c.Stdin) == "X-Vault-Token: backup-wrapping-token\n" {
			return systest.OK(`{"data":{"access_key_id":"AKIDNEW","secret_access_key":"NEWSECRET","bucket":"backups-bucket","key_prefix":"us-east-2/","aws_region":"us-east-2"}}` + "\n200"), true
		}
		return sys.Result{}, false
	})
	return f
}

// provisioned is a node a first run left: every step done, its identities
// onboarded.
func provisioned(t *testing.T) *baofake.Node {
	t.Helper()
	f := withProvisionBackups(baofake.New(t))
	f.BackupTarget()
	for _, name := range []string{"piri-0", "piri-1", "ingot"} {
		f.KV[name] = map[string]string{"did": "did:key:" + name}
	}
	f.KV["ingot"]["hilt_proof"] = "proof"
	return f
}

func TestNewNode(t *testing.T) {
	t.Parallel()
	f := newNode(t)
	f.Run(Main, "seal-wrapping-token\n"+baofake.RootToken+"\nbackup-wrapping-token\n"+baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== provision platform (test/node) ===
[1/9] Claiming the seal token from https://central.example

  Central runs 'make mint-appliance-credentials' in infra-central and hands back an
  unseal-token wrapping token and, on a node that takes backups, a backup-key
  wrapping token, which step 4 asks for. Paste the unseal-token wrapping token
  here; it is not echoed. Exchanging it spends it, and what comes back is stored
  0400 root.

  stored in /etc/fil-one/seal-token
[2/9] Starting OpenBao

  Initialising OpenBao. The recovery key and the root token below are printed
  once and are not stored on this node. Put both in 1Password before continuing:
  losing the recovery key means the only way back into this OpenBao is to rebuild
  the node and re-onboard it.

Recovery Key 1: cmVjb3Zlcnk=

Initial Root Token: root-token-value

  Store a second copy of both at central as well: run
  'make store-appliance-root-credentials' in infra-central, which asks for them
  without echoing either.

[3/9] Creating the host token
  paste the root token printed above (not echoed):

  filone-host token stored in /etc/fil-one/bao-token

  Store the root token in 1Password and at central, and clear it from your
  shell history. Nothing on this node holds it.
[4/9] Storing the backup key
  Central runs 'make mint-appliance-credentials' in infra-central and hands back a
  wrapping token for the backup key. Paste it here; it is not echoed.
  Exchanging it spends it, and what comes back is stored in this node's OpenBao.

  backup-target#access_key_id,secret_access_key,bucket,key_prefix,aws_region written
  stored access key AKIDNEW for s3://backups-bucket/us-east-2/ in us-east-2
  filone-openbao-snapshot.timer enabled
[5/9] Creating the region key
  paste the root token again (not echoed):

  transit key region-us-east-2 created
  ingot#regionkey_token written
[6/9] Installing identity tooling
[7/9] Generating keys and passwords
[8/9] Operator-supplied secrets
  node.env names no Grafana endpoints, so no push token is needed
[9/9] Starting Postgres, Caddy

=== platform provisioned ===
Next: onboarding-request.sh, send what it prints to Forge Central, and
store-hilt-proof.sh with the delegation they return. Then provision-apps.sh.
`
	f.Check(f.Output.String() == want, "provisions every step\n got %q\nwant %q", f.Output.String(), want)
	f.Check(f.Read(node.SealTokenFile) == "claimed-seal-token\n" && f.Mode(node.SealTokenFile) == 0o400, "stores the seal token 0400")
	f.Check(f.Read(node.BaoTokenFile) == "minted-token-1\n" && f.Mode(node.BaoTokenFile) == 0o400, "stores the host token 0400")
	f.Check(f.KV[node.BackupPath]["access_key_id"] == "AKIDNEW", "stores the backup key")
	f.Check(f.KV["ingot"]["regionkey_token"] == "minted-token-2", "stores Ingot's region-key token")
	order := []string{self + " check-backup-target", self + " snapshot-openbao", self + " install-tools", self + " keygen", self + " deploy-platform"}
	for i := 1; i < len(order); i++ {
		f.Check(f.Index(order[i-1]) >= 0 && f.Index(order[i]) > f.Index(order[i-1]), "runs %s before %s", order[i-1], order[i])
	}
	f.Check(!f.ArgvHolds(baofake.RootToken) && !f.ArgvHolds("wrapping-token") && !f.ArgvHolds("NEWSECRET"), "puts no secret in an argv")
	for _, c := range f.Env.Run.Calls() {
		if c.Argv[0] == self && (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN") != "" {
			t.Errorf("runs %s with BAO_TOKEN set", c.Line())
		}
	}
	f.Check(f.Host.Env.Get("BAO_TOKEN") == "", "unsets BAO_TOKEN")
}

func TestRerun(t *testing.T) {
	t.Parallel()
	f := provisioned(t)
	f.Run(Main, baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	for _, s := range []string{
		"[1/9] Seal token already present\n[2/9] Starting OpenBao\n  already initialised\n[3/9] Host token already present\n[4/9] Storing the backup key\n  backup key already stored: access key AKIDEXAMPLE\n",
		"\nNext: deploy-apps.sh. This node holds hilt's delegation already, so it needs\nno onboarding.\n",
	} {
		f.Check(f.Said(s), "says %q", s)
	}
	f.Check(f.Read(node.BaoTokenFile) == baofake.HostToken+"\n", "keeps the host token")
	f.Check(!f.Ran("curl"), "asks central for nothing")
	f.Check(!f.RanBao(node.BaoContainer, "operator init"), "initialises nothing")
}

func TestNewIdentityNeedsOnboarding(t *testing.T) {
	t.Parallel()
	f := provisioned(t)
	delete(f.KV, "piri-1")
	f.Run(Main, baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds")
	f.Check(f.Said("Next: onboarding-request.sh, send what it prints to Forge Central, and\n"), "sends a node with a new identity to onboarding")
}

func TestTelemetry(t *testing.T) {
	t.Parallel()
	f := provisioned(t)
	f.NodeEnv(grafana)
	f.Run(Main, baofake.RootToken+"\ngrafana-token\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.KV["external"]["grafana_push_token"] == "grafana-token", "stores the push token")
	f.Check(f.Said("[9/9] Starting Postgres, Caddy and Alloy\n"), "starts Alloy too")
}

func TestHostCaddy(t *testing.T) {
	t.Parallel()
	f := provisioned(t)
	f.NodeEnv("FILONE_HOST_CADDY=true\n")
	f.Run(Main, baofake.RootToken+"\n")
	f.Check(f.Said("[9/9] Starting Postgres\n"), "starts Postgres alone")
}

func TestRestoredStore(t *testing.T) {
	t.Parallel()
	f := provisioned(t)
	f.Files.Remove(node.BaoTokenFile)
	f.Run(Main, baofake.RootToken+"\n"+baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.Said("[3/9] Creating the host token\n  paste the root token from 1Password (not echoed):\n\n  filone-host token stored in /etc/fil-one/bao-token\n[4/9]"), "asks for the root token from 1Password")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		setup       func(f *baofake.Node)
		status      int
		dies        string
	}{
		{"no root token for the host token", "seal-wrapping-token\n\n", nil, 1, "no root token given"},
		{"no root token for the region key", "seal-wrapping-token\n" + baofake.RootToken + "\nbackup-wrapping-token\n\n", nil, 1, "no root token given"},
		{"no wrapping token", "\n", nil, 1, "no wrapping token given"},
		{"sealed", "seal-wrapping-token\n", func(f *baofake.Node) { f.Bao().Sealed = true }, 1,
			"OpenBao is sealed. The transit key named in platform/config/openbao/bao.hcl\n       has to exist on the central OpenBao, and this node's token has to be allowed to\n       encrypt and decrypt with it. 'docker logs filone-openbao' says which of the two failed."},
		{"init fails", "seal-wrapping-token\n", func(f *baofake.Node) {
			f.Env.Run.On(systest.Fail(2, "Error initializing\n"), "docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", node.BaoContainer, "bao", "operator", "init")
		}, 2, ""},
		{"backup check fails", "seal-wrapping-token\n" + baofake.RootToken + "\nbackup-wrapping-token\n" + baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Children["check-backup-target"] = 1
		}, 1, ""},
		{"keygen fails", "seal-wrapping-token\n" + baofake.RootToken + "\nbackup-wrapping-token\n" + baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Children["keygen"] = 3
		}, 3, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newNode(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin)
			f.Check(f.Status == c.status, "exits %d (got %d)", c.status, f.Status)
			if c.dies != "" {
				f.Check(f.Died(c.dies), "dies with %q", c.dies)
			}
			f.Check(!f.Ran(self+" deploy-platform"), "deploys nothing")
		})
	}
}

// lib.test.sh: provision-platform.sh leaves the apps' inputs and secrets to
// provision-apps.sh.
func TestLeavesTheAppsToProvisionApps(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("provisionplatform.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"require_apps_inputs", "RequireAppsInputs", "piri_s3_", "PIRI_S3_", "chain_rpc_token"} {
		if strings.Contains(string(src), s) {
			t.Errorf("provision-platform.sh: leaves the apps' inputs and secrets to provision-apps.sh (it names %s)", s)
		}
	}
}

// withProvisionBackups runs the provision-backups child in-process on the
// same fakes, reading the operator's answers from the input it was handed, so
// a test drives both commands through one stdin.
func withProvisionBackups(f *baofake.Node) *baofake.Node {
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if len(c.Argv) != 2 || c.Argv[0] != self || c.Argv[1] != provisionbackups.Name {
			return sys.Result{}, false
		}
		child := *f.Env.Host
		child.Env = sys.NewEnv(c.Env...)
		child.Stdin = c.Input
		return sys.Result{Code: sys.Main(func() { provisionbackups.Main(&child, nil) })}, true
	})
	return f
}
