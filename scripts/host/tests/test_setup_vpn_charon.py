"""setup-vpn: behind NAT, and what charon loads. Ported from setup-vpn.charon.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    GOOD_ALGS,
    MARKER,
    NFT,
    NO_GCM_ALGS,
    PUBLIC,
    SWAN,
    TUNNEL3,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_behind_nat(case):
    case.set_input("VPN_BEHIND_NAT", "true")
    case.runner.eth0_address = "10.0.5.20/24"
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.runner.links["filone-tun1"].mtu == "1438", "uses the NAT-traversal MTU"
    assert case.in_file(NFT, "maxseg size set 1398"), "clamps the MSS to match"
    assert not case.in_file(SWAN, "local_addrs"), "leaves the local address to strongSwan"
    assert case.in_file(SWAN, f"id = {PUBLIC}"), "still identifies as the public address"


def test_charon_without_the_gcm_plugin(case):
    case.runner.algs = NO_GCM_ALGS
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("libstrongswan-standard-plugins"), "names the missing package"


def test_charon_without_the_gcm_plugin_after_a_change(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.runner.algs = NO_GCM_ALGS
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.called(r"^systemctl restart strongswan\.service$"), "restarted strongSwan"
    assert case.files.exists(MARKER), "keeps the restart marker"
    case.runner.algs = GOOD_ALGS
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(r"^systemctl restart strongswan\.service$"), (
        "and restarts strongSwan, though no file changes"
    )
    assert not case.files.exists(MARKER), "and clears the marker"


def test_charon_loads_only_one_tunnel(case):
    case.runner.conns = ["tunnel2"]
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("did not load both tunnels"), "says charon did not load both"
    assert case.files.exists(MARKER), "keeps the restart marker"
    assert case.not_called("^systemctl enable --now"), "enables neither unit"
    case.runner.conns = ["tunnel1", "tunnel2"]
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(r"^systemctl restart strongswan\.service$"), "and restarts strongSwan"
