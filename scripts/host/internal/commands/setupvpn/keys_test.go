package setupvpn

// Tests for setup-vpn: where the pre-shared keys come from. The port of
// tests/setup-vpn.keys.test.sh.

import "testing"

func TestKeys(t *testing.T) {
	t.Parallel()

	newCaseT(t, "keys from OpenBao", func(c *tcase) {
		c.setInput("VPN_PSK_SOURCE", "openbao")
		c.setInput("VPN_TUNNEL1_PSK_FILE")
		c.setInput("VPN_TUNNEL2_PSK_FILE")
		c.e.Write("/etc/fil-one/bao-token", "test-host-token\n")
		c.s.bao["vpn-tunnel1_psk"] = PSK1_VALUE
		c.s.bao["vpn-tunnel2_psk"] = PSK2_VALUE
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("reads tunnel 1's key from filone/vpn", c.called(`^docker exec .* bao kv get -mount=filone -field=tunnel1_psk vpn$`))
		c.check("writes tunnel 1's key, base64-encoded", c.inFile(SECRETS, "secret = 0s"+b64(PSK1_VALUE)))
		c.check("writes tunnel 2's key, base64-encoded", c.inFile(SECRETS, "secret = 0s"+b64(PSK2_VALUE)))
		c.check("never shows a key", c.keyNeverShown())
	})

	newCaseT(t, "a key missing from OpenBao", func(c *tcase) {
		c.setInput("VPN_PSK_SOURCE", "openbao")
		c.e.Write("/etc/fil-one/bao-token", "test-host-token\n")
		c.s.bao["vpn-tunnel1_psk"] = PSK1_VALUE
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("names the path", c.said("filone/vpn#tunnel2_psk"))
		c.check("changes nothing", c.notCalled(CHANGES))
		c.check("never shows a key", c.keyNeverShown())
	})

	newCaseT(t, "a re-run from the installed keys", func(c *tcase) {
		c.run()
		c.check("provisions", c.succeeded())
		c.setInput("VPN_PSK_SOURCE")
		c.setInput("VPN_TUNNEL1_PSK_FILE")
		c.setInput("VPN_TUNNEL2_PSK_FILE")
		if err := c.e.Files.RemoveAll(c.keyPath("")); err != nil {
			t.Fatal(err)
		}
		c.reset()
		before := c.rootFiles()
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("changes nothing", c.notCalled(CHANGES))
		c.check("leaves every file as it was", c.rootFiles() == before)
		c.check("never shows a key", c.keyNeverShown())
		c.setInput("VPN_TUNNEL_MTU", "1400")
		c.run()
		c.check("applies a change that is not a key", c.succeeded())
		c.check("keeps the keys", c.inFile(SECRETS, "secret = 0s"+b64(PSK2_VALUE)))
		c.check("sets the new MTU", c.linkMTU("filone-tun1") == "1400")

		c.sub("installed keys after a tunnel address change", func() {
			c.setInput("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
			c.reset()
			c.run()
			c.check("exits non-zero", c.failed())
			c.check("names the check 'pre-shared keys'", c.said("check 'pre-shared keys' failed"))
			c.check("says the key belongs to the old address", c.said(TUNNEL2))
			c.check("changes nothing", c.notCalled(CHANGES))
			c.check("never shows a key", c.keyNeverShown())
		})
	})

	newCaseT(t, "key files with no key source", func(c *tcase) {
		c.setInput("VPN_PSK_SOURCE")
		c.expectInputFailure("inputs", "VPN_PSK_SOURCE=files")
	})

	newCaseT(t, "health with pings off", func(c *tcase) {
		c.setInput("VPN_HEALTH_PING", "false")
		c.run()
		c.check("provisions", c.succeeded())
		c.s.saUp[2] = true
		c.run("health")
		c.check("moves the route on SA state alone", c.routeIs(2))
		c.check("sends no ping", c.notCalled(`^ping `))
	})
}
