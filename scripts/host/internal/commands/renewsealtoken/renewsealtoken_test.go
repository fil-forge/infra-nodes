package renewsealtoken

import (
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
)

func TestRenew(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.Output.String() == "seal token renewed at "+baofake.Central+", 259200s remaining\n", "says how long the token lasts: %q", f.Output.String())
	calls := f.Env.Run.Calls()
	f.Check(len(calls) == 1 && calls[0].Line() == `curl -sS --max-time 30 -w \n%{http_code} --header @- --request POST `+baofake.Central+"/v1/auth/token/renew-self",
		"makes one call to central: %v", f.Env.Run.Lines())
	f.Check(len(calls) == 1 && string(calls[0].Stdin) == "X-Vault-Token: "+baofake.SealToken+"\n", "sends the token on stdin")
	f.Check(!f.ArgvHolds(baofake.SealToken), "puts the token in no argv")
}

func TestLeaseDurations(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ body, want string }{
		{`{"auth":{"lease_duration":259200}}`, "259200"},
		{`{"auth":{"lease_duration":1.5}}`, "1.5"},
		{`{"auth":{"lease_duration":1e3}}`, "1e3"},
		{`{"auth":{"lease_duration":"3d"}}`, "unknown"},
		{`{"auth":{"lease_duration":null}}`, "unknown"},
		{`{"auth":{"lease_duration":true}}`, "unknown"},
		{`{"auth":{}}`, "unknown"},
		{`{"auth":null}`, "unknown"},
		{`[]`, "unknown"},
		{`not json`, "unknown"},
		{`{"auth":{"lease_duration":1}} trailing`, "unknown"},
		{``, "unknown"},
	} {
		if got := leaseDuration(c.body); got != c.want {
			t.Errorf("lease_duration of %q: got %q, want %q", c.body, got, c.want)
		}
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		setup  func(f *baofake.Node)
		status int
		dies   string
	}{
		{"no seal token", func(f *baofake.Node) { f.Files.Remove(node.SealTokenFile) }, 1, "no seal token at /etc/fil-one/seal-token"},
		{"no central address", func(f *baofake.Node) { f.Write(baofake.NodeDir+"/platform/config/openbao/bao.hcl", "ui = false\n") }, 1,
			"no address in the seal stanza of " + baofake.NodeDir + "/platform/config/openbao/bao.hcl"},
		{"revoked", func(f *baofake.Node) {
			f.Renew = baofake.Response{Status: "403", Body: `{"errors":["permission denied"]}`}
		}, 1,
			"central refused to renew the seal token (403). It has been revoked or has expired.\n       This node cannot unseal after its next restart until an operator mints a new token.\n"},
		{"server error", func(f *baofake.Node) { f.Renew = baofake.Response{Status: "500", Body: "{\"errors\":[]}\nline two"} }, 1,
			"renewing the seal token failed with HTTP 500: {\"errors\":[]}\nline two\n"},
		{"unreachable", func(f *baofake.Node) { f.Renew = baofake.Response{Code: 7} }, 7, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := baofake.New(t)
			c.setup(f)
			f.Run(Main, "")
			f.Check(f.Status == c.status, "exits %d (got %d)", c.status, f.Status)
			if c.dies != "" {
				f.Check(f.Died(c.dies), "dies with %q", c.dies)
			}
			f.Check(f.Out.String() == "", "reports no renewal")
		})
	}
}
