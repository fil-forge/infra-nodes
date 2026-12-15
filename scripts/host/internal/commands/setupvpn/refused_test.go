package setupvpn

// Tests for setup-vpn: changes UFW, nft or strongSwan refuse. The port of
// tests/setup-vpn.refused-changes.test.sh.

import (
	"regexp"
	"testing"
)

func TestRefusedChanges(t *testing.T) {
	t.Parallel()

	newCaseT(t, "UFW fails to delete an old address's rule", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.s.ufwDelFails = true
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says ufw refused the delete", c.said("ufw refused: delete allow proto udp from "+TUNNEL2))
		c.check("says why, in ufw's words", c.said("problem running iptables"))
		c.check("keeps the old address in vpn.conf for the next run", c.inFile("/etc/fil-one/vpn.conf", "VPN_TUNNEL2_OUTSIDE_ADDRESS="+TUNNEL2))
		c.check("leaves strongSwan's connections as they were", c.inFile(SWAN, "remote_addrs = "+TUNNEL2))
		c.check("leaves strongSwan's keys as they were", c.inFile(SECRETS, "id-2 = "+TUNNEL2))
		c.check("does not restart strongSwan", c.notCalled(`^systemctl restart`))
		c.check("never shows a key", c.keyNeverShown())
		c.s.ufwDelFails = false
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and removes the old address's IKE rule", c.called(`^ufw-change delete proto udp from `+TUNNEL2+` to any port 500,4500$`))
		c.check("and its ESP rule", c.called(`^ufw-change delete proto esp from `+TUNNEL2+` to any$`))
		c.check("then records the new address", c.inFile("/etc/fil-one/vpn.conf", "VPN_TUNNEL2_OUTSIDE_ADDRESS="+TUNNEL3))
		c.check("and renders it for strongSwan", c.inFile(SWAN, "remote_addrs = "+TUNNEL3))
		c.check("and restarts strongSwan", c.called(`^systemctl restart strongswan.service$`))
	})

	newCaseT(t, "nft refuses a changed ruleset", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL_MTU", "1400")
		c.s.nftRefuses = true
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says nft refused it", c.said("nft refused"))
		c.check("leaves no refused ruleset behind", !c.exists("/run/fil-one/vpn-nftables.conf"))
		c.check("keeps the last applied vpn.conf for the next boot", c.inFile("/etc/fil-one/vpn.conf", "VPN_TUNNEL_MTU=1446"))
		c.s.nftRefuses = false
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and loads the ruleset", c.called(`^nft -f `+regexp.QuoteMeta(NFT)+`$`))
		c.check("and records the new MTU", c.inFile("/etc/fil-one/vpn.conf", "VPN_TUNNEL_MTU=1400"))
	})

	newCaseT(t, "nft refuses the ruleset of a run with a new tunnel address", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.setInput("VPN_TUNNEL_MTU", "1400")
		c.s.nftRefuses = true
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("does not restart strongSwan", c.notCalled(`^systemctl restart`))
		c.s.nftRefuses = false
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and renders the new address", c.inFile(SWAN, "remote_addrs = "+TUNNEL3))
		c.check("and restarts strongSwan", c.called(`^systemctl restart strongswan.service$`))
	})

	newCaseT(t, "a second address change after a run that stopped", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.setInput("VPN_TUNNEL_MTU", "1400")
		c.s.nftRefuses = true
		c.run()
		c.check("the first change stops at nft", c.failed())
		c.check("after admitting its address", c.called(`^ufw-change allow proto udp from `+TUNNEL3+` to any port 500,4500$`))
		c.s.nftRefuses = false
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL4)
		c.reset()
		c.run()
		c.check("the corrected run succeeds", c.succeeded())
		c.check("removes the stopped run's IKE rule", c.called(`^ufw-change delete proto udp from `+TUNNEL3+` to any port 500,4500$`))
		c.check("and its ESP rule", c.called(`^ufw-change delete proto esp from `+TUNNEL3+` to any$`))
		current := regexp.MustCompile(` from (` + TUNNEL1 + `|` + TUNNEL4 + `) `)
		others := false
		for _, r := range c.s.ufwRules {
			others = others || !current.MatchString(r)
		}
		c.check("leaves rules for the current addresses alone", !others)
		c.check("keeps the current addresses' rules", c.notCalled(`^ufw-change delete .* from (`+TUNNEL1+`|`+TUNNEL4+`) `))
	})

	newCaseT(t, "strongSwan fails to restart after a change", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.s.restartFails = true
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says strongSwan did not start", c.said("strongswan.service did not start"))
		c.check("enables neither unit", c.notCalled(`^systemctl enable --now`))
		c.s.restartFails = false
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and restarts strongSwan, though no file changes", c.called(`^systemctl restart strongswan.service$`))
		c.reset()
		c.run()
		c.check("a third run succeeds", c.succeeded())
		c.check("and restarts nothing", c.notCalled(`^systemctl restart`))
	})
}
