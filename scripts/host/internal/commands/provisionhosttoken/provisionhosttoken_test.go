package provisionhosttoken

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const pending = baofake.State + "/openbao-snapshot-pending"

func TestProvision(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Policies["filone-deploy"] = true
	f.Timers[node.SnapshotTimer] = true
	f.Run(Main, baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== provision host token (test/node) ===

  Paste this node's root token from 1Password. It is not echoed here.

  filone-host token stored in /etc/fil-one/bao-token
  previous host token revoked
  filone-deploy policy deleted
  OpenBao changed since its last snapshot; starting one

=== host token provisioned ===
`
	f.Check(f.Output.String() == want, "prints each step\n got %q\nwant %q", f.Output.String(), want)
	f.Check(f.Read(node.BaoTokenFile) == "minted-token-1\n" && f.Mode(node.BaoTokenFile) == 0o400, "stores the new token 0400")
	f.Check(!f.Bao().Tokens[baofake.HostToken], "revokes the old one")
	f.Check(f.Policies["filone-host"] && !f.Policies["filone-deploy"], "writes filone-host and deletes filone-deploy")
	f.Check(f.Locks.Taken(f.Files.Path(node.DefaultLockFile)), "holds the deploy lock")
	f.Check(f.Exists(pending), "marks OpenBao written")
	var renewedAs string
	for _, c := range f.Env.Run.Calls() {
		if strings.HasSuffix(c.Line(), "bao token renew") {
			renewedAs = (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN")
		}
		if strings.Contains(c.Line(), "token create") && (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN") != baofake.RootToken {
			t.Errorf("mints under the root token")
		}
	}
	f.Check(renewedAs == "minted-token-1", "renews under the new host token (%q)", renewedAs)
	f.Check(f.Index("systemctl start --no-block") > f.Index("docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao bao token renew"), "requests the snapshot after the renewal")
	f.Check(!f.ArgvHolds(baofake.RootToken) && !f.ArgvHolds("minted-token-1"), "puts no token in an argv")
	f.Check(f.Host.Env.Get("BAO_TOKEN") == "", "unsets BAO_TOKEN")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		args        []string
		setup       func(f *baofake.Node)
		dies        string
	}{
		{"sealed", baofake.RootToken + "\n", nil, func(f *baofake.Node) { f.Bao().Sealed = true }, "OpenBao is sealed; run provision-platform.sh first"},
		{"no root token", "\n", nil, nil, "no root token given"},
		{"unknown option", "", []string{"--root"}, nil, "unknown option: --root"},
		{"deploy in progress", baofake.RootToken + "\n", nil, func(f *baofake.Node) {
			f.Locks.Held = map[string]bool{f.Files.Path(node.DefaultLockFile): true}
		}, "another deploy has held /run/fil-one/deploy.lock for 3600s."},
		{"token refused", baofake.RootToken + "\n", nil, func(f *baofake.Node) {
			f.Env.Run.On(systest.Fail(2, "Error\n"), "docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "token", "create")
		}, "could not create the filone-host token"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := baofake.New(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin, c.args...)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			f.Check(f.Read(node.BaoTokenFile) == baofake.HostToken+"\n", "keeps the host token")
		})
	}
}

// A root token OpenBao refuses stops at the policy write, with bao's status,
// as errexit stopped the script.
func TestWrongRootToken(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "not-the-root\n")
	f.Check(f.Status == 2 && !f.Said("ERROR"), "exits with bao's status")
	f.Check(f.Said("* permission denied\n"), "passes OpenBao's refusal through")
	f.Check(f.Read(node.BaoTokenFile) == baofake.HostToken+"\n", "keeps the host token")
}

func TestNoAnswer(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "")
	f.Check(f.Status == 1 && f.Err.String() == "", "exits 1 at the end of input")
	f.Check(!f.Ran("docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN"), "runs nothing as a token")
}

func TestHelp(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "", "-h")
	f.Check(f.Status == 0 && f.Out.String() == usage, "prints the header")
	f.Check(strings.HasPrefix(usage, "Give this node a new host token: the OpenBao token every deploy, reconcile\n"), "the header is the script's")
}
