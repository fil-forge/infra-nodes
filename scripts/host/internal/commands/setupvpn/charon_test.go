package setupvpn

// Tests for setup-vpn: behind NAT, and what charon loads. The port of
// tests/setup-vpn.charon.test.sh.

import "testing"

const algsWithoutGCM = "prf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n"

func TestCharon(t *testing.T) {
	t.Parallel()

	newCaseT(t, "behind NAT", func(c *tcase) {
		c.setInput("VPN_BEHIND_NAT", "true")
		c.s.eth0 = "10.0.5.20/24"
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("uses the NAT-traversal MTU", c.linkMTU("filone-tun1") == "1438")
		c.check("clamps the MSS to match", c.inFile("/run/fil-one/vpn-nftables.conf", "maxseg size set 1398"))
		c.check("leaves the local address to strongSwan", c.notInFile(SWAN, "local_addrs"))
		c.check("still identifies as the public address", c.inFile(SWAN, "id = "+PUBLIC))
	})

	newCaseT(t, "charon without the GCM plugin", func(c *tcase) {
		c.s.algs = algsWithoutGCM
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("names the missing package", c.said("libstrongswan-standard-plugins"))
	})

	newCaseT(t, "charon without the GCM plugin after a change", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
		good := c.s.algs
		c.s.algs = algsWithoutGCM
		c.reset()
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("restarted strongSwan", c.called(`^systemctl restart strongswan.service$`))
		c.check("keeps the restart marker", c.exists("/run/fil-one/vpn-restart-pending"))
		c.s.algs = good
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and restarts strongSwan, though no file changes", c.called(`^systemctl restart strongswan.service$`))
		c.check("and clears the marker", !c.exists("/run/fil-one/vpn-restart-pending"))
	})

	newCaseT(t, "charon loads only one tunnel", func(c *tcase) {
		c.s.conns = "tunnel2\n"
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says charon did not load both", c.said("did not load both tunnels"))
		c.check("keeps the restart marker", c.exists("/run/fil-one/vpn-restart-pending"))
		c.check("enables neither unit", c.notCalled(`^systemctl enable --now`))
		c.s.conns = "tunnel1\ntunnel2\n"
		c.reset()
		c.run()
		c.check("a re-run succeeds", c.succeeded())
		c.check("and restarts strongSwan", c.called(`^systemctl restart strongswan.service$`))
	})
}
