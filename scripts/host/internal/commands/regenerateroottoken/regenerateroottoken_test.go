package regenerateroottoken

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const pending = baofake.State + "/openbao-snapshot-pending"

var genPrefix = []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "operator", "generate-root"}

func gen(args ...string) []string { return append(append([]string(nil), genPrefix...), args...) }

func cancelled(f *baofake.Node) bool { return f.Ran(strings.Join(gen("-cancel"), " ")) }

func TestRegenerate(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Timers[node.SnapshotTimer] = true
	f.Run(Main, "recovery-key-value\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== regenerate root token (test/node) ===

  Paste this node's recovery key. It is not echoed here.


  New root token, shown once:

new-root-token

  Store it in 1Password, replacing the lost one, and at central with the
  unchanged recovery key: 'make store-appliance-root-credentials' in
  infra-central. Then clear this terminal's scrollback.

  OpenBao changed since its last snapshot; starting one
`
	f.Check(f.Output.String() == want, "prints the new root token once\n got %q\nwant %q", f.Output.String(), want)
	f.Check(!cancelled(f), "cancels nothing")
	f.Check(f.Exists(pending), "marks OpenBao written")
	f.Check(f.Ran("systemctl start --no-block filone-openbao-snapshot.service"), "requests a snapshot")
	f.Check(!f.ArgvHolds("recovery-key-value") && !f.ArgvHolds(baofake.HostToken), "puts the key and the token in no argv")
	var keyed bool
	for _, c := range f.Env.Run.Calls() {
		if systest.HasPrefix(c.Argv, gen("-nonce=nonce-value", "-format=json", "-")...) {
			keyed = string(c.Stdin) == "recovery-key-value" && (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN") == baofake.HostToken
		}
	}
	f.Check(keyed, "gives OpenBao the key on stdin, under the host token")
	f.Check(f.Ran(strings.Join(gen("-init", "-otp=otp-value", "-format=json"), " ")), "starts the attempt with its own OTP")
	f.Check(f.Ran(strings.Join(gen("-decode=-", "-otp=otp-value"), " ")), "decodes with the same OTP")
}

func TestArguments(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "", "now")
	f.Check(f.Died("unknown option: now"), "refuses an unknown option")
	f.Run(Main, "", "--help")
	f.Check(f.Status == 0 && f.Out.String() == usage, "--help prints the header")
	f.Check(strings.HasPrefix(usage, "Generate a new root token for this node's OpenBao from its recovery key, when\n"), "the header is the script's")
}

func TestRefusedBeforeAnAttempt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(f *baofake.Node)
		dies  string
	}{
		{"sealed", func(f *baofake.Node) { f.Bao().Sealed = true }, "OpenBao is sealed; root generation needs it unsealed"},
		{"no host token", func(f *baofake.Node) { f.Files.Remove(node.BaoTokenFile) }, "no host token at /etc/fil-one/bao-token"},
		{"status refused", func(f *baofake.Node) { f.Env.Run.On(systest.Fail(2, "Error: permission denied\n"), gen("-status")...) },
			"could not read the root generation status. A host\n     token minted before its policy allowed root generation is refused; only\n     provision-host-token.sh, which takes a root token, grants it."},
		{"attempt in progress", func(f *baofake.Node) { f.GenStarted = true },
			"a root generation attempt is already in\n     progress, and this script did not start it. Do not give it the recovery key.\n     Find out who started it before cancelling it with\n     'bao operator generate-root -cancel'."},
		{"status not JSON", func(f *baofake.Node) { f.Env.Run.On(systest.OK("not json\n"), gen("-status")...) },
			"a root generation attempt is already in"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := baofake.New(t)
			c.setup(f)
			f.Run(Main, "recovery-key-value\n")
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			f.Check(!f.Ran(strings.Join(gen("-init"), " ")), "starts no attempt")
			f.Check(!cancelled(f), "cancels nothing it did not start")
			f.Check(!f.Exists(pending), "marks nothing written")
		})
	}
}

func TestCancelledUnlessComplete(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		setup       func(f *baofake.Node)
		status      int
		dies        string
	}{
		{"wrong key", "another-key\n", nil, 2, ""},
		{"no key", "\n", nil, 1, "no recovery key given"},
		{"end of input", "", nil, 1, ""},
		{"no attempt started", "recovery-key-value\n", func(f *baofake.Node) { f.Env.Run.On(systest.OK(""), gen("-init")...) }, 1, "OpenBao started no attempt"},
		{"init failed", "recovery-key-value\n", func(f *baofake.Node) { f.Env.Run.On(systest.Fail(2, "Error\n"), gen("-init")...) }, 2, ""},
		{"no encoded token", "recovery-key-value\n", func(f *baofake.Node) {
			f.Env.Run.On(systest.OK(`{"complete": false, "encoded_token": ""}`+"\n"), gen("-nonce=nonce-value")...)
		}, 1, "OpenBao returned no token; check that the key is this node's recovery key"},
		{"OTP failed", "recovery-key-value\n", func(f *baofake.Node) { f.Env.Run.On(systest.Fail(3, "Error\n"), gen("-generate-otp")...) }, 3, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := baofake.New(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin)
			f.Check(f.Status == c.status, "exits %d (got %d)", c.status, f.Status)
			if c.dies != "" {
				f.Check(f.Died(c.dies), "dies with %q", c.dies)
			}
			f.Check(cancelled(f) == (c.name != "OTP failed"), "cancels its attempt")
			f.Check(!f.GenStarted, "leaves no attempt in progress")
			f.Check(!f.Exists(pending), "marks nothing written")
			f.Check(!f.Said("New root token"), "prints no root token")
		})
	}
}

func TestDecodeFails(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Env.Run.On(systest.Fail(2, "Error decoding\n"), gen("-decode=-")...)
	f.Run(Main, "recovery-key-value\n")
	f.Check(f.Status == 2, "exits with bao's status")
	f.Check(!cancelled(f), "does not cancel a completed attempt")
	f.Check(f.Exists(pending), "marks OpenBao written")
}

func TestJQ(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	for _, c := range []struct {
		in, field string
		orEmpty   bool
		out       string
		code      int
	}{
		{`{"started": false}`, "started", false, "false", 0},
		{`{"started": "false"}`, "started", false, "false", 0},
		{`{}`, "started", false, "null", 0},
		{``, "started", false, "", 0},
		{`null`, "started", false, "null", 0},
		{`{"a":1} {"started": true}`, "started", false, "null\ntrue", 0},
		{`[1]`, "started", false, "", 5},
		{`nope`, "started", false, "", 2},
		{`{"encoded_token": null}`, "encoded_token", true, "", 0},
		{`{"encoded_token": "x"}`, "encoded_token", true, "x", 0},
		{`{"n": 1.50}`, "n", false, "1.50", 0},
	} {
		out, code := jqRaw(e.Host, c.in, c.field, c.orEmpty)
		if out != c.out || code != c.code {
			t.Errorf("jq .%s on %q: got %q %d, want %q %d", c.field, c.in, out, code, c.out, c.code)
		}
	}
}
