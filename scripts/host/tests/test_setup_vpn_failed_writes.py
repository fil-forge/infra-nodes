"""setup-vpn: writes and renames that fail. Ported from setup-vpn.failed-writes.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    SECRETS,
    SWAN,
    TUNNEL2,
    TUNNEL3,
    VPN_CONF,
    Case,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_a_failed_write_of_vpn_conf(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL_MTU", "1400")
    case.files.install_fails = VPN_CONF
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("could not write /etc/fil-one/vpn.conf"), "says so"
    assert case.not_called("^systemctl enable"), "stops there"
    assert not case.printed("VPN provisioned"), "does not say it provisioned"


def test_a_failed_write_of_vpn_conf_after_a_tunnel_address_changed(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.files.install_fails = VPN_CONF
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("could not write /etc/fil-one/vpn.conf"), "says so"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL2}"), (
        "leaves strongSwan's connections as they were"
    )
    assert case.in_file(VPN_CONF, f"VPN_TUNNEL2_OUTSIDE_ADDRESS={TUNNEL2}"), (
        "leaves vpn.conf as it was"
    )
    assert not case.find(".new"), "leaves no new copy"
    assert case.key_never_shown(), "never shows a key"


def test_a_failed_rename(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.files.mv_fails = SWAN
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said(f"could not move {SWAN}.new into place"), "says so"
    assert case.in_file(SECRETS, f"id-2 = {TUNNEL2}"), "leaves the keys as they were"
    assert not case.find(".new"), "leaves no new copy"
    assert case.key_never_shown(), "never shows a key"
    case.files.mv_fails = None
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL3}"), "and renders the new address"


def test_a_failed_rename_after_an_earlier_one(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.files.mv_fails = SECRETS
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said(f"could not move {SECRETS}.new into place"), "says so"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL2}"), "puts back the connections it renamed"
    assert case.in_file(SECRETS, f"id-2 = {TUNNEL2}"), "leaves the keys as they were"
    assert not case.find(".new", ".old"), "leaves no new or old copy"
    assert case.key_never_shown(), "never shows a key"
    case.files.mv_fails = None
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.in_file(SECRETS, f"id-2 = {TUNNEL3}"), "and renders the new keys"


def test_a_failed_rename_on_the_first_run(case):
    case.files.mv_fails = VPN_CONF
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("could not move /etc/fil-one/vpn.conf.new into place"), "says so"
    assert not case.files.exists(SWAN), "removes the connections it created"
    assert not case.files.exists(SECRETS), "removes the keys it created"
    assert not case.find(".new", ".old"), "leaves no new or old copy"
    case.files.mv_fails = None
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"


def test_a_copy_left_by_a_run_that_stopped_while_writing(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.put_copy(SECRETS, f"{SECRETS}.new", 0o600)
    case.put_copy(SECRETS, f"{SECRETS}.old", 0o600)
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert not case.files.exists(f"{SECRETS}.new"), "removes the copy"
    assert case.printed(f"removed {SECRETS}.new"), "says so"
    assert not case.files.exists(f"{SECRETS}.old"), "removes the previous copy"
    assert case.printed(f"removed {SECRETS}.old"), "says so"
    assert case.key_never_shown(), "never shows a key"


def test_a_failed_write_of_the_keys_file(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.files.install_fails = SECRETS
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said(f"could not write {SECRETS}"), "says so"
    assert case.in_file(SWAN, f"remote_addrs = {TUNNEL2}"), (
        "leaves strongSwan's connections as they were"
    )
    assert not case.files.exists(f"{SWAN}.new"), "leaves no new copy beside them"
    assert case.not_called("^systemctl restart"), "does not restart strongSwan"
    assert not case.printed("VPN provisioned"), "does not say it provisioned"
    assert case.key_never_shown(), "never shows a key"
    case.files.install_fails = None
    case.clear_calls()
    case.run()
    assert case.succeeded(), "a re-run succeeds"
    assert case.called(r"^systemctl restart strongswan\.service$"), "and restarts strongSwan"
