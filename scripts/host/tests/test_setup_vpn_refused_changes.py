"""setup-vpn: changes UFW, nft or strongSwan refuse.

Ported from setup-vpn.refused-changes.test.sh.
"""

from __future__ import annotations

import re

import pytest
from setup_vpn_fakes import (
    NFT,
    SECRETS,
    SWAN,
    TUNNEL1,
    TUNNEL2,
    TUNNEL3,
    TUNNEL4,
    VPN_CONF,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_ufw_fails_to_delete_an_old_addresss_rule(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.runner.ufw_delete_fails = True
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said(f"ufw refused: delete allow proto udp from {TUNNEL2}"), (
        "says ufw refused the delete"
    )
    assert case.said("problem running iptables"), "says why, in ufw's words"
    assert case.in_file(VPN_CONF, f"VPN_TUNNEL2_OUTSIDE_ADDRESS={TUNNEL2}"), (
        "keeps the old address in vpn.conf for the next run"
    )
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL2}"), (
        "leaves strongSwan's connections as they were"
    )
    assert case.in_file(SECRETS, f"id-2 = {TUNNEL2}"), "leaves strongSwan's keys as they were"
    assert case.not_called("^systemctl restart"), "does not restart strongSwan"
    assert case.key_never_shown(), "never shows a key"
    case.runner.ufw_delete_fails = False
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(f"^ufw-change delete proto udp from {TUNNEL2} to any port 500,4500$"), (
        "and removes the old address's IKE rule"
    )
    assert case.called(f"^ufw-change delete proto esp from {TUNNEL2} to any$"), "and its ESP rule"
    assert case.in_file(VPN_CONF, f"VPN_TUNNEL2_OUTSIDE_ADDRESS={TUNNEL3}"), (
        "then records the new address"
    )
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL3}"), "and renders it for strongSwan"
    assert case.called(r"^systemctl restart strongswan\.service$"), "and restarts strongSwan"


def test_nft_refuses_a_changed_ruleset(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL_MTU", "1400")
    case.runner.nft_refuses = True
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("nft refused"), "says nft refused it"
    assert not case.files.exists(NFT), "leaves no refused ruleset behind"
    assert case.in_file(VPN_CONF, "VPN_TUNNEL_MTU=1446"), (
        "keeps the last applied vpn.conf for the next boot"
    )
    case.runner.nft_refuses = False
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(f"^nft -f {NFT}$"), "and loads the ruleset"
    assert case.in_file(VPN_CONF, "VPN_TUNNEL_MTU=1400"), "and records the new MTU"


def test_nft_refuses_the_ruleset_of_a_run_with_a_new_tunnel_address(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.set_input("VPN_TUNNEL_MTU", "1400")
    case.runner.nft_refuses = True
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.not_called("^systemctl restart"), "does not restart strongSwan"
    case.runner.nft_refuses = False
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL3}"), "and renders the new address"
    assert case.called(r"^systemctl restart strongswan\.service$"), "and restarts strongSwan"


def test_a_second_address_change_after_a_run_that_stopped(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.set_input("VPN_TUNNEL_MTU", "1400")
    case.runner.nft_refuses = True
    case.run()
    assert case.failed(), "the first change stops at nft"
    assert case.called(f"^ufw-change allow proto udp from {TUNNEL3} to any port 500,4500$"), (
        "after admitting its address"
    )
    case.runner.nft_refuses = False
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL4)
    case.clear_calls()
    case.run()
    assert case.succeeded(), "the corrected run succeeds"
    assert case.called(f"^ufw-change delete proto udp from {TUNNEL3} to any port 500,4500$"), (
        "removes the stopped run's IKE rule"
    )
    assert case.called(f"^ufw-change delete proto esp from {TUNNEL3} to any$"), "and its ESP rule"
    assert all(re.search(f" from ({TUNNEL1}|{TUNNEL4}) ", r) for r in case.runner.ufw_rules), (
        "leaves rules for the current addresses alone"
    )
    assert case.not_called(f"^ufw-change delete .* from ({TUNNEL1}|{TUNNEL4}) "), (
        "keeps the current addresses' rules"
    )


def test_strongswan_fails_to_restart_after_a_change(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.runner.restart_fails = True
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("strongswan.service did not start"), "says strongSwan did not start"
    assert case.not_called("^systemctl enable --now"), "enables neither unit"
    case.runner.restart_fails = False
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(r"^systemctl restart strongswan\.service$"), (
        "and restarts strongSwan, though no file changes"
    )
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a third run succeeds"
    assert case.not_called("^systemctl restart"), "and restarts nothing"
