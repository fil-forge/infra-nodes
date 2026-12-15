package setupvpn

// Tests for setup-vpn: the locks and the strongSwan packages. The port of
// tests/setup-vpn.locks-and-packages.test.sh.

import "testing"

func TestLocksAndPackages(t *testing.T) {
	t.Parallel()

	// --- Locks ---------------------------------------------------------------

	newCaseT(t, "the deploy lock held by another deploy", func(c *tcase) {
		c.e.Locks.Held[c.e.Files.Path(deployLock)] = true
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says another deploy holds it", c.said("another deploy has held"))
		c.check("changes nothing", c.changedNothing())
	})

	newCaseT(t, "the VPN lock held by a health check that does not finish", func(c *tcase) {
		c.e.Locks.Held[c.e.Files.Path(vpnLock)] = true
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("vpn.lock"))
		c.check("changes nothing", c.changedNothing())
	})

	// --- Packages --------------------------------------------------------------

	newCaseT(t, "strongSwan not installed", func(c *tcase) {
		c.s.packages = []string{"nftables"}
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("installs the three strongSwan packages, without asking",
			c.called(`^DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends charon-systemd strongswan-swanctl libstrongswan-standard-plugins$`))
		c.check("refreshes the package lists first", c.called(`^DEBIAN_FRONTEND=noninteractive apt-get update -q$`))
		c.check("never shows a key", c.keyNeverShown())
		c.reset()
		c.run()
		c.check("a second run succeeds", c.succeeded())
		c.check("and installs nothing", c.notCalled(`apt-get`))
	})

	newCaseT(t, "apt-get fails", func(c *tcase) {
		c.s.packages = nil
		c.s.aptFails = true
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("says so", c.said("could not install"))
		c.check("changes nothing else", c.notCalled(`^(install -m|ip (link|addr|route) (add|set|replace)|nft -f|ufw-change|systemctl (restart|enable))`))
	})

	newCaseT(t, "a bad input with strongSwan not installed", func(c *tcase) {
		c.s.packages = nil
		c.setInput("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.300")
		c.expectInputFailure("inputs", "not an IPv4 address")
	})
}
