"""setup-vpn: refusing missing and wrong inputs. Ported from setup-vpn.inputs.test.sh."""

from __future__ import annotations

import pytest
from setup_vpn_fakes import (
    INSIDE1_LOCAL,
    INSIDE2_LOCAL,
    OTHER_VPC,
    PUBLIC,
    VPC,
    Case,
    Link,
)


@pytest.fixture
def case(tmp_path, monkeypatch):
    c = Case(str(tmp_path), monkeypatch)
    yield c
    c.release_held()


@pytest.mark.parametrize(
    "name",
    [
        "VPN_SITE_PUBLIC_ADDRESS",
        "VPN_SITE_PRIVATE_ADDRESS",
        "VPN_TUNNEL1_OUTSIDE_ADDRESS",
        "VPN_TUNNEL2_OUTSIDE_ADDRESS",
        "VPN_TUNNEL1_INSIDE_LOCAL",
        "VPN_TUNNEL2_INSIDE_REMOTE",
        "VPN_BEHIND_NAT",
        "VPN_PSK_SOURCE",
    ],
)
def test_missing(case, name):
    case.set_input(name)
    case.expect_input_failure("inputs", name)


def test_missing_tunnel_2s_key_file(case):
    case.set_input("VPN_TUNNEL2_PSK_FILE")
    case.expect_input_failure("pre-shared keys", "VPN_TUNNEL2_PSK_FILE")


def test_unreadable_key_file(case):
    case.set_input("VPN_TUNNEL1_PSK_FILE", "/keys/absent")
    case.expect_input_failure("pre-shared keys", "cannot read /keys/absent")


def test_a_key_with_a_space_in_it(case):
    case.put("/keys/psk1", "test key with spaces\n", 0o600)
    case.expect_input_failure("pre-shared keys", "tunnel 1's key holds whitespace")
    assert case.never_output("test key with spaces"), "does not print the key"


def test_the_same_key_on_both_tunnels(case):
    case.put_copy("/keys/psk1", "/keys/psk2", 0o600)
    case.expect_input_failure("pre-shared keys", "the two tunnels have the same key")


@pytest.mark.parametrize(
    ("name", "value", "check", "text"),
    [
        # an outside address that is not an address
        ("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.300", "inputs", "not an IPv4 address"),
        # an outside address with a leading zero: nft and strongSwan would
        # read 010 as octal 8.
        ("VPN_TUNNEL1_OUTSIDE_ADDRESS", "198.51.100.010", "inputs", "not an IPv4 address"),
        # an inside local address with a prefix other than /30
        (
            "VPN_TUNNEL1_INSIDE_LOCAL",
            "169.254.200.2/0",
            "inputs",
            "VPN_TUNNEL1_INSIDE_LOCAL is '169.254.200.2/0', "
            "not an IPv4 address with the prefix /30",
        ),
        # a VPC CIDR with host bits
        ("VPN_VPC_CIDR", "10.20.192.1/18", "inputs", "host bits"),
        # a VPC CIDR other than central's
        ("VPN_VPC_CIDR", OTHER_VPC, "inputs", "VPN_VPC_CIDR_OVERRIDE"),
        # the site address inside the VPC
        ("VPN_SITE_PRIVATE_ADDRESS", "10.20.192.7", "inputs", "is inside VPN_VPC_CIDR"),
        # an inside remote outside its /30
        (
            "VPN_TUNNEL2_INSIDE_REMOTE",
            "169.254.200.9",
            "inputs",
            "is not another address in VPN_TUNNEL2_INSIDE_LOCAL",
        ),
        # VPN_BEHIND_NAT neither true nor false
        ("VPN_BEHIND_NAT", "maybe", "inputs", "must be true or false"),
    ],
    ids=[
        "an outside address that is not an address",
        "an outside address with a leading zero",
        "an inside local address with a prefix other than /30",
        "a VPC CIDR with host bits",
        "a VPC CIDR other than central's",
        "the site address inside the VPC",
        "an inside remote outside its /30",
        "VPN_BEHIND_NAT neither true nor false",
    ],
)
def test_a_wrong_input(case, name, value, check, text):
    case.set_input(name, value)
    case.expect_input_failure(check, text)


def test_both_tunnels_in_one_inside_30(case):
    case.set_input("VPN_TUNNEL2_INSIDE_LOCAL", "169.254.200.1/30")
    case.set_input("VPN_TUNNEL2_INSIDE_REMOTE", "169.254.200.2")
    case.expect_input_failure(
        "inputs",
        f"VPN_TUNNEL1_INSIDE_LOCAL {INSIDE1_LOCAL} and VPN_TUNNEL2_INSIDE_LOCAL "
        "169.254.200.1/30 overlap",
    )


def test_public_address_not_on_the_host_and_not_behind_nat(case):
    case.runner.eth0_address = "203.0.113.5/24"
    case.expect_input_failure("public address", "is not on this host")


def test_something_else_routes_the_vpc(case):
    case.runner.routes = [f"{VPC} via 192.0.2.1 dev eth0"]
    case.expect_input_failure("routes", f"something else routes {VPC}")


def test_something_else_routes_part_of_the_vpc(case):
    case.runner.routes = ["10.20.200.0/24 via 192.0.2.1 dev eth0"]
    case.expect_input_failure("routes", f"something else routes {VPC}: 10.20.200.0/24")


def test_an_unreachable_route_of_someone_elses_inside_the_vpc(case):
    case.runner.routes = ["unreachable 10.20.200.0/24 metric 100"]
    case.expect_input_failure(
        "routes", f"something else routes {VPC}: unreachable 10.20.200.0/24 metric 100"
    )


def test_a_host_network_that_holds_a_tunnels_inside_30(case):
    # The /30 lies inside eth0's /24, whose own address lies outside the /30.
    case.set_input("VPN_TUNNEL1_INSIDE_LOCAL", "192.0.2.2/30")
    case.set_input("VPN_TUNNEL1_INSIDE_REMOTE", "192.0.2.1")
    case.expect_input_failure(
        "host addresses", f"{PUBLIC}/24 on eth0 overlaps the tunnel inside network 192.0.2.2/30"
    )


def test_a_host_address_inside_a_tunnels_inside_30(case):
    case.runner.links["eth1"] = Link(type="", addrs=["169.254.200.5/32"])
    case.expect_input_failure(
        "host addresses",
        f"169.254.200.5/32 on eth1 overlaps the tunnel inside network {INSIDE2_LOCAL}",
    )


def test_no_strongswan(case):
    case.runner.no_strongswan = True
    case.expect_input_failure("strongswan", "libstrongswan-standard-plugins")


def test_ufw_denies_outgoing(case):
    case.runner.ufw_status = (
        "Status: active\nDefault: deny (incoming), deny (outgoing), deny (routed)\n"
    )
    case.expect_input_failure("ufw", "outgoing")


def test_a_docker_network_that_contains_the_vpc(case):
    # Its base address lies outside the VPC, but the VPC lies inside it.
    case.runner.docker_networks["filone"] = "10.20.0.0/16 \n"
    case.expect_input_failure("docker networks", f"uses 10.20.0.0/16, which overlaps {VPC}")


def test_a_docker_network_inside_the_vpc(case):
    case.runner.docker_networks["filone"] = "10.20.200.0/24 \n"
    case.expect_input_failure("docker networks", f"uses 10.20.200.0/24, which overlaps {VPC}")


def test_a_docker_network_that_holds_a_tunnels_inside_30(case):
    # Its base address lies outside the /30, but the /30 lies inside it.
    case.set_input("VPN_TUNNEL2_INSIDE_LOCAL", "172.18.5.2/30")
    case.set_input("VPN_TUNNEL2_INSIDE_REMOTE", "172.18.5.1")
    case.runner.docker_networks["filone"] = "172.18.0.0/16 \n"
    case.expect_input_failure(
        "docker networks",
        "uses 172.18.0.0/16, which overlaps the tunnel inside network 172.18.5.2/30",
    )


def test_a_docker_network_inside_a_tunnels_inside_30(case):
    case.runner.docker_networks["filone"] = "169.254.200.0/31 \n"
    case.expect_input_failure(
        "docker networks",
        f"uses 169.254.200.0/31, which overlaps the tunnel inside network {INSIDE1_LOCAL}",
    )


def test_an_unlisted_docker_network_that_holds_a_tunnels_inside_30(case):
    # Its base address lies outside the /30, but the /30 lies inside it.
    case.runner.docker_networks["bridge"] = "169.254.192.0/18 \n"
    case.expect_input_failure(
        "docker networks",
        "network 'bridge' uses 169.254.192.0/18, which overlaps the tunnel inside network "
        f"{INSIDE1_LOCAL}",
    )


def test_an_unlisted_docker_network_inside_a_tunnels_inside_30(case):
    case.runner.docker_networks["bridge"] = "fd00:1::/64 169.254.200.4/31 \n"
    case.expect_input_failure(
        "docker networks",
        "network 'bridge' uses 169.254.200.4/31, which overlaps the tunnel inside network "
        f"{INSIDE2_LOCAL}",
    )


def test_no_filone_docker_network(case):
    del case.runner.docker_networks["filone"]
    case.expect_input_failure("docker networks", "no Docker network 'filone'")


def test_not_root(case):
    case.euid = 1000
    case.run()
    assert case.failed(), "exits non-zero"
    assert case.changed_nothing(), "changes nothing"
