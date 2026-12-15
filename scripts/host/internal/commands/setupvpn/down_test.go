package setupvpn

// Tests for setup-vpn: taking the tunnels down. The port of
// tests/setup-vpn.down.test.sh.

import (
	"testing"
	"time"
)

func TestDown(t *testing.T) {
	t.Parallel()

	newCaseT(t, "down, not root", func(c *tcase) {
		c.s.uid = 1000
		c.run("down")
		c.check("exits non-zero", c.failed())
		c.check("changes nothing", c.changedNothing())
	})

	newCaseT(t, "down", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.s.ufwRules = append(c.s.ufwRules, "proto tcp from 192.0.2.99 to any port 22")
		// A copy a run that stopped while writing left beside the keys.
		c.copyFile(SECRETS, SECRETS+".new")
		c.reset()
		c.run("down")
		c.check("succeeds", c.succeeded())
		c.check("takes the deploy lock", c.tookLock(deployLock, 3600*time.Second))
		c.check("takes the VPN lock", c.tookLock(vpnLock, 60*time.Second))
		c.check("disables the health timer", !c.s.enabled["filone-vpn-health.timer"])
		c.check("stops the health timer", !c.s.active["filone-vpn-health.timer"])
		c.check("disables the boot unit", !c.s.enabled["filone-vpn.service"])
		c.check("stops strongSwan", !c.s.active["strongswan.service"])
		c.check("disables strongSwan", !c.s.enabled["strongswan.service"])
		c.check("deletes the nftables table", c.called(`^nft delete table ip filone_vpn$`))
		_, tun1 := c.s.links["filone-tun1"]
		_, tun2 := c.s.links["filone-tun2"]
		_, site := c.s.links["filone-site"]
		c.check("removes tunnel 1's interface", !tun1)
		c.check("removes tunnel 2's interface", !tun2)
		c.check("removes the dummy interface", !site)
		c.check("removes the tunnel route", c.routesWithPrefix(VPC+" dev ") == 0)
		c.check("removes the fallback route", c.routesWithPrefix("unreachable ") == 0)
		c.check("removes tunnel 1's IKE rule", c.called(`^ufw-change delete proto udp from `+TUNNEL1+` to any port 500,4500$`))
		c.check("removes tunnel 2's ESP rule", c.called(`^ufw-change delete proto esp from `+TUNNEL2+` to any$`))
		kept := false
		for _, r := range c.s.ufwRules {
			kept = kept || r == "proto tcp from 192.0.2.99 to any port 22"
		}
		c.check("removes no other rule", kept)
		c.check("removes the connections", !c.exists(SWAN))
		c.check("removes the keys", !c.exists(SECRETS))
		c.check("removes the copy beside the keys", !c.exists(SECRETS+".new"))
		c.check("removes charon's file", !c.exists("/etc/strongswan.d/zz-filone-vpn.conf"))
		c.check("removes vpn.conf", !c.exists("/etc/fil-one/vpn.conf"))
		c.check("removes the ruleset", !c.exists(NFT))
		c.check("never shows a key", c.keyNeverShown())
		c.reset()
		c.run("down")
		c.check("a second down succeeds", c.succeeded())
		c.check("and changes nothing", c.notCalled(CHANGES+`|^nft delete|^ip (link|route) del|^rm `))
		c.run("status")
		c.check("status then fails", c.failed())
		c.check("and says there is no VPN", c.said("no /etc/fil-one/vpn.conf"))
	})

	newCaseT(t, "down after vpn.conf is gone", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		if err := c.e.Files.Remove("/etc/fil-one/vpn.conf"); err != nil {
			t.Fatal(err)
		}
		c.reset()
		c.run("down")
		c.check("succeeds", c.succeeded())
		c.check("finds the tunnel rules from UFW's comments", c.called(`^ufw-change delete proto udp from `+TUNNEL2+` to any port 500,4500$`))
		c.check("removes the fallback route", c.routesWithPrefix("unreachable ") == 0)
	})

	newCaseT(t, "down after a pending restart", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.s.restartFails = true
		c.run()
		c.check("a changed run fails", c.failed())
		c.s.restartFails = false
		c.run("down")
		c.check("down succeeds", c.succeeded())
		c.check("and removes the marker", !c.exists("/run/fil-one/vpn-restart-pending"))
	})
}
