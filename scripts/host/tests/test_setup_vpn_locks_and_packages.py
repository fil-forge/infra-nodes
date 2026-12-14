"""setup-vpn: the locks and the strongSwan packages.

Ported from setup-vpn.locks-and-packages.test.sh. A lock held elsewhere is a
real flock(2) the test holds on the lock file; the wait for it runs on the
fake clock, so it takes no real time.
"""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    DEPLOY_LOCK,
    VPN_LOCK,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_the_deploy_lock_held_by_another_deploy(case):
    case.hold_lock(DEPLOY_LOCK)
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("another deploy has held"), "says another deploy holds it"
    assert case.changed_nothing(), "changes nothing"
    assert case.clock.now - 1_700_000_000.0 >= 3600, (
        "waits the deploy lock's hour, on the fake clock"
    )


def test_the_vpn_lock_held_by_a_health_check_that_does_not_finish(case):
    case.hold_lock(VPN_LOCK)
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("vpn.lock"), "says so"
    assert case.changed_nothing(), "changes nothing"


def test_strongswan_not_installed(case):
    case.runner.packages = ["nftables"]
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.called(
        "^DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends "
        "charon-systemd strongswan-swanctl libstrongswan-standard-plugins$"
    ), "installs the three strongSwan packages, without asking"
    assert case.called("^DEBIAN_FRONTEND=noninteractive apt-get update -q$"), (
        "refreshes the package lists first"
    )
    assert case.key_never_shown(), "never shows a key"
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a second run succeeds"
    assert case.not_called("apt-get"), "and installs nothing"


def test_apt_get_fails(case):
    case.runner.packages = []
    case.runner.apt_fails = True
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("could not install"), "says so"
    assert case.not_called(
        "^(install -m|ip (link|addr|route) (add|set|replace)|nft -f|ufw-change"
        "|systemctl (restart|enable))"
    ), "changes nothing else"


def test_a_bad_input_with_strongswan_not_installed(case):
    case.runner.packages = []
    case.set_input("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.300")
    case.expect_input_failure("inputs", "not an IPv4 address")
