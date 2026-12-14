"""setup-vpn: where the pre-shared keys come from. Ported from setup-vpn.keys.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    CHANGES,
    PSK1_VALUE,
    PSK2_VALUE,
    SECRETS,
    TUNNEL2,
    TUNNEL3,
    Case,
    b64,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


def test_keys_from_openbao(case):
    case.set_input("VPN_PSK_SOURCE", "openbao")
    case.set_input("VPN_TUNNEL1_PSK_FILE")
    case.set_input("VPN_TUNNEL2_PSK_FILE")
    case.files.make_dirs("/etc/fil-one")
    case.put("/etc/fil-one/bao-token", "test-host-token\n", 0o600)
    case.runner.bao["vpn-tunnel1_psk"] = PSK1_VALUE
    case.runner.bao["vpn-tunnel2_psk"] = PSK2_VALUE
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.called(r"^docker exec .* bao kv get -mount=filone -field=tunnel1_psk vpn$"), (
        "reads tunnel 1's key from filone/vpn"
    )
    assert case.in_file(SECRETS, f"secret = 0s{b64(PSK1_VALUE)}"), (
        "writes tunnel 1's key, base64-encoded"
    )
    assert case.in_file(SECRETS, f"secret = 0s{b64(PSK2_VALUE)}"), (
        "writes tunnel 2's key, base64-encoded"
    )
    assert case.key_never_shown(), "never shows a key"


def test_a_key_missing_from_openbao(case):
    case.set_input("VPN_PSK_SOURCE", "openbao")
    case.files.make_dirs("/etc/fil-one")
    case.put("/etc/fil-one/bao-token", "test-host-token\n", 0o600)
    case.runner.bao["vpn-tunnel1_psk"] = PSK1_VALUE
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("filone/vpn#tunnel2_psk"), "names the path"
    assert case.not_called(CHANGES), "changes nothing"
    assert case.key_never_shown(), "never shows a key"


def test_a_rerun_from_the_installed_keys(case):
    case.run()
    assert case.succeeded(), "provisions"
    case.set_input("VPN_PSK_SOURCE")
    case.set_input("VPN_TUNNEL1_PSK_FILE")
    case.set_input("VPN_TUNNEL2_PSK_FILE")
    case.files.remove("/keys/psk1")
    case.files.remove("/keys/psk2")
    case.clear_calls()
    before = case.root_files()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.not_called(CHANGES), "changes nothing"
    assert case.root_files() == before, "leaves every file as it was"
    assert case.key_never_shown(), "never shows a key"
    case.set_input("VPN_TUNNEL_MTU", "1400")
    case.run()
    assert case.succeeded(), "applies a change that is not a key"
    assert case.in_file(SECRETS, f"secret = 0s{b64(PSK2_VALUE)}"), "keeps the keys"
    assert case.runner.links["filone-tun1"].mtu == "1400", "sets the new MTU"

    # installed keys after a tunnel address change
    case.set_input("VPN_TUNNEL2_OUTSIDE_ADDRESS", TUNNEL3)
    case.clear_calls()
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.said("check 'pre-shared keys' failed"), "names the check 'pre-shared keys'"
    assert case.said(TUNNEL2), "says the key belongs to the old address"
    assert case.not_called(CHANGES), "changes nothing"
    assert case.key_never_shown(), "never shows a key"


def test_key_files_with_no_key_source(case):
    case.set_input("VPN_PSK_SOURCE")
    case.expect_input_failure("inputs", "VPN_PSK_SOURCE=files")


def test_health_with_pings_off(case):
    case.set_input("VPN_HEALTH_PING", "false")
    case.run()
    assert case.succeeded(), "provisions"
    case.runner.sa_up.add("2")
    case.run("health")
    assert case.route_is(2), "moves the route on SA state alone"
    assert case.not_called("^ping "), "sends no ping"
