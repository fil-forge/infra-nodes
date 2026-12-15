package setupvpn

// Tests for setup-vpn: changed inputs and drifted files. The port of
// tests/setup-vpn.changes.test.sh.

import (
	"os"
	"testing"
)

func TestChanges(t *testing.T) {
	t.Parallel()

	newCaseT(t, "a new tunnel address", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.reset()
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("removes the old address's IKE rule", c.called(`^ufw-change delete proto udp from `+TUNNEL2+` to any port 500,4500$`))
		c.check("removes the old address's ESP rule", c.called(`^ufw-change delete proto esp from `+TUNNEL2+` to any$`))
		c.check("admits the new address", c.called(`^ufw-change allow proto udp from `+TUNNEL3+` to any port 500,4500$`))
		c.check("keeps tunnel 1's rules", c.notCalled(`^ufw-change delete .* `+TUNNEL1+` `))
		c.check("renders the new address", c.inFile(SWAN, "remote_addrs = "+TUNNEL3))
		c.check("restarts strongSwan", c.called(`^systemctl restart strongswan.service$`))
		c.check("leaves the interfaces alone", c.notCalled(`^ip link (add|del)`))
	})

	newCaseT(t, "a new VPC CIDR", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_VPC_CIDR", OTHER_VPC)
		c.setInput("VPN_VPC_CIDR_OVERRIDE", "true")
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("routes the new CIDR into tunnel 1", c.hasRoute(OTHER_VPC+" dev filone-tun1 scope link src "+SITE))
		c.check("keeps a fallback for the new CIDR", c.hasRoute("unreachable "+OTHER_VPC+" metric 4294967295"))
		c.check("removes the old CIDR's tunnel route", c.routesWithPrefix(VPC+" dev ") == 0)
		c.check("removes the old CIDR's fallback", c.routesWithPrefix("unreachable "+VPC+" ") == 0)
		c.check("keeps the default route", c.notCalled(`^ip route del default`))
	})

	newCaseT(t, "a key file whose mode drifted", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		if err := os.Chmod(c.e.Files.Path(SECRETS), 0o644); err != nil {
			t.Fatal(err)
		}
		c.reset()
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("reinstalls the keys at 0600 beside their place", c.called(`^install -m 0600 /etc/swanctl/conf\.d/filone-vpn-secrets\.conf\.new$`))
		c.check("renames the keys into place", c.called(`^mv -f /etc/swanctl/conf\.d/filone-vpn-secrets\.conf\.new /etc/swanctl/conf\.d/filone-vpn-secrets\.conf$`))
		c.check("leaves the file root-only", c.mode(SECRETS) == 0o600 && c.ownedByRoot(SECRETS))
		c.check("does not restart strongSwan", c.notCalled(`^systemctl restart`))
		c.check("never shows a key", c.keyNeverShown())
	})

	newCaseT(t, "a connections file whose owner drifted", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.fs.owners[SWAN] = [2]int{1000, 0}
		c.reset()
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("reinstalls it as root's", c.mode(SWAN) == 0o600 && c.ownedByRoot(SWAN))
		c.check("does not restart strongSwan", c.notCalled(`^systemctl restart`))
	})
}
