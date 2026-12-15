package setupvpn

// Tests for setup-vpn: a first run, a second, and failover. The port of
// tests/setup-vpn.first-run.test.sh.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestFirstRun(t *testing.T) {
	t.Parallel()

	// --- A first run, then a second ----------------------------------------

	newCaseT(t, "first run", func(c *tcase) {
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("renders tunnel 1 to its outside address", c.inFile(SWAN, "remote_addrs = "+TUNNEL1))
		c.check("renders tunnel 2 to its outside address", c.inFile(SWAN, "remote_addrs = "+TUNNEL2))
		swan := c.e.Read(SWAN)
		c.check("renders exactly two connections", len(regexp.MustCompile(`(?m)^  tunnel[12] \{`).FindAllString(swan, -1)) == 2)
		c.check("binds tunnel 1 to if_id 1", c.inFile(SWAN, "if_id_out = 1"))
		c.check("binds tunnel 2 to if_id 2", c.inFile(SWAN, "if_id_out = 2"))
		c.check("pins the IKE proposal", c.inFile(SWAN, "proposals = aes256gcm16-prfsha384-ecp384-ecp521"))
		c.check("pins the ESP proposal", c.inFile(SWAN, "esp_proposals = aes256gcm16-ecp384-ecp521"))
		c.check("speaks IKEv2 only", strings.Count(swan, "version = 2") == 2)
		c.check("identifies as the public address", c.inFile(SWAN, "id = "+PUBLIC))
		c.check("pins the local address on the host", c.inFile(SWAN, "local_addrs = "+PUBLIC))
		c.check("keeps the keys out of the connections file", c.notInFile(SWAN, "secret"))
		c.check("writes tunnel 1's key, base64-encoded", c.inFile(SECRETS, "secret = 0s"+b64(PSK1_VALUE)))
		c.check("writes tunnel 2's key, base64-encoded", c.inFile(SECRETS, "secret = 0s"+b64(PSK2_VALUE)))
		c.check("writes the keys at 0600 beside their place", c.called(`^install -m 0600 `+regexp.QuoteMeta(SECRETS)+`\.new$`))
		c.check("renames the keys into place", c.called(`^mv -f `+regexp.QuoteMeta(SECRETS)+`\.new `+regexp.QuoteMeta(SECRETS)+`$`))
		c.check("writes vpn.conf at 0600 beside its place", c.called(`^install -m 0600 /etc/fil-one/vpn\.conf\.new$`))
		c.check("renames vpn.conf into place", c.called(`^mv -f /etc/fil-one/vpn\.conf\.new /etc/fil-one/vpn\.conf$`))
		c.check("leaves no new copy", !c.findSuffix(".new"))
		c.check("turns off charon's own routes", c.inFile("/etc/strongswan.d/zz-filone-vpn.conf", "install_routes = no"))
		c.check("creates tunnel 1's xfrm interface", c.called(`^ip link add filone-tun1 type xfrm dev eth0 if_id 1$`))
		c.check("creates tunnel 2's xfrm interface", c.called(`^ip link add filone-tun2 type xfrm dev eth0 if_id 2$`))
		c.check("sets the tunnel MTU", c.linkMTU("filone-tun1") == "1446")
		c.check("puts the inside address on tunnel 1", c.linkHasAddr("filone-tun1", INSIDE1_LOCAL))
		c.check("puts the /32 on the dummy interface", c.linkHasAddr("filone-site", SITE+"/32"))
		c.check("sets loose rp_filter on both tunnels",
			c.s.sysctl["net.ipv4.conf.filone-tun1.rp_filter"]+c.s.sysctl["net.ipv4.conf.filone-tun2.rp_filter"] == "22")
		c.check("routes the VPC into tunnel 1 from the /32", c.routeIs(1))
		tunRoutes := 0
		for _, r := range c.s.routes {
			if strings.Contains(r, "dev filone-tun") {
				tunRoutes++
			}
		}
		c.check("routes nothing else into a tunnel", tunRoutes == 1)
		c.check("keeps an unreachable fallback route", c.hasRoute("unreachable "+VPC+" metric 4294967295"))
		c.check("source-NATs VPC traffic to the /32", c.inFile(NFT, "ip daddr "+VPC+" ip saddr != "+SITE+" snat to "+SITE))
		c.check("NATs before Docker's masquerade", c.inFile(NFT, "priority srcnat - 10"))
		c.check("admits the filone network's containers", c.inFile(NFT, "elements = { "+CONTAINERS+" }"))
		c.check("clamps the MSS of SYNs into the tunnels",
			c.chainHas("forward", "oifname "+TUNNELS+" tcp flags syn / syn,rst tcp option maxseg size > 1406 tcp option maxseg size set 1406"))
		c.check("clamps the MSS of SYNs out of the tunnels",
			c.chainHas("forward", "iifname "+TUNNELS+" tcp flags syn / syn,rst tcp option maxseg size > 1406 tcp option maxseg size set 1406"))
		c.check("drops new connections from the tunnels to the host", c.chainHas("input", "iifname "+TUNNELS+" drop"))
		c.check("admits replies from the tunnels to the host", c.chainHas("input", "iifname "+TUNNELS+" ct state established,related accept"))
		c.check("loads the nftables table", c.called(`^nft -f `+regexp.QuoteMeta(NFT)+`$`))
		c.check("admits IKE from tunnel 1", c.called(`^ufw allow proto udp from `+TUNNEL1+` to any port 500,4500 comment`))
		c.check("admits ESP from tunnel 2", c.called(`^ufw allow proto esp from `+TUNNEL2+` to any comment`))
		c.check("adds exactly four UFW rules", countPrefix(c.calls(), "ufw-change allow") == 4)
		c.check("adds no UFW rule for any other address", c.ufwRulesOnlyForTunnels())
		c.check("starts strongSwan", c.called(`^systemctl restart strongswan.service$`))
		c.check("checks charon's algorithms", c.called(`^swanctl --list-algs$`))
		c.check("enables the boot unit", c.called(`^systemctl enable --now filone-vpn.service$`))
		c.check("enables the health timer", c.called(`^systemctl enable --now filone-vpn-health.timer$`))
		c.check("installs the units", c.e.Files.IsFile("/etc/systemd/system/filone-vpn-health.timer"))
		c.check("takes the deploy lock", c.tookLock(deployLock, 3600*time.Second))
		c.check("takes the VPN lock", c.tookLock(vpnLock, 60*time.Second))
		c.check("installs no package", c.notCalled(`apt-get`))
		c.check("checks both tunnels loaded", c.called(`^swanctl --list-conns$`))
		c.check("clears the restart marker", !c.exists("/run/fil-one/vpn-restart-pending"))
		c.check("never shows a key", c.keyNeverShown())
		c.check("leaves no temporary file", c.noTemporaryFile())

		c.check("puts tunnel 1's inside /30 on its interface", c.linkHasAddr("filone-tun1", INSIDE1_LOCAL))
		c.check("puts tunnel 2's inside /30 on its interface", c.linkHasAddr("filone-tun2", INSIDE2_LOCAL))

		c.sub("second run", func() {
			c.reset()
			before := c.rootFiles()
			c.run()
			c.check("succeeds", c.succeeded())
			c.check("changes nothing", c.notCalled(CHANGES))
			c.check("leaves every file as it was", c.rootFiles() == before)
			c.check("never shows a key", c.keyNeverShown())
		})

		c.sub("status", func() {
			c.s.saUp[1], c.s.saUp[2] = true, true
			c.s.ping["filone-tun1"], c.s.ping["filone-tun2"] = true, true
			c.run("status")
			c.check("succeeds", c.succeeded())
			c.check("says tunnel 1 carries the route", c.printed("established, inside address answers, carries the route"))
			c.check("pairs tunnel 1's inside addresses with its outside address",
				c.printed("tunnel 1  outside "+TUNNEL1+"  inside "+INSIDE1_LOCAL+" to "+INSIDE1_REMOTE))
			c.check("pairs tunnel 2's inside addresses with its outside address",
				c.printed("tunnel 2  outside "+TUNNEL2+"  inside "+INSIDE2_LOCAL+" to "+INSIDE2_REMOTE))
			c.check("never shows a key", c.keyNeverShown())
		})

		// --- Failover --------------------------------------------------------

		c.sub("health with both tunnels up", func() {
			c.reset()
			c.run("health")
			c.check("succeeds", c.succeeded())
			c.check("leaves the route alone", c.notCalled(`^ip route replace`))
			c.check("keeps tunnel 1", c.routeIs(1))
		})

		c.sub("health with the fallback route gone", func() {
			var kept []string
			for _, r := range c.s.routes {
				if !strings.HasPrefix(r, "unreachable ") {
					kept = append(kept, r)
				}
			}
			c.s.routes = kept
			c.run("health")
			c.check("succeeds", c.succeeded())
			c.check("restores the fallback route", c.fallbackPresent())
			c.check("says so", c.printed("fallback route"))
			c.check("keeps tunnel 1", c.routeIs(1))
		})

		c.sub("health with tunnel 1 down", func() {
			delete(c.s.saUp, 1)
			c.run("health")
			c.check("succeeds", c.succeeded())
			c.check("moves the route to tunnel 2", c.routeIs(2))
			c.check("says so", c.printed("moved the database route to tunnel 2"))
		})

		c.sub("health with tunnel 2 answering no pings", func() {
			c.s.saUp[1] = true
			delete(c.s.ping, "filone-tun2")
			c.run("health")
			c.check("succeeds", c.succeeded())
			c.check("moves the route back to tunnel 1", c.routeIs(1))
		})

		c.sub("health with both tunnels down", func() {
			delete(c.s.saUp, 1)
			delete(c.s.saUp, 2)
			c.reset()
			c.run("health")
			c.check("exits non-zero", c.failed())
			c.check("says both are down", c.said("both tunnels are down"))
			c.check("leaves the route where it was", c.routeIs(1))
			c.check("changes no route", c.notCalled(`^ip route replace`))
		})

		c.sub("status with both tunnels down", func() {
			c.run("status")
			c.check("exits non-zero", c.failed())
			c.check("says the route's tunnel is down", c.printed("the tunnel carrying the route is down"))
		})

		c.sub("health while a run holds the VPN lock", func() {
			c.s.saUp[2], c.s.ping["filone-tun2"] = true, true
			c.e.Locks.Held[c.e.Files.Path(vpnLock)] = true
			delete(c.s.saUp, 1)
			c.reset()
			c.run("health")
			c.check("succeeds", c.succeeded())
			c.check("waits for nothing", c.tookLock(vpnLock, 0))
			c.check("says it skipped", c.printed("skipping this check"))
			c.check("probes no tunnel", c.notCalled(`^(swanctl|ping) `))
			c.check("leaves the route in tunnel 1", c.routeIs(1))
			delete(c.e.Locks.Held, c.e.Files.Path(vpnLock))
		})

		reboot := func() {
			c.s.links = map[string]*stubLink{}
			c.s.nftLoaded = false
			c.s.routes = nil
			if err := c.e.Files.RemoveAll("/run"); err != nil {
				c.t.Fatal(err)
			}
		}

		c.sub("up after a reboot", func() {
			reboot()
			c.run("up")
			c.check("succeeds", c.succeeded())
			c.check("recreates tunnel 2's interface", c.called(`^ip link add filone-tun2 type xfrm dev eth0 if_id 2$`))
			c.check("reloads the nftables table", c.called(`^nft -f /run/fil-one/vpn-nftables\.conf$`))
			c.check("routes the VPC into tunnel 1", c.routeIs(1))
		})

		// The bash test ran this one without TMPDIR, as systemd does; the
		// port stages nothing in a temporary directory, so it is the same run.
		c.sub("up after a reboot, as systemd runs it", func() {
			reboot()
			c.run("up")
			c.check("succeeds", c.succeeded())
			c.check("reloads the nftables table", c.called(`^nft -f /run/fil-one/vpn-nftables\.conf$`))
			c.check("routes the VPC into tunnel 1", c.routeIs(1))
			c.check("writes the ruleset", c.e.Files.IsFile("/run/fil-one/vpn-nftables.conf"))
			names, _ := c.e.Files.ReadDir("/run/fil-one/secrets")
			c.check("leaves no temporary file", len(names) == 0)
		})
	})

	newCaseT(t, "another VPC CIDR, with the override", func(c *tcase) {
		c.setInput("VPN_VPC_CIDR", OTHER_VPC)
		c.setInput("VPN_VPC_CIDR_OVERRIDE", "true")
		c.run()
		c.check("succeeds", c.succeeded())
		c.check("routes that CIDR into tunnel 1", c.hasRoute(fmt.Sprintf("%s dev filone-tun1 scope link src %s", OTHER_VPC, SITE)))
	})
}

func countPrefix(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}
