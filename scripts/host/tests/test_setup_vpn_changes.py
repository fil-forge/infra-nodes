"""setup-vpn: changed inputs and drifted files. Ported from setup-vpn.changes.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    OTHER_VPC,
    SECRETS,
    SITE,
    SWAN,
    TUNNEL1,
    TUNNEL2,
    TUNNEL3,
    VPC,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_a_new_tunnel_address(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.clear_calls()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.called(f"^ufw-change delete proto udp from {TUNNEL2} to any port 500,4500$"), (
        "removes the old address's IKE rule"
    )
    assert case.called(f"^ufw-change delete proto esp from {TUNNEL2} to any$"), (
        "removes the old address's ESP rule"
    )
    assert case.called(f"^ufw-change allow proto udp from {TUNNEL3} to any port 500,4500$"), (
        "admits the new address"
    )
    assert case.not_called(f"^ufw-change delete .* {TUNNEL1} "), "keeps tunnel 1's rules"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL3}"), "renders the new address"
    assert case.called(r"^systemctl restart strongswan\.service$"), "restarts strongSwan"
    assert case.not_called("^ip link (add|del)"), "leaves the interfaces alone"


def test_a_new_vpc_cidr(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_VPC_CIDR", OTHER_VPC)
    case.set_input("VPN_VPC_CIDR_OVERRIDE", "true")
    case.run()
    routes = case.runner.routes
    assert case.succeeded(), "succeeds"
    assert f"{OTHER_VPC} dev filone-tun1 scope link src {SITE}" in routes, (
        "routes the new CIDR into tunnel 1"
    )
    assert f"unreachable {OTHER_VPC} metric 4294967295" in routes, (
        "keeps a fallback for the new CIDR"
    )
    assert not [r for r in routes if r.startswith(f"{VPC} dev ")], (
        "removes the old CIDR's tunnel route"
    )
    assert not [r for r in routes if r.startswith(f"unreachable {VPC} ")], (
        "removes the old CIDR's fallback"
    )
    assert case.not_called("^ip route del default"), "keeps the default route"


def test_a_key_file_whose_mode_drifted(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.files.chmod(SECRETS, 0o644)
    case.clear_calls()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.called(rf"^install -m 0600 {SECRETS}\.new$"), (
        "reinstalls the keys at 0600 beside their place"
    )
    assert case.called(rf"^mv -f {SECRETS}\.new {SECRETS}$"), "renames the keys into place"
    assert case.files.mode(SECRETS) == 0o600 and SECRETS not in case.files.owner_drifted, (
        "leaves the file root-only"
    )
    assert case.not_called("^systemctl restart"), "does not restart strongSwan"
    assert case.key_never_shown(), "never shows a key"


def test_a_connections_file_whose_owner_drifted(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.files.owner_drifted.add(SWAN)
    case.clear_calls()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.files.mode(SWAN) == 0o600 and SWAN not in case.files.owner_drifted, (
        "reinstalls it as root's"
    )
    assert case.not_called("^systemctl restart"), "does not restart strongSwan"
