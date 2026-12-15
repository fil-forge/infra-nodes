package onboardingrequest

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/appstest"
)

func TestOnboardingRequest(t *testing.T) {
	t.Parallel()

	t.Run("prints one onboarding run per Piri, the delegations and the wallets", func(t *testing.T) {
		t.Parallel()
		n := appstest.New(t, appstest.DefaultEnv)
		n.Onboarded()
		delete(n.Bao["ingot"].Fields, "hilt_proof")
		status := n.Status(func() { Main(n.Host, nil) })
		n.Check(status == 0, "succeeds, status %d", status)
		n.Check(n.Err.String() == "", "prints nothing on stderr")
		out := n.Out.String()
		n.Check(strings.HasPrefix(out, "=== onboarding request (test/node) ===\n\nSend this to Forge Central."), "starts with the header")
		for _, s := range []string{"piri-0", "piri-1"} {
			n.Check(strings.Contains(out, "  make onboard-appliance STAGE=staging REGION=eu-central-3 \\\n"+
				"    PIRI_DID=did:web:"+s+".piri.example.test \\\n"+
				"    PIRI_URL=https://"+s+".piri.example.test \\\n"+
				"    PIRI_PROOF="+s+"-proof.txt \\\n"+
				"    ONBOARD_ARGS=\"--proof-out ingot-proof.txt\"\n\n"), "prints the make command for %s", s)
			n.Check(strings.Contains(out, "\n"+s+"-proof.txt:\nproof-"+s+"\n\n"), "prints %s's delegation", s)
			n.Check(strings.Contains(out, "\n  "+s+": 0xaddr-"+s+"\n"), "prints %s's wallet to fund", s)
		}
		n.Check(strings.Contains(out, "configured with:\n\n  did:web:ingot.example.test\n\n"), "prints the Ingot DID")
		n.Check(!strings.Contains(out, "OpenBao already holds a hilt delegation"), "says nothing of a stored hilt delegation")
		n.Check(strings.HasSuffix(out, "infra-central's docs/appliance-onboarding.md covers central's side of this.\n"), "ends with central's side")
		n.Check(strings.Index(out, "piri-0-proof.txt:") < strings.Index(out, "piri-1-proof.txt:"), "in the Piris' order")
	})

	t.Run("says a hilt delegation is already stored", func(t *testing.T) {
		t.Parallel()
		n := appstest.New(t, appstest.DefaultEnv)
		n.Onboarded()
		status := n.Status(func() { Main(n.Host, nil) })
		n.Check(status == 0, "succeeds")
		n.Check(n.Said("file with the same content. The node needs it stored once.\n\nOpenBao already holds a hilt delegation, which"),
			"after the paragraph on ingot-proof.txt")
		n.Check(n.Said("below.\n\ningot-proof.txt lands on your own machine"), "before the last paragraph")
	})

	t.Run("prints a blank wallet and goes on when the address cannot be read", func(t *testing.T) {
		t.Parallel()
		n := appstest.New(t, appstest.DefaultEnv)
		n.Onboarded()
		n.Bao["piri-1"].Fields["owner_wallet_address"] = ""
		status := n.Status(func() { Main(n.Host, nil) })
		n.Check(status == 0, "succeeds, as the echo around the failed substitution does")
		n.Check(n.Said("ERROR: OpenBao returned an empty value for filone/piri-1#owner_wallet_address\n  piri-1: \n"), "says so and leaves it blank")
	})

	for _, tc := range []struct {
		name   string
		prep   func(n *appstest.Node)
		stderr string
	}{
		{"refuses a sealed OpenBao", func(n *appstest.Node) { n.Sealed = true },
			"ERROR: OpenBao is sealed; run provision-platform.sh first\n"},
		{"refuses a Piri without a DID", func(n *appstest.Node) { delete(n.Bao["piri-1"].Fields, "did") },
			"ERROR: no piri-1 DID in OpenBao; run keygen.sh\n"},
		{"refuses a Piri without a delegation", func(n *appstest.Node) { delete(n.Bao["piri-0"].Fields, "sprue_proof") },
			"ERROR: no piri-0 delegation in OpenBao; run keygen.sh\n"},
		{"refuses a Piri without a wallet", func(n *appstest.Node) { delete(n.Bao["piri-0"].Fields, "owner_wallet_address") },
			"ERROR: no piri-0 owner wallet address in OpenBao; run keygen.sh\n"},
		{"refuses a Piri without a public URL", func(n *appstest.Node) {
			n.Write(appstest.NodeDir+"/node.env", strings.Replace(appstest.DefaultEnv, "PIRI_HOSTNAME_SUFFIX=piri.example.test\n", "", 1))
		},
			"ERROR: nodes/test/node/node.env has no PIRI_HOSTNAME_SUFFIX to name piri-0 by\n"},
		{"refuses an apps project without a Piri", func(n *appstest.Node) { n.Services = []string{"ingot"} },
			"ERROR: nodes/test/node/apps/compose.yml defines no Piri service\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := appstest.New(t, appstest.DefaultEnv)
			n.Onboarded()
			tc.prep(n)
			status := n.Status(func() { Main(n.Host, nil) })
			n.Check(status == 1, "exits 1, got %d", status)
			n.Check(n.Err.String() == tc.stderr, "says why: got %q", n.Err.String())
			n.Check(n.Out.String() == "", "prints no request")
		})
	}
}
