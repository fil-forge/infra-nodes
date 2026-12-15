package setupvpn

// Tests for setup-vpn: refusing missing and wrong inputs. The port of
// tests/setup-vpn.inputs.test.sh.

import "testing"

func TestInputs(t *testing.T) {
	t.Parallel()

	// --- Refuses missing and wrong inputs --------------------------------------

	for _, name := range []string{"VPN_SITE_PUBLIC_ADDRESS", "VPN_SITE_PRIVATE_ADDRESS",
		"VPN_TUNNEL1_OUTSIDE_ADDRESS", "VPN_TUNNEL2_OUTSIDE_ADDRESS", "VPN_TUNNEL1_INSIDE_LOCAL",
		"VPN_TUNNEL2_INSIDE_REMOTE", "VPN_BEHIND_NAT", "VPN_PSK_SOURCE"} {
		newCaseT(t, "missing "+name, func(c *tcase) {
			c.setInput(name)
			c.expectInputFailure("inputs", name)
		})
	}

	newCaseT(t, "missing tunnel 2's key file", func(c *tcase) {
		c.setInput("VPN_TUNNEL2_PSK_FILE")
		c.expectInputFailure("pre-shared keys", "VPN_TUNNEL2_PSK_FILE")
	})

	newCaseT(t, "unreadable key file", func(c *tcase) {
		c.setInput("VPN_TUNNEL1_PSK_FILE", c.keyPath("absent"))
		c.expectInputFailure("pre-shared keys", "cannot read "+c.keyPath("absent"))
	})

	newCaseT(t, "a key with a space in it", func(c *tcase) {
		c.e.Write("/keys/psk1", "test key with spaces\n")
		c.expectInputFailure("pre-shared keys", "tunnel 1's key holds whitespace")
		c.check("does not print the key", c.neverOutput("test key with spaces"))
	})

	newCaseT(t, "the same key on both tunnels", func(c *tcase) {
		c.e.Write("/keys/psk2", PSK1_VALUE+"\n")
		c.expectInputFailure("pre-shared keys", "the two tunnels have the same key")
	})

	newCaseT(t, "an outside address that is not an address", func(c *tcase) {
		c.setInput("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.300")
		c.expectInputFailure("inputs", "not an IPv4 address")
	})

	newCaseT(t, "an outside address with a leading zero", func(c *tcase) {
		// nft and strongSwan would read 010 as octal 8.
		c.setInput("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.010")
		c.expectInputFailure("inputs", "not an IPv4 address")
	})

	newCaseT(t, "an inside local address with a prefix other than /30", func(c *tcase) {
		c.setInput("VPN_TUNNEL1_INSIDE_LOCAL", "169.254.200.2/0")
		c.expectInputFailure("inputs", "VPN_TUNNEL1_INSIDE_LOCAL is '169.254.200.2/0', not an IPv4 address with the prefix /30")
	})

	newCaseT(t, "a VPC CIDR with host bits", func(c *tcase) {
		c.setInput("VPN_VPC_CIDR", "10.20.192.1/18")
		c.expectInputFailure("inputs", "host bits")
	})

	newCaseT(t, "a VPC CIDR other than central's", func(c *tcase) {
		c.setInput("VPN_VPC_CIDR", OTHER_VPC)
		c.expectInputFailure("inputs", "VPN_VPC_CIDR_OVERRIDE")
	})

	newCaseT(t, "the site address inside the VPC", func(c *tcase) {
		c.setInput("VPN_SITE_PRIVATE_ADDRESS", "10.20.192.7")
		c.expectInputFailure("inputs", "is inside VPN_VPC_CIDR")
	})

	newCaseT(t, "an inside remote outside its /30", func(c *tcase) {
		c.setInput("VPN_TUNNEL2_INSIDE_REMOTE", "169.254.200.9")
		c.expectInputFailure("inputs", "is not another address in VPN_TUNNEL2_INSIDE_LOCAL")
	})

	newCaseT(t, "both tunnels in one inside /30", func(c *tcase) {
		c.setInput("VPN_TUNNEL2_INSIDE_LOCAL", "169.254.200.1/30")
		c.setInput("VPN_TUNNEL2_INSIDE_REMOTE", "169.254.200.2")
		c.expectInputFailure("inputs", "VPN_TUNNEL1_INSIDE_LOCAL "+INSIDE1_LOCAL+" and VPN_TUNNEL2_INSIDE_LOCAL 169.254.200.1/30 overlap")
	})

	newCaseT(t, "VPN_BEHIND_NAT neither true nor false", func(c *tcase) {
		c.setInput("VPN_BEHIND_NAT", "maybe")
		c.expectInputFailure("inputs", "must be true or false")
	})

	newCaseT(t, "public address not on the host and not behind NAT", func(c *tcase) {
		c.s.eth0 = "203.0.113.5/24"
		c.expectInputFailure("public address", "is not on this host")
	})

	newCaseT(t, "something else routes the VPC", func(c *tcase) {
		c.s.routes = []string{VPC + " via 192.0.2.1 dev eth0"}
		c.expectInputFailure("routes", "something else routes "+VPC)
	})

	newCaseT(t, "something else routes part of the VPC", func(c *tcase) {
		c.s.routes = []string{"10.20.200.0/24 via 192.0.2.1 dev eth0"}
		c.expectInputFailure("routes", "something else routes "+VPC+": 10.20.200.0/24")
	})

	newCaseT(t, "an unreachable route of someone else's inside the VPC", func(c *tcase) {
		c.s.routes = []string{"unreachable 10.20.200.0/24 metric 100"}
		c.expectInputFailure("routes", "something else routes "+VPC+": unreachable 10.20.200.0/24 metric 100")
	})

	newCaseT(t, "a host network that holds a tunnel's inside /30", func(c *tcase) {
		// The /30 lies inside eth0's /24, whose own address lies outside the /30.
		c.setInput("VPN_TUNNEL1_INSIDE_LOCAL", "192.0.2.2/30")
		c.setInput("VPN_TUNNEL1_INSIDE_REMOTE", "192.0.2.1")
		c.expectInputFailure("host addresses", PUBLIC+"/24 on eth0 overlaps the tunnel inside network 192.0.2.2/30")
	})

	newCaseT(t, "a host address inside a tunnel's inside /30", func(c *tcase) {
		c.s.links["eth1"] = &stubLink{addrs: []string{"169.254.200.5/32"}, hasAddrs: true}
		c.expectInputFailure("host addresses", "169.254.200.5/32 on eth1 overlaps the tunnel inside network "+INSIDE2_LOCAL)
	})

	newCaseT(t, "no strongSwan", func(c *tcase) {
		c.s.noStrongswan = true
		c.expectInputFailure("strongswan", "libstrongswan-standard-plugins")
	})

	newCaseT(t, "UFW denies outgoing", func(c *tcase) {
		c.s.ufwStatus = "Status: active\nDefault: deny (incoming), deny (outgoing), deny (routed)\n"
		c.expectInputFailure("ufw", "outgoing")
	})

	newCaseT(t, "a Docker network that contains the VPC", func(c *tcase) {
		// Its base address lies outside the VPC, but the VPC lies inside it.
		c.s.docker["filone"] = "10.20.0.0/16 \n"
		c.expectInputFailure("docker networks", "uses 10.20.0.0/16, which overlaps "+VPC)
	})

	newCaseT(t, "a Docker network inside the VPC", func(c *tcase) {
		c.s.docker["filone"] = "10.20.200.0/24 \n"
		c.expectInputFailure("docker networks", "uses 10.20.200.0/24, which overlaps "+VPC)
	})

	newCaseT(t, "a Docker network that holds a tunnel's inside /30", func(c *tcase) {
		// Its base address lies outside the /30, but the /30 lies inside it.
		c.setInput("VPN_TUNNEL2_INSIDE_LOCAL", "172.18.5.2/30")
		c.setInput("VPN_TUNNEL2_INSIDE_REMOTE", "172.18.5.1")
		c.s.docker["filone"] = "172.18.0.0/16 \n"
		c.expectInputFailure("docker networks", "uses 172.18.0.0/16, which overlaps the tunnel inside network 172.18.5.2/30")
	})

	newCaseT(t, "a Docker network inside a tunnel's inside /30", func(c *tcase) {
		c.s.docker["filone"] = "169.254.200.0/31 \n"
		c.expectInputFailure("docker networks", "uses 169.254.200.0/31, which overlaps the tunnel inside network "+INSIDE1_LOCAL)
	})

	newCaseT(t, "an unlisted Docker network that holds a tunnel's inside /30", func(c *tcase) {
		// Its base address lies outside the /30, but the /30 lies inside it.
		c.s.docker["bridge"] = "169.254.192.0/18 \n"
		c.expectInputFailure("docker networks", "network 'bridge' uses 169.254.192.0/18, which overlaps the tunnel inside network "+INSIDE1_LOCAL)
	})

	newCaseT(t, "an unlisted Docker network inside a tunnel's inside /30", func(c *tcase) {
		c.s.docker["bridge"] = "fd00:1::/64 169.254.200.4/31 \n"
		c.expectInputFailure("docker networks", "network 'bridge' uses 169.254.200.4/31, which overlaps the tunnel inside network "+INSIDE2_LOCAL)
	})

	newCaseT(t, "no filone Docker network", func(c *tcase) {
		delete(c.s.docker, "filone")
		c.expectInputFailure("docker networks", "no Docker network 'filone'")
	})

	newCaseT(t, "not root", func(c *tcase) {
		c.s.uid = 1000
		c.run()
		c.check("exits non-zero", c.failed())
		c.check("changes nothing", c.changedNothing())
	})
}
