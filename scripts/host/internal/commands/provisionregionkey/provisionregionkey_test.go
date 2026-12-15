package provisionregionkey

import (
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

func TestProvision(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.KV["ingot"] = map[string]string{"did": "did:key:ingot"}
	f.Run(Main, baofake.RootToken+"\n", "ignored")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== provision region key (test/node) ===
  key: region-us-east-2 in the transit engine of this node's OpenBao

  Paste this node's root token from 1Password. It is not echoed here.

  transit key region-us-east-2 created
  ingot#regionkey_token written

=== region key provisioned ===
Next: deploy-platform.sh, which starts OpenBao's unix listener, then
deploy-apps.sh, which renders the token into Ingot's config.
`
	f.Check(f.Output.String() == want, "prints each step\n got %q\nwant %q", f.Output.String(), want)
	f.Check(f.Transit["transit/keys/region-us-east-2"] && f.Policies["ingot-regionkey"], "creates the key and its policy")
	f.Check(f.KV["ingot"]["regionkey_token"] == "minted-token-1" && f.KV["ingot"]["did"] == "did:key:ingot", "patches the token in beside Ingot's DID")
	f.Check(f.Exists(baofake.State+"/openbao-snapshot-pending"), "marks OpenBao written")
	f.Check(!f.Ran("systemctl start"), "starts no snapshot while the timer is disabled")
	f.Check(!f.ArgvHolds(baofake.RootToken) && !f.ArgvHolds("minted-token-1"), "puts no token in an argv")
	f.Check(f.Host.Env.Get("BAO_TOKEN") == "", "unsets BAO_TOKEN")
	f.Check(len(f.Locks.Waits) == 0, "takes no deploy lock")
}

func TestRerun(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Mounts["transit"] = true
	f.Transit["transit/keys/region-us-east-2"] = true
	f.Timers[node.SnapshotTimer] = true
	f.Run(Main, baofake.RootToken+"\n")
	f.Check(f.Status == 0, "succeeds")
	f.Check(f.Said("  transit engine already enabled\n  transit key region-us-east-2 already exists\n  ingot#regionkey_token written\n  OpenBao changed since its last snapshot; starting one\n"), "keeps the engine and the key, mints a token")
	f.Check(f.KV["ingot"]["regionkey_token"] == "minted-token-1", "puts the token at a new ingot path")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		setup       func(f *baofake.Node)
		dies        string
	}{
		{"sealed", baofake.RootToken + "\n", func(f *baofake.Node) { f.Bao().Sealed = true }, "OpenBao is sealed; run provision-platform.sh first"},
		{"no root token", "\n", nil, "no root token given"},
		{"key refused", baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Env.Run.On(systest.Fail(2, "Error\n"), "docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "write")
		}, "could not create transit/keys/region-us-east-2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := baofake.New(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			f.Check(f.KV["ingot"] == nil, "writes no token")
		})
	}
}
