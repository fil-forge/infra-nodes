"""setup-vpn: a first run, a second, and failover. Ported from setup-vpn.first-run.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    CHANGES,
    CONTAINERS,
    INSIDE1_LOCAL,
    INSIDE1_REMOTE,
    INSIDE2_LOCAL,
    INSIDE2_REMOTE,
    NFT,
    OTHER_VPC,
    PSK1_VALUE,
    PSK2_VALUE,
    PUBLIC,
    SECRETS,
    SITE,
    SWAN,
    TUNNEL1,
    TUNNEL2,
    TUNNELS,
    VPC,
    Case,
    b64,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_first_run_then_second_then_failover(case: Case):
    # --- first run
    case.run()
    assert case.succeeded(), "succeeds"
    swan = case.read(SWAN)
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL1}"), (
        "renders tunnel 1 to its outside address"
    )
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL2}"), (
        "renders tunnel 2 to its outside address"
    )
    assert sum(line in ("  tunnel1 {", "  tunnel2 {") for line in swan.split("\n")) == 2, (
        "renders exactly two connections"
    )
    assert "if_id_out = 1" in swan, "binds tunnel 1 to if_id 1"
    assert "if_id_out = 2" in swan, "binds tunnel 2 to if_id 2"
    assert "proposals = aes256gcm16-prfsha384-ecp384-ecp521" in swan, "pins the IKE proposal"
    assert "esp_proposals = aes256gcm16-ecp384-ecp521" in swan, "pins the ESP proposal"
    assert swan.count("version = 2") == 2, "speaks IKEv2 only"
    assert f"id = {PUBLIC}" in swan, "identifies as the public address"
    assert f"local_addrs = {PUBLIC}" in swan, "pins the local address on the host"
    assert "secret" not in swan, "keeps the keys out of the connections file"
    assert case.in_file(SECRETS, f"secret = 0s{b64(PSK1_VALUE)}"), (
        "writes tunnel 1's key, base64-encoded"
    )
    assert case.in_file(SECRETS, f"secret = 0s{b64(PSK2_VALUE)}"), (
        "writes tunnel 2's key, base64-encoded"
    )
    assert case.called(rf"^install -m 0600 {SECRETS}\.new$"), (
        "writes the keys at 0600 beside their place"
    )
    assert case.called(rf"^mv -f {SECRETS}\.new {SECRETS}$"), "renames the keys into place"
    assert case.called(r"^install -m 0600 /etc/fil-one/vpn\.conf\.new$"), (
        "writes vpn.conf at 0600 beside its place"
    )
    assert case.called(r"^mv -f /etc/fil-one/vpn\.conf\.new /etc/fil-one/vpn\.conf$"), (
        "renames vpn.conf into place"
    )
    assert not case.find(".new"), "leaves no new copy"
    assert case.in_file("/etc/strongswan.d/zz-filone-vpn.conf", "install_routes = no"), (
        "turns off charon's own routes"
    )
    assert case.called(r"^ip link add filone-tun1 type xfrm dev eth0 if_id 1$"), (
        "creates tunnel 1's xfrm interface"
    )
    assert case.called(r"^ip link add filone-tun2 type xfrm dev eth0 if_id 2$"), (
        "creates tunnel 2's xfrm interface"
    )
    links = case.runner.links
    assert links["filone-tun1"].mtu == "1446", "sets the tunnel MTU"
    assert INSIDE1_LOCAL in links["filone-tun1"].addrs, "puts the inside address on tunnel 1"
    assert f"{SITE}/32" in links["filone-site"].addrs, "puts the /32 on the dummy interface"
    sysctl = case.runner.sysctl
    assert (
        sysctl["net.ipv4.conf.filone-tun1.rp_filter"]
        + sysctl["net.ipv4.conf.filone-tun2.rp_filter"]
        == "22"
    ), "sets loose rp_filter on both tunnels"
    assert case.route_is(1), "routes the VPC into tunnel 1 from the /32"
    assert sum("dev filone-tun" in r for r in case.runner.routes) == 1, (
        "routes nothing else into a tunnel"
    )
    assert case.fallback_present(), "keeps an unreachable fallback route"
    assert case.in_file(NFT, f"ip daddr {VPC} ip saddr != {SITE} snat to {SITE}"), (
        "source-NATs VPC traffic to the /32"
    )
    assert case.in_file(NFT, "priority srcnat - 10"), "NATs before Docker's masquerade"
    assert case.in_file(NFT, f"elements = {{ {CONTAINERS} }}"), (
        "admits the filone network's containers"
    )
    clamp = "tcp flags syn / syn,rst tcp option maxseg size > 1406 tcp option maxseg size set 1406"
    assert case.chain_has("forward", f"oifname {TUNNELS} {clamp}"), (
        "clamps the MSS of SYNs into the tunnels"
    )
    assert case.chain_has("forward", f"iifname {TUNNELS} {clamp}"), (
        "clamps the MSS of SYNs out of the tunnels"
    )
    assert case.chain_has("input", f"iifname {TUNNELS} drop"), (
        "drops new connections from the tunnels to the host"
    )
    assert case.chain_has("input", f"iifname {TUNNELS} ct state established,related accept"), (
        "admits replies from the tunnels to the host"
    )
    assert case.called(f"^nft -f {NFT}$"), "loads the nftables table"
    assert case.called(f"^ufw allow proto udp from {TUNNEL1} to any port 500,4500 comment"), (
        "admits IKE from tunnel 1"
    )
    assert case.called(f"^ufw allow proto esp from {TUNNEL2} to any comment"), (
        "admits ESP from tunnel 2"
    )
    assert sum(line.startswith("ufw-change allow") for line in case.log) == 4, (
        "adds exactly four UFW rules"
    )
    assert case.ufw_rules_only_for_tunnels(), "adds no UFW rule for any other address"
    assert case.called(r"^systemctl restart strongswan\.service$"), "starts strongSwan"
    assert case.called(r"^swanctl --list-algs$"), "checks charon's algorithms"
    assert case.called(r"^systemctl enable --now filone-vpn\.service$"), "enables the boot unit"
    assert case.called(r"^systemctl enable --now filone-vpn-health\.timer$"), (
        "enables the health timer"
    )
    assert case.files.is_file("/etc/systemd/system/filone-vpn-health.timer"), "installs the units"
    assert case.called(r"^lock /run/fil-one/deploy\.lock 3600$"), "takes the deploy lock"
    assert case.called(r"^lock /run/fil-one/vpn\.lock 60$"), "takes the VPN lock"
    assert case.not_called("apt-get"), "installs no package"
    assert case.called(r"^swanctl --list-conns$"), "checks both tunnels loaded"
    assert not case.files.exists("/run/fil-one/vpn-restart-pending"), "clears the restart marker"
    assert case.key_never_shown(), "never shows a key"
    assert case.tmp_empty(), "leaves no temporary file"
    assert INSIDE1_LOCAL in links["filone-tun1"].addrs, (
        "puts tunnel 1's inside /30 on its interface"
    )
    assert INSIDE2_LOCAL in links["filone-tun2"].addrs, (
        "puts tunnel 2's inside /30 on its interface"
    )

    # --- second run
    case.clear_calls()
    before = case.root_files()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.not_called(CHANGES), "changes nothing"
    assert case.root_files() == before, "leaves every file as it was"
    assert case.key_never_shown(), "never shows a key"

    # --- status
    case.runner.sa_up |= {"1", "2"}
    case.runner.pings |= {"filone-tun1", "filone-tun2"}
    case.run("status")
    assert case.succeeded(), "succeeds"
    assert case.printed("established, inside address answers, carries the route"), (
        "says tunnel 1 carries the route"
    )
    assert case.printed(
        f"tunnel 1  outside {TUNNEL1}  inside {INSIDE1_LOCAL} to {INSIDE1_REMOTE}"
    ), "pairs tunnel 1's inside addresses with its outside address"
    assert case.printed(
        f"tunnel 2  outside {TUNNEL2}  inside {INSIDE2_LOCAL} to {INSIDE2_REMOTE}"
    ), "pairs tunnel 2's inside addresses with its outside address"
    assert case.key_never_shown(), "never shows a key"

    # --- Failover: health with both tunnels up
    case.clear_calls()
    case.run("health")
    assert case.succeeded(), "succeeds"
    assert case.not_called("^ip route replace"), "leaves the route alone"
    assert case.route_is(1), "keeps tunnel 1"

    # health with the fallback route gone
    case.runner.routes = [r for r in case.runner.routes if not r.startswith("unreachable ")]
    case.run("health")
    assert case.succeeded(), "succeeds"
    assert case.fallback_present(), "restores the fallback route"
    assert case.printed("fallback route"), "says so"
    assert case.route_is(1), "keeps tunnel 1"

    # health with tunnel 1 down
    case.runner.sa_up.discard("1")
    case.run("health")
    assert case.succeeded(), "succeeds"
    assert case.route_is(2), "moves the route to tunnel 2"
    assert case.printed("moved the database route to tunnel 2"), "says so"

    # health with tunnel 2 answering no pings
    case.runner.sa_up.add("1")
    case.runner.pings.discard("filone-tun2")
    case.run("health")
    assert case.succeeded(), "succeeds"
    assert case.route_is(1), "moves the route back to tunnel 1"

    # health with both tunnels down
    case.runner.sa_up.clear()
    case.clear_calls()
    case.run("health")
    assert case.failed(), "exits non-zero"
    assert case.said("both tunnels are down"), "says both are down"
    assert case.route_is(1), "leaves the route where it was"
    assert case.not_called("^ip route replace"), "changes no route"

    # status with both tunnels down
    case.run("status")
    assert case.failed(), "exits non-zero"
    assert case.printed("the tunnel carrying the route is down"), "says the route's tunnel is down"

    # health while a run holds the VPN lock
    case.runner.sa_up.add("2")
    case.runner.pings.add("filone-tun2")
    case.hold_lock("/run/fil-one/vpn.lock")
    case.clear_calls()
    case.run("health")
    assert case.succeeded(), "succeeds"
    assert case.called(r"^lock /run/fil-one/vpn\.lock 0$"), "waits for nothing"
    assert case.printed("skipping this check"), "says it skipped"
    assert case.not_called("^(swanctl|ping) "), "probes no tunnel"
    assert case.route_is(1), "leaves the route in tunnel 1"
    assert case.clock.slept == [], "waits for nothing"
    case.release_held()

    # up after a reboot
    reboot(case)
    case.run("up")
    assert case.succeeded(), "succeeds"
    assert case.called(r"^ip link add filone-tun2 type xfrm dev eth0 if_id 2$"), (
        "recreates tunnel 2's interface"
    )
    assert case.called(r"^nft -f /run/fil-one/vpn-nftables\.conf$"), "reloads the nftables table"
    assert case.route_is(1), "routes the VPC into tunnel 1"

    # up after a reboot, as systemd runs it. The bash test ran the case
    # before with TMPDIR set and this one without; this port stages nothing
    # in a temporary directory either way.
    reboot(case)
    case.run("up")
    assert case.succeeded(), "succeeds"
    assert case.called(r"^nft -f /run/fil-one/vpn-nftables\.conf$"), "reloads the nftables table"
    assert case.route_is(1), "routes the VPC into tunnel 1"
    assert case.files.is_file("/run/fil-one/vpn-nftables.conf"), "writes the ruleset"
    assert case.files.listdir("/run/fil-one/secrets") == [], "leaves no temporary file"


def reboot(case: Case) -> None:
    case.runner.links.clear()
    case.runner.nft_loaded = False
    case.runner.routes = []
    case.files.remove_tree("/run")
    case.clear_calls()


def test_another_vpc_cidr_with_the_override(case: Case):
    case.set_input("VPN_VPC_CIDR", OTHER_VPC)
    case.set_input("VPN_VPC_CIDR_OVERRIDE", "true")
    case.run()
    assert case.succeeded(), "succeeds"
    assert f"{OTHER_VPC} dev filone-tun1 scope link src {SITE}" in case.runner.routes, (
        "routes that CIDR into tunnel 1"
    )
