"""setup-vpn: taking the tunnels down. Ported from setup-vpn.down.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    CHANGES,
    CHARON,
    MARKER,
    NFT,
    SECRETS,
    SWAN,
    TUNNEL1,
    TUNNEL2,
    TUNNEL3,
    VPC,
    VPN_CONF,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_down_not_root(case):
    case.euid = 1000
    case.run("down")
    assert case.failed(), "exits non-zero"
    assert case.changed_nothing(), "changes nothing"


def test_down(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.runner.ufw_rules.append("proto tcp from 192.0.2.99 to any port 22")
    # A copy a run that stopped while writing left beside the keys.
    case.put_copy(SECRETS, f"{SECRETS}.new", 0o600)
    case.clear_calls()
    case.run("down")
    r = case.runner
    assert case.succeeded(), "succeeds"
    assert case.called(r"^lock /run/fil-one/deploy\.lock 3600$"), "takes the deploy lock"
    assert case.called(r"^lock /run/fil-one/vpn\.lock 60$"), "takes the VPN lock"
    assert "filone-vpn-health.timer" not in r.enabled, "disables the health timer"
    assert "filone-vpn-health.timer" not in r.active, "stops the health timer"
    assert "filone-vpn.service" not in r.enabled, "disables the boot unit"
    assert "strongswan.service" not in r.active, "stops strongSwan"
    assert "strongswan.service" not in r.enabled, "disables strongSwan"
    assert case.called("^nft delete table ip filone_vpn$"), "deletes the nftables table"
    assert "filone-tun1" not in r.links, "removes tunnel 1's interface"
    assert "filone-tun2" not in r.links, "removes tunnel 2's interface"
    assert "filone-site" not in r.links, "removes the dummy interface"
    assert not [x for x in r.routes if x.startswith(f"{VPC} dev ")], "removes the tunnel route"
    assert not [x for x in r.routes if x.startswith("unreachable ")], "removes the fallback route"
    assert case.called(f"^ufw-change delete proto udp from {TUNNEL1} to any port 500,4500$"), (
        "removes tunnel 1's IKE rule"
    )
    assert case.called(f"^ufw-change delete proto esp from {TUNNEL2} to any$"), (
        "removes tunnel 2's ESP rule"
    )
    assert "proto tcp from 192.0.2.99 to any port 22" in r.ufw_rules, "removes no other rule"
    assert not case.files.exists(SWAN), "removes the connections"
    assert not case.files.exists(SECRETS), "removes the keys"
    assert not case.files.exists(f"{SECRETS}.new"), "removes the copy beside the keys"
    assert not case.files.exists(CHARON), "removes charon's file"
    assert not case.files.exists(VPN_CONF), "removes vpn.conf"
    assert not case.files.exists(NFT), "removes the ruleset"
    assert case.key_never_shown(), "never shows a key"
    case.clear_calls()
    case.run("down")
    assert case.succeeded(), "a second down succeeds"
    assert case.not_called(f"{CHANGES}|^nft delete|^ip (link|route) del|^rm "), (
        "and changes nothing"
    )
    case.run("status")
    assert case.failed(), "status then fails"
    assert case.said("no /etc/fil-one/vpn.conf"), "and says there is no VPN"


def test_down_after_vpn_conf_is_gone(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.files.remove(VPN_CONF)
    case.clear_calls()
    case.run("down")
    assert case.succeeded(), "succeeds"
    assert case.called(f"^ufw-change delete proto udp from {TUNNEL2} to any port 500,4500$"), (
        "finds the tunnel rules from UFW's comments"
    )
    assert not [x for x in case.runner.routes if x.startswith("unreachable ")], (
        "removes the fallback route"
    )


def test_down_after_a_pending_restart(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.runner.restart_fails = True
    case.run()
    assert case.failed(), "a changed run fails"
    case.runner.restart_fails = False
    case.run("down")
    assert case.succeeded(), "down succeeds"
    assert not case.files.exists(MARKER), "and removes the marker"
