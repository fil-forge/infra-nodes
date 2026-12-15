package setupvpn

// Tests for setup-vpn: writes and renames that fail. The port of
// tests/setup-vpn.failed-writes.test.sh.

import "testing"

func TestFailedWrites(t *testing.T) {
	t.Parallel()

	newCaseT(t, "a failed write of vpn.conf", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL_MTU", "1400")
		c.fs.installFails = "/etc/fil-one/vpn.conf"
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not write /etc/fil-one/vpn.conf"))
		c.check("stops there", c.notCalled(`^systemctl enable`))
		c.check("does not say it provisioned", c.notPrinted("VPN provisioned"))
	})

	newCaseT(t, "a failed write of vpn.conf after a tunnel address changed", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.fs.installFails = "/etc/fil-one/vpn.conf"
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not write /etc/fil-one/vpn.conf"))
		c.check("leaves strongSwan's connections as they were", c.inFile(SWAN, "remote_addrs = "+TUNNEL2))
		c.check("leaves vpn.conf as it was", c.inFile("/etc/fil-one/vpn.conf", "VPN_TUNNEL2_OUTSIDE_ADDRESS="+TUNNEL2))
		c.check("leaves no new copy", !c.findSuffix(".new"))
		c.check("never shows a key", c.keyNeverShown())
	})

	newCaseT(t, "a failed rename", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.fs.mvFails = SWAN
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not move "+SWAN+".new into place"))
		c.check("leaves the keys as they were", c.inFile(SECRETS, "id-2 = "+TUNNEL2))
		c.check("leaves no new copy", !c.findSuffix(".new"))
		c.check("never shows a key", c.keyNeverShown())
		c.fs.mvFails = ""
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and renders the new address", c.inFile(SWAN, "remote_addrs = "+TUNNEL3))
	})

	newCaseT(t, "a failed rename after an earlier one", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.fs.mvFails = SECRETS
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not move "+SECRETS+".new into place"))
		c.check("puts back the connections it renamed", c.inFile(SWAN, "remote_addrs = "+TUNNEL2))
		c.check("leaves the keys as they were", c.inFile(SECRETS, "id-2 = "+TUNNEL2))
		c.check("leaves no new or old copy", !c.findSuffix(".new", ".old"))
		c.check("never shows a key", c.keyNeverShown())
		c.fs.mvFails = ""
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and renders the new keys", c.inFile(SECRETS, "id-2 = "+TUNNEL3))
	})

	newCaseT(t, "a failed rename on the first run", func(c *tcase) {
		c.fs.mvFails = "/etc/fil-one/vpn.conf"
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not move /etc/fil-one/vpn.conf.new into place"))
		c.check("removes the connections it created", !c.exists(SWAN))
		c.check("removes the keys it created", !c.exists(SECRETS))
		c.check("leaves no new or old copy", !c.findSuffix(".new", ".old"))
		c.fs.mvFails = ""
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
	})

	newCaseT(t, "a copy left by a run that stopped while writing", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.copyFile(SECRETS, SECRETS+".new")
		c.copyFile(SECRETS, SECRETS+".old")
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("removes the copy", !c.exists(SECRETS+".new"))
		c.check("says so", c.printed("removed "+SECRETS+".new"))
		c.check("removes the previous copy", !c.exists(SECRETS+".old"))
		c.check("says so", c.printed("removed "+SECRETS+".old"))
		c.check("never shows a key", c.keyNeverShown())
	})

	newCaseT(t, "a failed write of the keys file", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		c.fs.installFails = SECRETS
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not write "+SECRETS))
		c.check("leaves strongSwan's connections as they were", c.inFile(SWAN, "remote_addrs = "+TUNNEL2))
		c.check("leaves no new copy beside them", !c.exists(SWAN+".new"))
		c.check("does not restart strongSwan", c.notCalled(`^systemctl restart`))
		c.check("does not say it provisioned", c.notPrinted("VPN provisioned"))
		c.check("never shows a key", c.keyNeverShown())
		c.fs.installFails = ""
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and restarts strongSwan", c.called(`^systemctl restart strongswan.service$`))
	})
}
