"""The node's half of the site-to-site VPN to the database in central's VPC.

Central's half, and what it asks of the site, are in fil-forge/infra-central:
docs/pandora-vpn.md and docs/decisions/2026-10-compat-server-database.md.
This follows them: strongSwan with IKEv2, both tunnels up, route-based with
one xfrm interface per tunnel, only the VPC's CIDR routed into them, the
site's private /32 on a dummy interface with the database traffic
source-NATed to it, a clamped TCP MSS, loose reverse-path filtering on the
tunnels, and a health check that moves the route between them.

  setup-vpn.py            provision: check, write the configuration, apply it
  setup-vpn.py up         recreate the interfaces, addresses, route and
                          nftables table from /etc/fil-one/vpn.conf; run at
                          boot by filone-vpn.service
  setup-vpn.py health     probe both tunnels and move the route off one that
                          is down; run by filone-vpn-health.timer
  setup-vpn.py status     print the tunnels' state for an operator
  setup-vpn.py down       take the VPN off the node: stop and disable its
                          units and strongSwan, and remove the interfaces,
                          routes, nftables table, UFW rules and files that
                          provisioning made

Provisioning runs as root from the node's checkout, by hand, and again
whenever a value changes. It installs strongSwan's packages when they are
missing. Every site-specific value is a provisioning-time input, read from
the environment, because this repository is public:

  VPN_SITE_PUBLIC_ADDRESS     the site's static public IPv4 address, which
                              central's customer gateway names; also the IKE
                              identity
  VPN_BEHIND_NAT              true when that address is translated in front of
                              the host, false when it sits on the host
  VPN_SITE_PRIVATE_ADDRESS    the site's private /32, from central's site list
  VPN_TUNNEL{1,2}_OUTSIDE_ADDRESS   AWS's two tunnel addresses
  VPN_TUNNEL{1,2}_INSIDE_LOCAL      this side's inside address of the same
                                    tunnel, with its prefix (address/30)
  VPN_TUNNEL{1,2}_INSIDE_REMOTE     AWS's inside address of the same tunnel
  VPN_PSK_SOURCE              files or openbao; unset keeps the keys already
                              installed, for a re-run that changes no key
  VPN_TUNNEL{1,2}_PSK_FILE    with files: a root-only file holding the key

and optionally:

  VPN_VPC_CIDR                the VPC side of the tunnel, the only network
                              routed into it. Defaults to the one CIDR
                              central's VPN document states; another value
                              needs VPN_VPC_CIDR_OVERRIDE=true as well
  VPN_TUNNEL_MTU              default 1446, or 1438 behind NAT, the values
                              central's runbook gives for a 1,500-byte path
  VPN_DOCKER_NETWORKS         Docker networks whose containers may use the
                              tunnel, space-separated; default filone
  VPN_HEALTH_PING             true (default) or false; see "health" below

With openbao, the keys are read from the node's OpenBao at
filone/vpn#tunnel1_psk and #tunnel2_psk. With no VPN_PSK_SOURCE, they are
read back from the secrets file a previous run wrote, and only while its
tunnel addresses are still the ones given. The keys are never taken from an
argument, never printed, never put in a command's argv, and written only into
the root-only (0600) file strongSwan reads them from,
/etc/swanctl/conf.d/filone-vpn-secrets.conf, straight from this process.

Provisioning and down hold the deploy lock, so a reconcile pass cannot reset
the checkout under them, and the VPN lock, which the health check also takes,
so a check that read the previous vpn.conf cannot put back a route the run
removes. A health check that finds the VPN lock held skips its turn.

Section 1 checks every input and the host and changes nothing, apart from
installing strongSwan's packages once the inputs pass; a failed check stops
the run and names itself. A second run with the same inputs changes
nothing. A changed configuration restarts strongSwan, which takes both
tunnels down for a few seconds; a change to only a file's mode or owner
rewrites the file without the restart. strongSwan's files are written only
after the firewall and the host network, next to vpn.conf, and a run that
changes them first leaves a marker under /run/fil-one that only a restart and
passing algorithm and connection checks clear, so a re-run after a run that
stopped on the way always restarts strongSwan.

The firewall: UFW admits UDP 500 and 4500 and ESP from the two tunnel
addresses and nothing else. The rules for addresses a previous run admitted
and this one does not are removed. No other rule is touched.

Container traffic. The nftables table filone_vpn lets forwarded traffic into
the tunnels only from the subnets of VPN_DOCKER_NETWORKS and only to the VPC,
and source-NATs it to the site's /32 in a NAT chain that runs before Docker's
masquerade, so a connection that matched it is not masqueraded again. The
table is the node's own: Docker and UFW never flush it, and nothing is added
to or reordered in their chains. Host processes use the /32 through the
route's source address.

The rendered files (vpn.conf, strongSwan's three files and the nftables
ruleset) are byte for byte what setup-vpn.sh rendered, its name in their
header comment included: a one-byte difference would restart strongSwan and
drop both tunnels on the first run of this port.
"""

from __future__ import annotations

import base64
import binascii
import contextlib
import os
import re
from dataclasses import dataclass, field
from pathlib import Path

from filone import node as node_mod
from filone import openbao
from filone.node import BAO_MOUNT, SECRETS_DIR, Node
from filone.system import DEVNULL, PASS, STDOUT, Die, Host, LockTimeout, Result

SCRIPT = "setup-vpn.py"
HELP = (__doc__ or "").split("\n\nProvisioning runs")[0] + "\n"

VPN_CONF = "/etc/fil-one/vpn.conf"
SWANCTL_CONF = "/etc/swanctl/conf.d/filone-vpn.conf"
SWANCTL_SECRETS = "/etc/swanctl/conf.d/filone-vpn-secrets.conf"
CHARON_CONF = "/etc/strongswan.d/zz-filone-vpn.conf"
NFT_RULESET = "/run/fil-one/vpn-nftables.conf"
STRONGSWAN_FILES = (CHARON_CONF, SWANCTL_CONF, SWANCTL_SECRETS)
# The files a provisioning run writes as one set, vpn.conf last.
STAGED_FILES = (*STRONGSWAN_FILES, VPN_CONF)
# Set while strongSwan has yet to be restarted onto a changed configuration. A
# reboot clears it, and strongSwan then loads the files as they stand.
RESTART_PENDING = "/run/fil-one/vpn-restart-pending"
NFT_TABLE = "filone_vpn"
STRONGSWAN_UNIT = "strongswan.service"
BOOT_UNIT = "filone-vpn.service"
HEALTH_TIMER = "filone-vpn-health.timer"
HEALTH_UNIT = "filone-vpn-health.service"
VPN_LOCK_FILE = "/run/fil-one/vpn.lock"
# How long provisioning waits for a health check to finish; the check's unit
# gives it 30 seconds at most.
VPN_LOCK_WAIT = 60
SITE_LINK = "filone-site"
# A route that loses to the tunnel's and remains when the tunnel's is gone, so
# database traffic is refused rather than sent out the default route in clear.
FALLBACK_METRIC = "4294967295"
# The keys the configuration file holds, in the order it is written.
CONF_KEYS = (
    "VPN_SITE_PUBLIC_ADDRESS",
    "VPN_BEHIND_NAT",
    "VPN_SITE_PRIVATE_ADDRESS",
    "VPN_VPC_CIDR",
    "VPN_TUNNEL1_OUTSIDE_ADDRESS",
    "VPN_TUNNEL1_INSIDE_LOCAL",
    "VPN_TUNNEL1_INSIDE_REMOTE",
    "VPN_TUNNEL2_OUTSIDE_ADDRESS",
    "VPN_TUNNEL2_INSIDE_LOCAL",
    "VPN_TUNNEL2_INSIDE_REMOTE",
    "VPN_TUNNEL_MTU",
    "VPN_CLIENT_SOURCES",
    "VPN_HEALTH_PING",
)

# The VPC's side of the tunnel, as central's docs/pandora-vpn.md states it.
STATED_VPC_CIDR = "10.20.192.0/18"

# strongSwan's packages. On Debian 12 and Ubuntu 24.04 the openssl and gcm
# plugins, which provide the AES-GCM and DH groups 20 and 21 central pins, are
# in libstrongswan-standard-plugins, a recommended package that an install
# without recommends leaves out, so it is named.
STRONGSWAN_PACKAGES = ("charon-systemd", "strongswan-swanctl", "libstrongswan-standard-plugins")
# What the run needs on PATH. base64 is no longer run, but stays on the list so
# a host the bash script refused is refused the same way.
TOOLS = ("swanctl", "ip", "nft", "ufw", "sysctl", "ping", "docker", "base64")

# The proposals central pins on both tunnels.
IKE_PROPOSALS = "aes256gcm16-prfsha384-ecp384-ecp521"
ESP_PROPOSALS = "aes256gcm16-ecp384-ecp521"

# The header of every file this writes. It names the bash script, which wrote
# the same bytes before: changing it would rewrite every file and restart
# strongSwan on the first run of this port.
WRITTEN_BY = "# Written by scripts/host/setup-vpn.sh."

UP_FLAG = re.compile(r"[<,]UP[,>]")


class Exit(Exception):
    """End the run with a command's status and no message, as `set -e` did.

    For the few commands whose failure stopped the bash script without a
    message of its own: an assignment from a failed $(...) at the top level.
    """

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def fail(check: str, message: str) -> Die:
    return Die(f"check '{check}' failed: {message}")


def tunnel_link(n: int | str) -> str:
    return f"filone-tun{n}"


# --- Text, as bash and awk read it -------------------------------------------


def _records(text: str) -> list[str]:
    """The lines awk or `while read` reads from a command's output."""
    if not text:
        return []
    lines = text.split("\n")
    if lines[-1] == "":
        lines.pop()
    return lines


def _fields(line: str) -> list[str]:
    """awk's default field splitting: runs of blanks, leading ones ignored."""
    stripped = line.strip(" \t\n")
    return re.split(r"[ \t\n]+", stripped) if stripped else []


def _field(fields: list[str], i: int) -> str:
    """awk's $i, counted from 1: the empty string past the last field."""
    return fields[i - 1] if 0 < i <= len(fields) else ""


def _read_words(line: str) -> tuple[str, str]:
    """`read -r first rest`: the first word, and the rest with its blanks trimmed."""
    stripped = line.strip(" \t\n")
    parts = re.split(r"[ \t\n]+", stripped, maxsplit=1)
    first = parts[0]
    rest = parts[1] if len(parts) > 1 else ""
    return first, rest


def _before_last_slash(value: str) -> str:
    """${x%/*}"""
    return value.rsplit("/", 1)[0]


def _after_first_slash(value: str) -> str:
    """${x#*/}"""
    return value.split("/", 1)[-1]


# --- Addresses -----------------------------------------------------------------
# As in bootstrap-prod-us-east-2, except that an octet or prefix with a leading
# zero is refused: nft and strongSwan read an address through inet_aton, which
# takes 010 as octal 8.

_IPV4 = re.compile(r"(0|[1-9][0-9]{0,2})(\.(0|[1-9][0-9]{0,2})){3}")
_PREFIX = re.compile(r"0|[1-9][0-9]?")


def ipv4_to_int(value: str) -> int | None:
    """The address as a number, or None when it is not a dotted quad."""
    if not _IPV4.fullmatch(value):
        return None
    octets = [int(octet) for octet in value.split(".")]
    if any(octet > 255 for octet in octets):
        return None
    a, b, c, d = octets
    return (a << 24) | (b << 16) | (c << 8) | d


def _mask(prefix: int) -> int:
    return (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF


def is_cidr(value: str) -> bool:
    """An address/prefix whose host bits may be set."""
    prefix = _after_first_slash(value)
    return (
        value != prefix
        and bool(_PREFIX.fullmatch(prefix))
        and int(prefix) <= 32
        and ipv4_to_int(_before_last_slash(value)) is not None
    )


def in_network(address: str, network: str) -> bool:
    """in_network <address> <address[/prefix]>"""
    number = ipv4_to_int(address)
    if number is None:
        return False
    prefix = _after_first_slash(network) if "/" in network else "32"
    if not _PREFIX.fullmatch(prefix) or int(prefix) > 32:
        return False
    base = ipv4_to_int(_before_last_slash(network))
    if base is None:
        return False
    mask = _mask(int(prefix))
    return number & mask == base & mask


def overlaps(one: str, other: str) -> bool:
    """Two prefixes are either nested or apart, so they overlap when either one's
    address lies in the other. Host bits in either are harmless."""
    return in_network(_before_last_slash(one), other) or in_network(_before_last_slash(other), one)


def is_network(value: str) -> bool:
    """An address/prefix with no host bits set."""
    if not is_cidr(value):
        return False
    address = ipv4_to_int(_before_last_slash(value)) or 0
    return address & _mask(int(_after_first_slash(value))) == address


def is_private(address: str) -> bool:
    """RFC 1918"""
    return (
        in_network(address, "10.0.0.0/8")
        or in_network(address, "172.16.0.0/12")
        or in_network(address, "192.168.0.0/16")
    )


def is_graph(value: str) -> bool:
    """[[ $value =~ ^[[:graph:]]+$ ]] in the C locale: printable ASCII but space."""
    return bool(value) and all(0x21 <= ord(c) <= 0x7E for c in value)


# --- Files -----------------------------------------------------------------------


def file_owner(h: Host, path: str) -> tuple[int, int] | None:
    """The uid and gid of a file, or None (stat -c '%u %g')."""
    try:
        stat = os.stat(h.files.path(path))
    except OSError:
        return None
    return stat.st_uid, stat.st_gid


def _readable(h: Host, path: str) -> bool:
    """cat <path> >/dev/null 2>&1"""
    return h.files.is_readable(path)


def file_state(h: Host, mode: int, path: str, data: str) -> str:
    """same, mode (the contents match but the mode or owner does not) or content."""
    if not h.files.same_content(path, data):
        return "content"
    if h.files.mode(path) != mode or file_owner(h, path) != h.files.owner:
        return "mode"
    return "same"


def install_if_changed(h: Host, mode: int, path: str, data: str) -> bool:
    """Install data at a path with a mode, unless the path already holds exactly
    that, with that mode and owned by root. Says so when it writes, and
    returns whether it did."""
    if file_state(h, mode, path, data) == "same":
        return False
    try:
        h.files.write(path, data, mode)
    except OSError:
        raise Die(f"could not write {path}") from None
    h.say(f"  wrote {path}")
    return True


def _remove(h: Host, path: str) -> None:
    """rm -f, stopping the run when it fails."""
    try:
        h.files.remove(path)
    except OSError:
        raise Die(f"could not remove {path}") from None


def _remove_quietly(h: Host, *paths: str) -> None:
    """rm -f ... || true"""
    for path in paths:
        with contextlib.suppress(OSError):
            h.files.remove(path)


# --- The run ---------------------------------------------------------------------


@dataclass
class Vpn:
    h: Host
    checkout: str
    # The VPN_* values, as the bash script's variables held them.
    v: dict[str, str] = field(default_factory=dict)
    # The two keys, for this run only. Never printed, never in an argv.
    psk: dict[int, str] = field(default_factory=dict)

    def run(self, *argv: str, **kwargs) -> Result:
        return self.h.run(*argv, **kwargs)

    def node(self) -> Node:
        """What take_deploy_lock and bao_get need of a Node.

        The bash script sourced lib.sh but never ran filone_init: it needs
        neither node.conf nor the node's node.env, so neither is read here.
        """
        return Node(
            h=self.h,
            conf={},
            node_env={},
            name="",
            checkout=self.checkout,
            node_dir="",
            control_dir=node_mod.CONTROL_DIR,
            data_dir=node_mod.DATA_DIR,
            state_dir="",
            metrics_dir="",
            revisions_dir="",
            regionkey_name="",
            deploy_start=self.h.now(),
        )

    # --- Locks ---------------------------------------------------------------

    def take_vpn_lock(self, wait: bool) -> bool:
        """Taken before vpn.conf is read and held until the routes match it.

        wait: give up after VPN_LOCK_WAIT seconds; otherwise return False at
        once when it is held.
        """
        self.h.files.install_dir("/run/fil-one", 0o700)
        if not wait:
            return self.h.locks.take(VPN_LOCK_FILE, 0)
        try:
            self.h.locks.take(VPN_LOCK_FILE, VPN_LOCK_WAIT)
        except LockTimeout:
            raise Die(
                f"something has held {VPN_LOCK_FILE} for {VPN_LOCK_WAIT}s; "
                f"'fuser -v {VPN_LOCK_FILE}' names it"
            ) from None
        return True

    def release_vpn_lock(self) -> None:
        self.h.locks.release(VPN_LOCK_FILE)

    # --- vpn.conf ------------------------------------------------------------

    def load_conf(self) -> None:
        """Read /etc/fil-one/vpn.conf. Parsed, not sourced: only the keys above,
        and only values made of address characters.

        As in bash, a key the file leaves out may still come from the
        environment.
        """
        h = self.h
        try:
            content = h.files.read_text(VPN_CONF).rstrip("\n")
        except OSError:
            raise Die(
                f"no {VPN_CONF}; this node has no VPN, or scripts/host/{SCRIPT} has not run"
            ) from None
        for key in CONF_KEYS:
            if key in h.env:
                self.v[key] = h.env[key]
        for line in content.split("\n"):
            if line == "" or line.startswith("#"):
                continue
            key = line.split("=", 1)[0]
            value = line.split("=", 1)[-1]
            if key not in CONF_KEYS:
                raise Die(f"{VPN_CONF}: unknown key '{key}'")
            if re.search(r"[^0-9a-z./ ]", value):
                raise Die(f"{VPN_CONF}: unexpected value for {key}")
            self.v[key] = value
        for key in CONF_KEYS:
            if not self.v.get(key):
                raise Die(f"{VPN_CONF} has no {key}; run scripts/host/{SCRIPT} again")

    # --- Network state -------------------------------------------------------

    def route_tunnel(self, strict: bool) -> str:
        """Which tunnel the VPC route points at: 1, 2, or nothing.

        strict: a failed `ip` ends the run with its status, as the bash
        assignment from it did under set -e.
        """
        result = self.run("ip", "-4", "route", "show", "exact", self.v["VPN_VPC_CIDR"], stderr=PASS)
        if strict and not result.ok:
            raise Exit(result.status)
        site = self.v["VPN_SITE_PRIVATE_ADDRESS"]
        for line in _records(result.stdout):
            fields = _fields(line)
            if _field(fields, 1) == "unreachable":
                continue
            dev = src = ""
            for i in range(1, len(fields)):
                if fields[i - 1] == "dev":
                    dev = fields[i]
                if fields[i - 1] == "src":
                    src = fields[i]
            if src == site and re.fullmatch(r"filone-tun[12]", dev):
                return dev[-1]
        return ""

    def ensure_fallback_route(self) -> None:
        """The route that loses to the tunnel's and refuses VPC traffic when the
        tunnel's is gone."""
        cidr = self.v["VPN_VPC_CIDR"]
        result = self.run("ip", "-4", "route", "show", "exact", cidr, stderr=PASS)
        if re.search(rf"^unreachable .* metric {FALLBACK_METRIC}", result.stdout, re.MULTILINE):
            return
        self.h.say(f"  restoring the fallback route for {cidr}")
        replace = ("ip", "route", "replace", "unreachable", cidr, "metric", FALLBACK_METRIC)
        if not self.run(*replace, stdout=PASS, stderr=PASS).ok:
            raise Die(f"could not add the fallback route for {cidr}")

    def move_route(self, n: int) -> None:
        cidr = self.v["VPN_VPC_CIDR"]
        site = self.v["VPN_SITE_PRIVATE_ADDRESS"]
        replace = ("ip", "route", "replace", cidr, "dev", tunnel_link(n), "src", site)
        if not self.run(*replace, stdout=PASS, stderr=PASS).ok:
            raise Die(f"could not route {cidr} into tunnel {n}")

    def sa_up(self, n: int) -> bool:
        """Whether tunnel n's IKE SA is established with its CHILD_SA installed."""
        result = self.run("swanctl", "--list-sas", "--ike", f"tunnel{n}", stderr=DEVNULL)
        if not result.ok:
            return False
        sas = result.out
        return bool(
            re.search(rf"^tunnel{n}: .*ESTABLISHED", sas, re.MULTILINE)
            and re.search(rf"^  tunnel{n}: .*INSTALLED", sas, re.MULTILINE)
        )

    def probe_answers(self, n: int) -> bool:
        """Whether AWS's inside address answers through tunnel n: three pings, of
        which one reply is enough. The inside /30 is the xfrm interface's own
        connected route, so this tests that tunnel whichever one the VPC route
        points at."""
        remote = self.v.get(f"VPN_TUNNEL{n}_INSIDE_REMOTE", "")
        ping = ("ping", "-n", "-q", "-c", "3", "-W", "2", "-I", tunnel_link(n), remote)
        return self.run(*ping, stdout=DEVNULL, stderr=DEVNULL).ok

    def tunnel_healthy(self, n: int) -> bool:
        if not self.sa_up(n):
            return False
        return self.v["VPN_HEALTH_PING"] == "false" or self.probe_answers(n)

    # --- up: the host network, from vpn.conf --------------------------------

    def nft_ruleset(self) -> str:
        v = self.v
        mss = int(v["VPN_TUNNEL_MTU"]) - 40
        tunnels = f'{{ "{tunnel_link(1)}", "{tunnel_link(2)}" }}'
        cidr = v["VPN_VPC_CIDR"]
        site = v["VPN_SITE_PRIVATE_ADDRESS"]
        clients = v["VPN_CLIENT_SOURCES"].replace(" ", ", ")
        clamp = (
            f"tcp flags syn / syn,rst tcp option maxseg size > {mss} "
            f"tcp option maxseg size set {mss}"
        )
        return (
            "# Written by scripts/host/setup-vpn.sh. Replaced whole on every change.\n"
            f"table ip {NFT_TABLE}\n"
            f"delete table ip {NFT_TABLE}\n"
            f"table ip {NFT_TABLE} {{\n"
            "  set clients {\n"
            "    type ipv4_addr\n"
            "    flags interval\n"
            f"    elements = {{ {clients} }}\n"
            "  }\n"
            "\n"
            "  # Ahead of Docker's and UFW's filter chains. A drop here is final; an accept\n"
            "  # still passes through theirs.\n"
            "  chain forward {\n"
            "    type filter hook forward priority filter - 10; policy accept;\n"
            f"    iifname {tunnels} {clamp}\n"
            f"    oifname {tunnels} {clamp}\n"
            f"    iifname {tunnels} ct state established,related accept\n"
            f"    iifname {tunnels} drop\n"
            f"    oifname {tunnels} ip daddr != {cidr} drop\n"
            f"    oifname {tunnels} ip saddr != @clients drop\n"
            "  }\n"
            "\n"
            "  # Nothing in the VPC opens a connection to the node.\n"
            "  chain input {\n"
            "    type filter hook input priority filter - 10; policy accept;\n"
            f"    iifname {tunnels} ct state established,related accept\n"
            f"    iifname {tunnels} drop\n"
            "  }\n"
            "\n"
            "  # Before Docker's masquerade at srcnat. The first NAT chain that maps a\n"
            "  # connection decides its source; later ones leave it alone.\n"
            "  chain postrouting {\n"
            "    type nat hook postrouting priority srcnat - 10; policy accept;\n"
            f"    oifname {tunnels} ip daddr {cidr} ip saddr != {site} snat to {site}\n"
            "  }\n"
            "}\n"
        )

    def ensure_xfrm_link(self, n: int, uplink: str) -> None:
        h = self.h
        link = tunnel_link(n)
        mtu = self.v["VPN_TUNNEL_MTU"]
        details = self.run("ip", "-d", "-o", "link", "show", "dev", link, stderr=DEVNULL).out
        if details and f"xfrm if_id 0x{n} " not in details + " ":
            h.say(f"  replacing {link}, which is not the xfrm interface for if_id {n}")
            if not self.run("ip", "link", "del", "dev", link, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not remove {link}")
            details = ""
        if not details:
            h.say(f"  creating {link}")
            add = ("ip", "link", "add", link, "type", "xfrm", "dev", uplink, "if_id", str(n))
            if not self.run(*add, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not create {link}")
            result = self.run("ip", "-d", "-o", "link", "show", "dev", link, stderr=PASS)
            if not result.ok:
                raise Exit(result.status)
            details = result.out
        if f" mtu {mtu} " not in details or not UP_FLAG.search(details):
            h.say(f"  setting {link} mtu {mtu}, up")
            up = ("ip", "link", "set", "dev", link, "mtu", mtu, "up")
            if not self.run(*up, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not bring up {link}")
        self.ensure_address(link, self.v[f"VPN_TUNNEL{n}_INSIDE_LOCAL"])
        setting = f"net.ipv4.conf.{link}.rp_filter"
        # Loose: AWS answers on whichever tunnel it prefers, which need not be
        # the one the route points at.
        if (
            self.run("sysctl", "-n", setting, stderr=PASS).out != "2"
            and not self.run("sysctl", "-q", "-w", f"{setting}=2", stdout=DEVNULL, stderr=PASS).ok
        ):
            raise Die(f"could not set rp_filter on {link}")

    def ensure_address(self, link: str, address: str) -> None:
        result = self.run("ip", "-4", "-o", "addr", "show", "dev", link, stderr=PASS)
        if not result.ok:
            raise Exit(result.status)
        addresses = "\n".join(_field(_fields(line), 4) for line in _records(result.stdout))
        addresses = addresses.rstrip("\n")
        if addresses == address:
            return
        self.h.say(f"  setting {address} on {link}")
        if (
            addresses
            and not self.run("ip", "addr", "flush", "dev", link, stdout=PASS, stderr=PASS).ok
        ):
            raise Die(f"could not clear the addresses on {link}")
        if not self.run("ip", "addr", "add", address, "dev", link, stdout=PASS, stderr=PASS).ok:
            raise Die(f"could not put {address} on {link}")

    def bring_up(self) -> None:
        h = self.h
        result = self.run("ip", "-4", "route", "show", "default", stderr=PASS)
        if not result.ok:
            raise Exit(result.status)
        uplink = ""
        for line in _records(result.stdout):
            fields = _fields(line)
            for i in range(1, len(fields)):
                if fields[i - 1] == "dev":
                    uplink = fields[i]
                    break
            if uplink:
                break
        if not uplink:
            raise Die("no default route, so no uplink for the xfrm interfaces")

        for n in (1, 2):
            self.ensure_xfrm_link(n, uplink)

        site_link = self.run("ip", "-d", "-o", "link", "show", "dev", SITE_LINK, stderr=DEVNULL)
        if " dummy " not in site_link.stdout:
            self.run("ip", "link", "del", "dev", SITE_LINK, stdout=PASS, stderr=DEVNULL)
            h.say(f"  creating {SITE_LINK}")
            add = ("ip", "link", "add", SITE_LINK, "type", "dummy")
            if not self.run(*add, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not create {SITE_LINK}")
        shown = self.run("ip", "-o", "link", "show", "dev", SITE_LINK, stderr=PASS)
        if not UP_FLAG.search(shown.stdout):
            up = ("ip", "link", "set", "dev", SITE_LINK, "up")
            if not self.run(*up, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not bring up {SITE_LINK}")
        self.ensure_address(SITE_LINK, f"{self.v['VPN_SITE_PRIVATE_ADDRESS']}/32")

        # At boot nothing else may have created the secrets directory yet. The
        # bash script staged its temporary copy of the ruleset there; it stays
        # created, as it was.
        h.files.install_dir("/run/fil-one", 0o700)
        h.files.install_dir(SECRETS_DIR, 0o700)
        ruleset_changed = install_if_changed(h, 0o600, NFT_RULESET, self.nft_ruleset())
        table_present = self.nft_table_loaded()
        if ruleset_changed or not table_present:
            h.say(f"  loading nftables table {NFT_TABLE}")
            if not self.run("nft", "-f", h.files.path(NFT_RULESET), stdout=PASS, stderr=PASS).ok:
                # Gone, so the next run loads its ruleset again rather than
                # taking the refused one for the table already loaded.
                _remove_quietly(h, NFT_RULESET)
                raise Die("nft refused the ruleset; the table loaded before stays as it was")

        self.ensure_fallback_route()
        # A route already in a tunnel stays where the health check put it.
        if not self.route_tunnel(strict=False):
            h.say(f"  routing {self.v['VPN_VPC_CIDR']} into tunnel 1")
            self.move_route(1)

    def nft_table_loaded(self) -> bool:
        return self.run("nft", "list", "table", "ip", NFT_TABLE, stdout=DEVNULL, stderr=DEVNULL).ok

    def remove_vpn_routes(self, keep: str = "") -> None:
        """The routes this script made for any CIDR but the one given, or for
        every CIDR with none: into a tunnel, other than the inside /30s the
        kernel adds, or unreachable at the fallback metric."""
        result = self.run("ip", "-4", "route", "show", stderr=PASS)
        routes: list[tuple[str, str]] = []
        for line in _records(result.stdout):
            fields = _fields(line)
            first = _field(fields, 1)
            if first == "unreachable":
                if (
                    _field(fields, 2) != keep
                    and _field(fields, len(fields)) == FALLBACK_METRIC
                    and _field(fields, len(fields) - 1) == "metric"
                ):
                    routes.append((_field(fields, 2), "unreachable"))
                continue
            if first == keep or " proto kernel " in line:
                continue
            for i in range(2, len(fields)):
                if fields[i - 1] == "dev" and re.fullmatch(r"filone-tun[12]", fields[i]):
                    routes.append((first, fields[i]))
                    break
        for destination, device in routes:
            if not destination:
                continue
            self.h.say(f"  removing the route to {destination}")
            if device == "unreachable":
                delete = (
                    "ip",
                    "route",
                    "del",
                    "unreachable",
                    destination,
                    "metric",
                    FALLBACK_METRIC,
                )
            else:
                delete = ("ip", "route", "del", destination, "dev", device)
            if not self.run(*delete, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not remove the route to {destination}")

    def remove_staged_copies(self) -> None:
        """The <file>.new and <file>.old copies a run that stopped while writing
        the set left behind. One may hold the keys."""
        for path in STAGED_FILES:
            for copy in (f"{path}.new", f"{path}.old"):
                if not _readable(self.h, copy):
                    continue
                _remove(self.h, copy)
                self.h.say(f"  removed {copy}")

    def admitted_addresses(self) -> list[str]:
        """The tunnel addresses vpn.conf names, and any other address whose UFW
        rules carry this script's comment. Not every word is an address;
        callers check. Raises Die when ufw cannot say."""
        found: list[str] = []
        conf = self.h.files.read_or(VPN_CONF)
        for line in _records(conf):
            match = re.match(r"VPN_TUNNEL[12]_OUTSIDE_ADDRESS=", line)
            if match:
                found.append(line[match.end() :])
        result = self.run("ufw", "status", stderr=PASS)
        for line in _records(result.stdout):
            if "# filone-vpn" not in line:
                continue
            for word in _fields(line):
                if re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+", word):
                    found.append(word)
                    break
        if not result.ok:
            raise Die("could not read ufw status")
        return sorted(set(found))

    def ufw_rule(self, verb: str, *rule: str) -> None:
        """ufw skips a rule it already has, and says so. A delete of a rule that
        is already gone is fine; any other failure stops the run."""
        words = " ".join(rule)
        if verb == "allow":
            result = self.run("ufw", "allow", *rule, stderr=PASS)
            if not result.ok:
                raise Die(f"ufw refused: allow {words}")
            if not re.search(r"^Skipping", result.out, re.MULTILINE):
                self.h.say(f"  ufw allow {words}")
            return
        result = self.run("ufw", "delete", "allow", *rule, stderr=STDOUT)
        gone = "non-existent" in result.out
        if not result.ok and not gone:
            said = (result.out + "\n").replace("\n", " ")
            raise Die(f"ufw refused: delete allow {words}: {said}")
        if not gone:
            self.h.say(f"  ufw delete allow {words}")

    # --- health and status ---------------------------------------------------

    def health(self) -> int:
        self.ensure_fallback_route()
        active = self.route_tunnel(strict=True)
        if not active:
            self.move_route(1)
            active = "1"
            self.h.say("the VPC route was missing; put it in tunnel 1")
        current = int(active)
        other = 3 - current
        if self.tunnel_healthy(current):
            return 0
        if self.tunnel_healthy(other):
            self.move_route(other)
            self.h.say(f"tunnel {current} is down; moved the database route to tunnel {other}")
            return 0
        self.h.warn(f"both tunnels are down; the database route stays in tunnel {current}")
        return 1

    def status(self) -> int:
        """One line per tunnel, with the outside address and the two inside
        addresses it was given together, so a pair set against the wrong tunnel
        shows next to AWS's own listing."""
        h = self.h
        v = self.v
        status = 0
        active = self.route_tunnel(strict=True)
        cidr = v["VPN_VPC_CIDR"]
        h.say(
            f"VPN to {cidr} from {v['VPN_SITE_PRIVATE_ADDRESS']} "
            f"(identity {v['VPN_SITE_PUBLIC_ADDRESS']})"
        )
        for n in (1, 2):
            sa = "established" if self.sa_up(n) else "down"
            if v["VPN_HEALTH_PING"] == "false":
                probe = "not probed"
            elif self.probe_answers(n):
                probe = "inside address answers"
            else:
                probe = "inside address does not answer"
            carries = ", carries the route" if active == str(n) else ""
            h.write_out(
                f"  tunnel {n}  outside {v[f'VPN_TUNNEL{n}_OUTSIDE_ADDRESS']}  "
                f"inside {v[f'VPN_TUNNEL{n}_INSIDE_LOCAL']} to {v[f'VPN_TUNNEL{n}_INSIDE_REMOTE']}"
                f"  {tunnel_link(n)}: {sa}, {probe}{carries}\n"
            )
        if not active:
            h.say(f"  no tunnel carries the route to {cidr}")
            status = 1
        elif not self.tunnel_healthy(int(active)):
            h.say("  the tunnel carrying the route is down")
            status = 1
        if self.nft_table_loaded():
            h.say(f"  nftables table {NFT_TABLE} loaded; clients: {v['VPN_CLIENT_SOURCES']}")
        else:
            h.say(f"  nftables table {NFT_TABLE} is missing: no source NAT, no MSS clamp")
            status = 1
        timer = self.run("systemctl", "is-active", HEALTH_TIMER, stderr=DEVNULL).out
        h.say(f"  health check: {timer}")
        return status

    # --- down ----------------------------------------------------------------

    def down(self) -> None:
        """Undo what provisioning did, from whatever is left of it, so a second
        run and a run after a provisioning that stopped half-way both work.
        vpn.conf goes last: a down that stops on the way still finds the tunnel
        addresses in it. The packages stay installed, and so do the unit files,
        which every node's checkout installs and which do nothing without
        vpn.conf."""
        h = self.h
        # The health timer first, so nothing puts a route back.
        for unit in (HEALTH_TIMER, HEALTH_UNIT, BOOT_UNIT, STRONGSWAN_UNIT):
            if self.run("systemctl", "is-enabled", "--quiet", unit, stdout=PASS, stderr=DEVNULL).ok:
                h.say(f"  disabling and stopping {unit}")
                disable = ("systemctl", "disable", "--now", unit)
                if not self.run(*disable, stdout=DEVNULL, stderr=DEVNULL).ok:
                    raise Die(f"could not disable {unit}")
            elif self.run("systemctl", "is-active", "--quiet", unit, stdout=PASS, stderr=PASS).ok:
                h.say(f"  stopping {unit}")
                if not self.run("systemctl", "stop", unit, stdout=PASS, stderr=PASS).ok:
                    raise Die(f"could not stop {unit}")

        if self.nft_table_loaded():
            h.say(f"  deleting nftables table {NFT_TABLE}")
            delete = ("nft", "delete", "table", "ip", NFT_TABLE)
            if not self.run(*delete, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not delete nftables table {NFT_TABLE}")
        self.remove_vpn_routes()
        for link in (tunnel_link(1), tunnel_link(2), SITE_LINK):
            shown = self.run("ip", "link", "show", "dev", link, stdout=DEVNULL, stderr=DEVNULL)
            if not shown.ok:
                continue
            h.say(f"  removing {link}")
            if not self.run("ip", "link", "del", "dev", link, stdout=PASS, stderr=PASS).ok:
                raise Die(f"could not remove {link}")

        for address in self.admitted_addresses():
            if ipv4_to_int(address) is None:
                continue
            self.ufw_rule(
                "delete", "proto", "udp", "from", address, "to", "any", "port", "500,4500"
            )
            self.ufw_rule("delete", "proto", "esp", "from", address, "to", "any")

        self.remove_staged_copies()
        for path in (*STRONGSWAN_FILES, NFT_RULESET, RESTART_PENDING, VPN_CONF):
            if not _readable(h, path):
                continue
            _remove(h, path)
            h.say(f"  removed {path}")
        h.say("VPN removed. strongSwan's packages stay installed.")

    # --- Provisioning --------------------------------------------------------

    def read_inputs(self) -> None:
        """Section 1's checks of the inputs alone."""
        env = self.h.env
        v = self.v

        def require_address(name: str) -> None:
            value = v.get(name, "")
            if not value:
                raise fail("inputs", f"set {name}")
            if ipv4_to_int(value) is None:
                raise fail("inputs", f"{name} is '{value}', not an IPv4 address")

        for name in (
            "VPN_SITE_PUBLIC_ADDRESS",
            "VPN_SITE_PRIVATE_ADDRESS",
            "VPN_TUNNEL1_OUTSIDE_ADDRESS",
            "VPN_TUNNEL2_OUTSIDE_ADDRESS",
            "VPN_TUNNEL1_INSIDE_REMOTE",
            "VPN_TUNNEL2_INSIDE_REMOTE",
        ):
            if name in env:
                v[name] = env[name]
            # The site's private address may come as central lists it, with its /32.
            if name == "VPN_SITE_PRIVATE_ADDRESS":
                value = v.get(name, "")
                v[name] = value[: -len("/32")] if value.endswith("/32") else value
            require_address(name)
        v["VPN_VPC_CIDR"] = env.get("VPN_VPC_CIDR") or STATED_VPC_CIDR
        for name in ("VPN_VPC_CIDR", "VPN_TUNNEL1_INSIDE_LOCAL", "VPN_TUNNEL2_INSIDE_LOCAL"):
            if name in env:
                v[name] = env[name]
            value = v.get(name, "")
            if not value:
                raise fail("inputs", f"set {name}")
            if not is_cidr(value):
                raise fail("inputs", f"{name} is '{value}', not an IPv4 address with a prefix")
        # AWS gives each tunnel a /30; any other prefix would route more than
        # the tunnel's two inside addresses into it, the default route at /0.
        for name in ("VPN_TUNNEL1_INSIDE_LOCAL", "VPN_TUNNEL2_INSIDE_LOCAL"):
            if _after_first_slash(v[name]) != "30":
                raise fail(
                    "inputs", f"{name} is '{v[name]}', not an IPv4 address with the prefix /30"
                )

        nat = env.get("VPN_BEHIND_NAT", "")
        if nat == "":
            raise fail(
                "inputs",
                "set VPN_BEHIND_NAT to true when the public address is translated in front "
                "of this host, false when it is on the host",
            )
        if nat not in ("true", "false"):
            raise fail("inputs", f"VPN_BEHIND_NAT is '{nat}'; it must be true or false")
        v["VPN_BEHIND_NAT"] = nat
        ping = env.get("VPN_HEALTH_PING") or "true"
        if ping not in ("true", "false"):
            raise fail("inputs", f"VPN_HEALTH_PING is '{ping}'; it must be true or false")
        v["VPN_HEALTH_PING"] = ping
        mtu = env.get("VPN_TUNNEL_MTU", "")
        if not mtu:
            mtu = "1446" if nat == "false" else "1438"
        v["VPN_TUNNEL_MTU"] = mtu
        if not (re.fullmatch(r"[0-9]{3,4}", mtu) and 1280 <= int(mtu) <= 1446):
            raise fail("inputs", f"VPN_TUNNEL_MTU is '{mtu}'; it must be between 1280 and 1446")

        cidr = v["VPN_VPC_CIDR"]
        site = v["VPN_SITE_PRIVATE_ADDRESS"]
        if int(_after_first_slash(cidr)) < 8:
            raise fail("inputs", f"VPN_VPC_CIDR {cidr} is wider than a /8")
        if not (is_network(cidr) and is_private(_before_last_slash(cidr))):
            raise fail(
                "inputs",
                f"VPN_VPC_CIDR {cidr} is not a private network address with its host bits clear",
            )
        if cidr != STATED_VPC_CIDR and env.get("VPN_VPC_CIDR_OVERRIDE") != "true":
            raise fail(
                "inputs",
                f"VPN_VPC_CIDR is {cidr}, but central's VPN document states {STATED_VPC_CIDR}.\n"
                "       Leave VPN_VPC_CIDR unset, or set VPN_VPC_CIDR_OVERRIDE=true to route "
                "another CIDR",
            )
        if not is_private(site):
            raise fail("inputs", f"VPN_SITE_PRIVATE_ADDRESS {site} is not a private address")
        if in_network(site, cidr):
            raise fail("inputs", f"VPN_SITE_PRIVATE_ADDRESS {site} is inside VPN_VPC_CIDR {cidr}")
        if v["VPN_TUNNEL1_OUTSIDE_ADDRESS"] == v["VPN_TUNNEL2_OUTSIDE_ADDRESS"]:
            raise fail("inputs", "the two tunnel outside addresses are the same")
        for n in (1, 2):
            local_var = f"VPN_TUNNEL{n}_INSIDE_LOCAL"
            remote_var = f"VPN_TUNNEL{n}_INSIDE_REMOTE"
            local, remote = v[local_var], v[remote_var]
            if not (in_network(remote, local) and remote != _before_last_slash(local)):
                raise fail(
                    "inputs",
                    f"{remote_var} {remote} is not another address in {local_var} {local}",
                )
        # Each tunnel needs a /30 of its own: on a shared one, both interfaces
        # would claim the same connected route.
        one, two = v["VPN_TUNNEL1_INSIDE_LOCAL"], v["VPN_TUNNEL2_INSIDE_LOCAL"]
        if overlaps(one, two):
            raise fail(
                "inputs",
                f"VPN_TUNNEL1_INSIDE_LOCAL {one} and VPN_TUNNEL2_INSIDE_LOCAL {two} overlap",
            )

    def read_keys(self) -> None:
        """The keys. Held by this run only, and checked without printing them:
        a message names the file or path, never the value."""
        h = self.h
        env = h.env
        source = env.get("VPN_PSK_SOURCE", "")
        if source == "files":
            for n in (1, 2):
                file_var = f"VPN_TUNNEL{n}_PSK_FILE"
                path = env.get(file_var, "")
                if not path:
                    raise fail(
                        "pre-shared keys", f"set {file_var} to the file holding tunnel {n}'s key"
                    )
                try:
                    self.psk[n] = h.files.read_text(path).rstrip("\n")
                except OSError:
                    raise fail("pre-shared keys", f"cannot read {path}") from None
        elif source == "openbao":
            # bao_get needs only the OpenBao container and the host token, not
            # the node's checkout configuration.
            n_ = self.node()
            for n in (1, 2):
                try:
                    self.psk[n] = openbao.bao_get(n_, "vpn", f"tunnel{n}_psk")
                except Die as error:
                    # In bash, bao_get's die ran inside $(...): it printed its
                    # message and ended only that subshell, and the check
                    # failed after it.
                    h.out.flush()
                    h.warn(f"ERROR: {error.message}")
                    raise fail(
                        "pre-shared keys", f"cannot read {BAO_MOUNT}/vpn#tunnel{n}_psk"
                    ) from None
        elif source == "":
            for n in (1, 2):
                file_var = f"VPN_TUNNEL{n}_PSK_FILE"
                if env.get(file_var):
                    raise fail(
                        "inputs",
                        f"{file_var} is set but VPN_PSK_SOURCE is not; set VPN_PSK_SOURCE=files "
                        "to install new keys",
                    )
            self.read_installed_keys()
        else:
            raise fail("inputs", f"VPN_PSK_SOURCE is '{source}'; it must be files or openbao")
        for n in (1, 2):
            if not self.psk[n]:
                raise fail("pre-shared keys", f"tunnel {n}'s key is empty")
            if not is_graph(self.psk[n]):
                raise fail(
                    "pre-shared keys", f"tunnel {n}'s key holds whitespace or control characters"
                )
        if self.psk[1] == self.psk[2]:
            raise fail("pre-shared keys", "the two tunnels have the same key")

    def read_installed_keys(self) -> None:
        """The keys a previous run installed, while they still belong to the same
        two tunnel addresses."""
        h = self.h
        v = self.v
        try:
            installed = h.files.read_text(SWANCTL_SECRETS).rstrip("\n")
        except OSError:
            raise fail(
                "inputs",
                "set VPN_PSK_SOURCE to files or openbao; this node has no installed keys to keep",
            ) from None
        for n in (1, 2):
            outside = v[f"VPN_TUNNEL{n}_OUTSIDE_ADDRESS"]
            block: list[str] = []
            on = False
            for line in installed.split("\n"):
                fields = _fields(line)
                if not on:
                    if _field(fields, 1) == f"ike-tunnel{n}" and _field(fields, 2) == "{":
                        on = True
                    continue
                if _field(fields, 1) == "}":
                    break
                block.append(line)

            def third(key: str, block: list[str] = block) -> str:
                values = [
                    _field(_fields(line), 3) for line in block if _field(_fields(line), 1) == key
                ]
                return "\n".join(values).rstrip("\n")

            id1, id2 = third("id-1"), third("id-2")
            if not (id1 == v["VPN_SITE_PUBLIC_ADDRESS"] and id2 == outside):
                raise fail(
                    "pre-shared keys",
                    f"tunnel {n}'s installed key belongs to {id2 or 'no address'} from "
                    f"{id1 or 'no address'},\n"
                    f"       not {outside} from {v['VPN_SITE_PUBLIC_ADDRESS']}. Give the new keys "
                    "with VPN_PSK_SOURCE=files",
                )
            encoded = third("secret")
            if encoded.startswith("0s"):
                encoded = encoded[2:]
            try:
                decoded = base64.b64decode(encoded.replace("\n", ""), validate=True)
            except (binascii.Error, ValueError):
                raise fail(
                    "pre-shared keys",
                    f"tunnel {n}'s installed key in {SWANCTL_SECRETS} does not decode",
                ) from None
            self.psk[n] = decoded.decode("utf-8", "surrogateescape").rstrip("\n")

    def install_packages(self) -> None:
        """strongSwan's packages, once the inputs pass, and only the missing ones."""
        missing = []
        for package in STRONGSWAN_PACKAGES:
            status = self.run("dpkg-query", "-W", "-f=${Status}", package, stderr=DEVNULL)
            if "install ok installed" not in status.stdout:
                missing.append(package)
        if not missing:
            return
        words = " ".join(missing)
        self.h.say(f"  installing {words}")
        frontend = {"DEBIAN_FRONTEND": "noninteractive"}
        update = self.run(
            "apt-get", "update", "-q", extra_env=frontend, stdout=DEVNULL, stderr=PASS
        )
        if (
            not update.ok
            or not self.run(
                "apt-get",
                "install",
                "-y",
                "-q",
                "--no-install-recommends",
                *missing,
                extra_env=frontend,
                stdout=DEVNULL,
                stderr=PASS,
            ).ok
        ):
            raise fail("packages", f"could not install {words}")

    def check_host(self) -> None:
        """The rest of section 1: the tools, strongSwan, UFW, forwarding, the
        host's addresses and routes, and Docker's networks."""
        h = self.h
        v = self.v
        cidr = v["VPN_VPC_CIDR"]
        site = v["VPN_SITE_PRIVATE_ADDRESS"]
        public = v["VPN_SITE_PUBLIC_ADDRESS"]
        insides = (v["VPN_TUNNEL1_INSIDE_LOCAL"], v["VPN_TUNNEL2_INSIDE_LOCAL"])

        tools = self.run(
            "sh",
            "-c",
            'for tool; do command -v "$tool" >/dev/null || { printf %s "$tool"; exit 1; }; done',
            "sh",
            *TOOLS,
            stderr=DEVNULL,
        )
        if not tools.ok:
            raise fail("tools", f"{tools.out} is not installed")
        load_state = self.run(
            "systemctl", "show", "-p", "LoadState", "--value", STRONGSWAN_UNIT, stderr=DEVNULL
        )
        if load_state.out != "loaded":
            raise fail(
                "strongswan",
                f"{STRONGSWAN_UNIT} is not installed, though {' '.join(STRONGSWAN_PACKAGES)} are",
            )
        starter = ("systemctl", "is-active", "--quiet", "strongswan-starter.service")
        if self.run(*starter, stdout=PASS, stderr=PASS).ok:
            raise fail(
                "strongswan",
                "strongswan-starter.service, the legacy ipsec.conf daemon, is running and would\n"
                "       compete for the tunnels. Stop and disable it",
            )

        ufw = self.run("ufw", "status", "verbose", stderr=PASS)
        if not ufw.ok:
            raise fail("ufw", "could not read ufw status")
        ufw_lines = ufw.out.split("\n")
        if "Status: active" not in ufw_lines:
            raise fail("ufw", "ufw is not active")
        if not any(re.match(r"Default: .*allow \(outgoing\)", line) for line in ufw_lines):
            raise fail(
                "ufw",
                "ufw does not allow outgoing traffic by default, and this script adds only "
                "inbound rules",
            )

        if self.run("sysctl", "-n", "net.ipv4.ip_forward", stderr=PASS).out != "1":
            raise fail(
                "forwarding",
                "net.ipv4.ip_forward is off, so no container can reach the tunnel. Docker turns "
                "it on when it starts",
            )

        # One line per address: the link, then the address with its prefix.
        shown = self.run("ip", "-4", "-o", "addr", "show", stderr=PASS)
        if not shown.ok:
            raise Exit(shown.status)
        host_links = [
            f"{_field(_fields(line), 2)} {_field(_fields(line), 4)}"
            for line in _records(shown.stdout)
        ]
        host_addresses = [_field(_fields(line), 2) for line in host_links]
        # A regular expression, as grep read it: the dots match any character.
        on_host = any(re.match(f"{public}/", address) for address in host_addresses)
        if v["VPN_BEHIND_NAT"] == "false" and not on_host:
            raise fail(
                "public address", f"VPN_BEHIND_NAT is false but {public} is not on this host"
            )
        if v["VPN_BEHIND_NAT"] == "true" and on_host:
            raise fail("public address", f"VPN_BEHIND_NAT is true but {public} is on this host")

        # Nothing else may route the VPC or any part of it, and no address on
        # the host may sit inside it. 'root' lists the VPC's own prefix and
        # every longer one in it. This script's own unreachable routes, at the
        # fallback metric, are exempt. ip ends each route line with a space, so
        # the pattern allows trailing spaces.
        routes = self.run("ip", "-4", "route", "show", "root", cidr, stderr=PASS)
        others = [
            line
            for line in _records(routes.stdout)
            if not re.fullmatch(rf"unreachable [^ ]* metric {FALLBACK_METRIC} *", line)
            and not re.search(r" dev filone-tun[12] ", line)
        ]
        existing = "\n".join(others).rstrip("\n")
        if existing:
            raise fail("routes", f"something else routes {cidr}: {existing}")
        for line in host_addresses:
            address = line.strip(" \t")
            if not address or address == f"{site}/32":
                continue
            if in_network(_before_last_slash(address), cidr):
                raise fail("routes", f"{address} on this host is inside {cidr}")

        # No address on the host may overlap a tunnel's inside /30, either way
        # round: the /30's connected route on the tunnel interface would take
        # the host's own traffic to the addresses it covers. That covers the
        # host's networks and every Docker bridge, whose gateway address is on
        # the host. The tunnel interfaces hold their own /30s after a first
        # run, so they are exempt.
        for line in host_links:
            link, address = _read_words(line)
            if not address:
                continue
            link = link.rsplit("@", 1)[0]
            if link in (tunnel_link(1), tunnel_link(2)):
                continue
            for inside in insides:
                if overlaps(address, inside):
                    raise fail(
                        "host addresses",
                        f"{address} on {link} overlaps the tunnel inside network {inside}",
                    )

        # The container subnets allowed into the tunnel, from Docker.
        sources: list[str] = []
        networks = h.env.get("VPN_DOCKER_NETWORKS") or "filone"
        for network in networks.split():
            inspect = self.run(
                "docker",
                "network",
                "inspect",
                "-f",
                "{{range .IPAM.Config}}{{.Subnet}} {{end}}",
                network,
                stderr=DEVNULL,
            )
            if not inspect.ok:
                raise fail("docker networks", f"there is no Docker network '{network}'")
            for subnet in inspect.out.split():
                if not is_cidr(subnet):
                    continue  # an IPv6 subnet
                # Either way round: a subnet wider than the VPC holds it whole,
                # and the tunnel's more specific route would take its
                # containers' own addresses.
                if in_network(_before_last_slash(subnet), cidr) or in_network(
                    _before_last_slash(cidr), subnet
                ):
                    raise fail(
                        "docker networks",
                        f"network '{network}' uses {subnet}, which overlaps {cidr}",
                    )
                sources.append(subnet)
        if not sources:
            raise fail("docker networks", f"no IPv4 subnet on {networks}")
        v["VPN_CLIENT_SOURCES"] = " ".join(sources)

        # Every Docker network's subnets, listed in VPN_DOCKER_NETWORKS or not,
        # against each tunnel's inside /30, either way round: the /30's
        # connected route would take the containers' addresses it covers. A
        # bridge's gateway is on the host and was checked above; this also
        # covers drivers with no host address.
        listed = self.run("docker", "network", "ls", "-q", stderr=PASS)
        if not listed.ok:
            raise fail("docker networks", "could not list Docker's networks")
        network_subnets = ""
        if listed.out:
            inspect = self.run(
                "docker",
                "network",
                "inspect",
                "-f",
                "{{.Name}} {{range .IPAM.Config}}{{.Subnet}} {{end}}",
                *listed.out.split(),
                stderr=PASS,
            )
            if not inspect.ok:
                raise fail("docker networks", "could not read the subnets of Docker's networks")
            network_subnets = inspect.out
        for line in network_subnets.split("\n"):
            network, subnets = _read_words(line)
            for subnet in subnets.split():
                if not is_cidr(subnet):
                    continue  # an IPv6 subnet
                for inside in insides:
                    if overlaps(subnet, inside):
                        raise fail(
                            "docker networks",
                            f"network '{network}' uses {subnet}, which overlaps the tunnel "
                            f"inside network {inside}",
                        )

    # --- strongSwan's configuration, rendered -------------------------------

    def charon_conf(self) -> str:
        """Routes come from this script, not from charon: with 0.0.0.0/0 traffic
        selectors, charon's own route would take every packet on the host."""
        return f"{WRITTEN_BY}\ncharon {{\n  install_routes = no\n}}\n"

    def swanctl_connections(self) -> str:
        v = self.v
        public = v["VPN_SITE_PUBLIC_ADDRESS"]
        # On the host the address can be pinned; behind NAT the host's own
        # address is a private one strongSwan finds itself. Behind NAT the
        # line is left empty, as the bash heredoc left it.
        local_addrs = "" if v["VPN_BEHIND_NAT"] == "true" else f"    local_addrs = {public}"
        text = f"{WRITTEN_BY}\nconnections {{\n"
        for n in (1, 2):
            outside = v[f"VPN_TUNNEL{n}_OUTSIDE_ADDRESS"]
            text += (
                f"  tunnel{n} {{\n"
                "    version = 2\n"
                f"{local_addrs}\n"
                f"    remote_addrs = {outside}\n"
                f"    proposals = {IKE_PROPOSALS}\n"
                "    keyingtries = 0\n"
                "    mobike = no\n"
                "    dpd_delay = 10s\n"
                "    local {\n"
                "      auth = psk\n"
                f"      id = {public}\n"
                "    }\n"
                "    remote {\n"
                "      auth = psk\n"
                f"      id = {outside}\n"
                "    }\n"
                "    children {\n"
                f"      tunnel{n} {{\n"
                "        local_ts = 0.0.0.0/0\n"
                "        remote_ts = 0.0.0.0/0\n"
                f"        esp_proposals = {ESP_PROPOSALS}\n"
                f"        if_id_in = {n}\n"
                f"        if_id_out = {n}\n"
                "        start_action = start\n"
                "        dpd_action = restart\n"
                "        close_action = start\n"
                "      }\n"
                "    }\n"
                "  }\n"
            )
        return text + "}\n"

    def swanctl_secrets(self) -> str:
        v = self.v
        text = f"{WRITTEN_BY}\nsecrets {{\n"
        for n in (1, 2):
            encoded = base64.b64encode(self.psk[n].encode("utf-8", "surrogateescape")).decode()
            text += (
                f"  ike-tunnel{n} {{\n"
                f"    id-1 = {v['VPN_SITE_PUBLIC_ADDRESS']}\n"
                f"    id-2 = {v[f'VPN_TUNNEL{n}_OUTSIDE_ADDRESS']}\n"
                f"    secret = 0s{encoded}\n"
                "  }\n"
            )
        return text + "}\n"

    def vpn_conf(self) -> str:
        return "".join(f"{key}={self.v[key]}\n" for key in CONF_KEYS)

    def render(self, path: str) -> str:
        if path == CHARON_CONF:
            return self.charon_conf()
        if path == SWANCTL_CONF:
            return self.swanctl_connections()
        if path == SWANCTL_SECRETS:
            return self.swanctl_secrets()
        return self.vpn_conf()

    @staticmethod
    def file_mode(path: str) -> int:
        return 0o644 if path == CHARON_CONF else 0o600

    def restart_pending(self) -> bool:
        return _readable(self.h, RESTART_PENDING)

    def write_set(self) -> None:
        """strongSwan's files and vpn.conf, which boot and the health check apply
        from now on, go in as one set so that a reboot after a failed run finds
        either all new or all old.

        Each changed file is written beside itself as <file>.new, which no
        include pattern matches, and only once all are written are they
        renamed into place, so a failed write leaves every one as it was. Each
        one being replaced is first copied beside itself as <file>.old, so a
        failed rename, which within one filesystem is close to impossible, puts
        back the files renamed before it, removes those it created, and leaves
        the set as it was. The restart marker cannot cover that case, since a
        reboot clears it and strongSwan then loads the files as they stand. A
        file whose mode or owner alone drifted is written again without a
        restart.
        """
        files = self.h.files
        staged: list[str] = []
        for path in STAGED_FILES:
            mode = self.file_mode(path)
            data = self.render(path)
            if file_state(self.h, mode, path, data) == "same":
                continue
            try:
                files.write(f"{path}.new", data, mode)
                if _readable(self.h, path):
                    files.copy(path, f"{path}.old", mode)
            except OSError:
                _remove_quietly(self.h, f"{path}.new", f"{path}.old")
                for earlier in staged:
                    _remove_quietly(self.h, f"{earlier}.new", f"{earlier}.old")
                raise Die(f"could not write {path}") from None
            staged.append(path)

        # A copy that cannot be removed is left for the next run's
        # remove_staged_copies; the error that matters is the rename.
        renamed: list[str] = []
        unmoved = ""
        for path in staged:
            if unmoved:
                _remove_quietly(self.h, f"{path}.new", f"{path}.old")
                continue
            try:
                files.rename(f"{path}.new", path)
                renamed.append(path)
            except OSError:
                unmoved = path
                _remove_quietly(self.h, f"{path}.new", f"{path}.old")
        if unmoved:
            unrestored: list[str] = []
            for path in renamed:
                try:
                    if _readable(self.h, f"{path}.old"):
                        files.rename(f"{path}.old", path)
                    else:
                        files.remove(path)
                except OSError:
                    unrestored.append(path)
            if unrestored:
                raise Die(
                    f"could not move {unmoved}.new into place, nor put back "
                    f"{' '.join(unrestored)}; re-run before a reboot"
                )
            raise Die(f"could not move {unmoved}.new into place; every file is as it was")
        for path in renamed:
            _remove_quietly(self.h, f"{path}.old")
            self.h.say(f"  wrote {path}")

    def provision(self) -> int:
        h = self.h
        if h.euid != 0:
            raise fail("root", "must run as root")

        # Before anything else is read: the checkout this script runs from, and
        # vpn.conf, which the health check reads under the VPN lock.
        node_mod.take_deploy_lock(self.node())
        self.take_vpn_lock(wait=True)

        self.read_inputs()
        self.read_keys()
        self.install_packages()
        self.check_host()

        # The outside addresses a previous run admitted, whose rules go if they
        # changed: those vpn.conf names and any other whose rules carry this
        # script's comment, so an address a stopped run admitted goes too
        # though vpn.conf never recorded it.
        previous_outside = self.admitted_addresses()

        # --- 2. strongSwan's configuration, rendered ------------------------
        # Compared with what is installed here, and written only in section 4,
        # once the firewall and the host network are applied.
        for directory in ("/etc/fil-one", "/etc/swanctl/conf.d", "/etc/strongswan.d"):
            h.files.install_dir(directory, 0o755)
        h.files.install_dir("/run/fil-one", 0o700)
        h.files.install_dir(SECRETS_DIR, 0o700)
        self.remove_staged_copies()

        # A changed file means a restart. The marker records it before anything
        # on the host changes, so a run that stops on the way leaves the
        # restart to the next.
        for path in STRONGSWAN_FILES:
            if file_state(h, self.file_mode(path), path, self.render(path)) == "content":
                try:
                    h.files.write(RESTART_PENDING, "", 0o600)
                except OSError:
                    raise Die(f"could not write {RESTART_PENDING}") from None
                break

        # --- 3. Firewall ------------------------------------------------------
        current = (self.v["VPN_TUNNEL1_OUTSIDE_ADDRESS"], self.v["VPN_TUNNEL2_OUTSIDE_ADDRESS"])
        for old in previous_outside:
            if ipv4_to_int(old) is None or old in current:
                continue
            self.ufw_rule("delete", "proto", "udp", "from", old, "to", "any", "port", "500,4500")
            self.ufw_rule("delete", "proto", "esp", "from", old, "to", "any")
        for n, outside in enumerate(current, start=1):
            comment = ("comment", f"filone-vpn tunnel {n}")
            self.ufw_rule(
                "allow", "proto", "udp", "from", outside, "to", "any", "port", "500,4500", *comment
            )
            self.ufw_rule("allow", "proto", "esp", "from", outside, "to", "any", *comment)

        # --- 4. Host network --------------------------------------------------
        self.bring_up()
        self.write_set()
        self.psk.clear()

        # The routes boot and the health check no longer own.
        self.remove_vpn_routes(self.v["VPN_VPC_CIDR"])

        # --- 5. Units and strongSwan ----------------------------------------
        node_mod.sync_systemd_units(h, self.checkout)

        active = ("systemctl", "is-active", "--quiet", STRONGSWAN_UNIT)
        if self.restart_pending() or not self.run(*active, stdout=PASS, stderr=PASS).ok:
            h.say(f"  restarting {STRONGSWAN_UNIT}")
            enabled = ("systemctl", "is-enabled", "--quiet", STRONGSWAN_UNIT)
            if not self.run(*enabled, stdout=PASS, stderr=PASS).ok:
                enable = self.run(
                    "systemctl", "enable", STRONGSWAN_UNIT, stdout=DEVNULL, stderr=PASS
                )
                if not enable.ok:
                    raise Exit(enable.status)
            restart = ("systemctl", "restart", STRONGSWAN_UNIT)
            if not self.run(*restart, stdout=PASS, stderr=PASS).ok:
                raise Die(f"{STRONGSWAN_UNIT} did not start")

        # charon answers on its vici socket once it is up; then it must offer
        # what central pins, which only the openssl and gcm plugins provide.
        algorithms = ""
        for _ in range(20):
            result = self.run("swanctl", "--list-algs", stderr=DEVNULL)
            algorithms = result.out
            if result.ok:
                break
            h.sleep(0.5)
        if not algorithms:
            raise Die("charon did not answer on its vici socket")
        for algorithm in ("AES_GCM_16", "PRF_HMAC_SHA2_384", "ECP_384", "ECP_521"):
            if f"{algorithm}[" not in algorithms:
                raise Die(
                    f"charon offers no {algorithm}. Install libstrongswan-standard-plugins "
                    "(Debian 12, Ubuntu 24.04)"
                )
        connections = self.run("swanctl", "--list-conns", stderr=PASS)
        if not connections.ok:
            raise Die("could not list charon's connections")
        for n in (1, 2):
            if not re.search(rf"^tunnel{n}: ", connections.out, re.MULTILINE):
                raise Die(
                    f"charon did not load both tunnels from {SWANCTL_CONF}; "
                    f"'journalctl -u {STRONGSWAN_UNIT}' says why"
                )
        # charon runs the configuration on disk, so the marker goes. Any failed
        # check above has already stopped the run with the marker in place.
        if self.restart_pending():
            _remove_quietly(h, RESTART_PENDING)

        # The boot unit's 'up' takes the VPN lock, and the enable below starts it.
        self.release_vpn_lock()

        for unit in (BOOT_UNIT, HEALTH_TIMER):
            if self.run("systemctl", "is-enabled", "--quiet", unit, stdout=PASS, stderr=PASS).ok:
                continue
            h.say(f"  enabling {unit}")
            enable = ("systemctl", "enable", "--now", unit)
            if not self.run(*enable, stdout=DEVNULL, stderr=PASS).ok:
                raise Die(f"could not enable {unit}")

        h.say(
            "VPN provisioned. The tunnels come up as AWS answers; check them with:",
            f"  scripts/host/{SCRIPT} status",
        )
        return 0


def default_checkout() -> str:
    """The checkout this file is in, as the bash script found its own."""
    return str(Path(__file__).resolve().parents[4])


def main(h: Host, argv: list[str], checkout: str | None = None) -> int:
    vpn = Vpn(h, checkout if checkout is not None else default_checkout())
    try:
        return _main(vpn, argv)
    except Exit as error:
        return error.status


def _main(vpn: Vpn, argv: list[str]) -> int:
    h = vpn.h
    command = argv[0] if argv else ""
    if command in ("up", "health", "status", "down"):
        if h.euid != 0:
            raise Die("must run as root")
        if command == "up":
            vpn.take_vpn_lock(wait=True)
            vpn.load_conf()
            vpn.bring_up()
            return 0
        if command == "health":
            if not vpn.take_vpn_lock(wait=False):
                h.say(f"a provisioning run holds {VPN_LOCK_FILE}; skipping this check")
                return 0
            vpn.load_conf()
            return vpn.health()
        if command == "status":
            vpn.load_conf()
            return vpn.status()
        node_mod.take_deploy_lock(vpn.node())
        vpn.take_vpn_lock(wait=True)
        vpn.down()
        return 0
    if command in ("-h", "--help"):
        h.write_out(HELP)
        return 0
    if command:
        raise Die(f"unknown command '{command}'; expected up, health, status, down or nothing")
    return vpn.provision()
