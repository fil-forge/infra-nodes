"""What setup-vpn.testlib.sh provided the setup-vpn tests, in process.

The script runs as root against the host's network stack, so here it runs
against VpnRunner, which answers ip, nft, ufw, swanctl, systemctl, sysctl,
ping, docker, dpkg-query and apt-get from Python state the way the bash stubs
answered from files: links with their type, if_id, mtu, up flag and
addresses; the main routing table, one route a line; UFW's rules and their
comments; the SAs that are up and the interfaces that answer pings; units
enabled and active; Docker's networks; OpenBao's values. Files live under the
case's temporary root, and VpnFiles logs every write, rename and removal and
fails one when asked, as the install and mv stubs did. Every call goes into
one log, in the order made, with the lines the bash stubs logged, so the
assertions read like the bash ones.

Nothing here reaches a real gateway, and nothing runs a real command.
"""

from __future__ import annotations

import base64
import fcntl
import os
import re
from dataclasses import dataclass, field

from fakes import Call, FakeClock, FakeRunner, make_host

from filone.scripts import setup_vpn
from filone.system import Die, Files, Locks, Result

# Documentation addresses (RFC 5737) for anything public, link-local /30s for
# the inside addresses, and private ranges no real configuration uses.
PUBLIC = "192.0.2.10"
TUNNEL1 = "198.51.100.1"
TUNNEL2 = "198.51.100.2"
TUNNEL3 = "198.51.100.3"
TUNNEL4 = "198.51.100.4"
INSIDE1_LOCAL = "169.254.200.2/30"
INSIDE1_REMOTE = "169.254.200.1"
INSIDE2_LOCAL = "169.254.200.6/30"
INSIDE2_REMOTE = "169.254.200.5"
# The VPC side central's VPN document states, which the script pins.
VPC = "10.20.192.0/18"
OTHER_VPC = "10.99.0.0/18"
SITE = "10.98.0.7"
CONTAINERS = "172.31.0.0/16"
# Two keys shaped like AWS's, made up for the test.
PSK1_VALUE = "test_key.one_K9f2Lq7"
PSK2_VALUE = "test_key.two_X3m8Rv1"

SWAN = "/etc/swanctl/conf.d/filone-vpn.conf"
SECRETS = "/etc/swanctl/conf.d/filone-vpn-secrets.conf"
NFT = "/run/fil-one/vpn-nftables.conf"
VPN_CONF = "/etc/fil-one/vpn.conf"
MARKER = "/run/fil-one/vpn-restart-pending"
CHARON = "/etc/strongswan.d/zz-filone-vpn.conf"
TUNNELS = '{ "filone-tun1", "filone-tun2" }'
CHECKOUT = "/opt/fil-one"
DEPLOY_LOCK = "/run/fil-one/deploy.lock"
VPN_LOCK = "/run/fil-one/vpn.lock"
GOOD_ALGS = (
    "aead:\n  AES_GCM_16[gcm]\nprf:\n  PRF_HMAC_SHA2_384[openssl]\n"
    "ke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n"
)
NO_GCM_ALGS = "prf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n"

# Anything that would change the host, as the log records it.
CHANGES = (
    r"^(.*apt-get install|install -m|ip (link (add|set|del)|addr (add|flush)|route replace)"
    r"|nft -f|sysctl -q|ufw-change|systemctl (restart|start|stop|enable|disable|daemon-reload)"
    r"|rm .*/etc/)"
)
# The files the moved paths of the bash test covered. The lock files are not
# among them: the bash test kept its locks outside its root.
MOVED = ("/etc/", "/run/", "/mnt/", "/var/lib/", "/root/")
LOCKS = (DEPLOY_LOCK, VPN_LOCK)


@dataclass
class Link:
    type: str
    if_id: str = ""
    mtu: str = "1500"
    up: bool = False
    addrs: list[str] = field(default_factory=list)


def _int(address: str) -> int:
    a, b, c, d = (int(x) for x in address.split("."))
    return (a << 24) + (b << 16) + (c << 8) + d


class VpnRunner(FakeRunner):
    """The bash test's stubs, on Python state. See the module docstring."""

    def __init__(self, root: str, log: list[str]) -> None:
        super().__init__()
        self.root = root
        self.log = log
        self.links: dict[str, Link] = {}
        self.routes: list[str] = []
        self.eth0_address = f"{PUBLIC}/24"
        self.nft_loaded = False
        self.nft_refuses = False
        self.ufw_rules: list[str] = []
        self.ufw_comments: list[str] = []
        self.ufw_status = (
            "Status: active\nLogging: on (low)\n"
            "Default: deny (incoming), allow (outgoing), deny (routed)\n"
        )
        self.ufw_delete_fails = False
        self.sa_up: set[str] = set()
        self.pings: set[str] = set()
        self.sysctl: dict[str, str] = {}
        self.enabled: set[str] = set()
        self.active: set[str] = set()
        self.no_strongswan = False
        self.restart_fails = False
        self.docker_networks: dict[str, str] = {
            "filone": f"{CONTAINERS} \n",
            # Docker's default bridge, a network the script does not route.
            "bridge": "172.17.0.0/16 \n",
        }
        self.bao: dict[str, str] = {}
        self.algs = GOOD_ALGS
        self.conns = ["tunnel1", "tunnel2"]
        self.packages = [
            "charon-systemd",
            "strongswan-swanctl",
            "libstrongswan-standard-plugins",
            "nftables",
        ]
        self.apt_fails = False

    def handle(self, call: Call):
        line = call.line.replace(self.root, "")
        if call.name == "apt-get":
            line = f"DEBIAN_FRONTEND={call.env.get('DEBIAN_FRONTEND', '')} {line}"
        if call.name not in ("dpkg-query", "sh"):
            self.log.append(line)
        return super().handle(call)

    # --- ip -------------------------------------------------------------------

    def _show_link(self, name: str, details: bool) -> Result:
        link = self.links.get(name)
        if link is None:
            return Result(1, "", f'Device "{name}" does not exist.\n')
        flags = "NOARP,UP,LOWER_UP" if link.up else "NOARP"
        line = f"7: {name}: <{flags}> mtu {link.mtu} qdisc noqueue state UNKNOWN"
        if details:
            if link.type == "xfrm":
                line += (
                    " \\    link/none promiscuity 0"
                    f" \\    xfrm if_id 0x{link.if_id} addrgenmode none"
                )
            elif link.type == "dummy":
                line += " \\    link/ether promiscuity 0 \\    dummy addrgenmode eui64"
        return Result(0, line + "\n")

    def _show_addrs(self, name: str) -> str:
        link = self.links.get(name)
        if link is None:
            return ""
        return "".join(
            f"7: {name}    inet {a} scope global {name}\\       valid_lft forever\n"
            for a in link.addrs
        )

    def cmd_ip(self, call: Call) -> Result | int | str | None:
        args = list(call.argv[1:])
        details = False
        if args and args[0] == "-d":
            details = True
            args.pop(0)
        if args and args[0] == "-4":
            args.pop(0)
        if args and args[0] == "-o":
            args.pop(0)
        a = [*args, "", "", "", "", "", "", "", "", ""]
        verb = f"{a[0]} {a[1]}"
        if verb == "route show":
            default = "default via 192.0.2.1 dev eth0 proto static \n"
            if a[2] == "default":
                return default
            if not a[2]:
                return default + "".join(f"{r} \n" for r in self.routes)
            if a[2] == "exact":
                out = ""
                for r in self.routes:
                    f = r.split()
                    if (f and f[0] == a[3]) or (
                        len(f) > 1 and f[0] == "unreachable" and f[1] == a[3]
                    ):
                        out += f"{r} \n"
                return out
            if a[2] == "root":
                base = _int(a[3].split("/")[0])
                bits = int(a[3].split("/")[1])
                out = ""
                for r in self.routes:
                    if not r:
                        continue
                    dest = r.split(" ")[0]
                    if dest == "unreachable":
                        dest = r[len("unreachable ") :].split(" ")[0]
                    if "/" not in dest:
                        dest += "/32"
                    if int(dest.split("/")[1]) < bits:
                        continue
                    address = _int(dest.split("/")[0])
                    if base <= address < base + (1 << (32 - bits)):
                        out += f"{r} \n"
                return out
            return 2
        if verb == "route replace":
            if a[2] == "unreachable":
                self.routes = [r for r in self.routes if not r.startswith(f"unreachable {a[3]} ")]
                self.routes.append(f"unreachable {a[3]} metric {a[5]}")
            else:
                self.routes = [r for r in self.routes if not r.startswith(f"{a[2]} dev ")]
                self.routes.append(f"{a[2]} dev {a[4]} scope link src {a[6]}")
            return 0
        if verb == "route del":
            prefix = f"unreachable {a[3]} " if a[2] == "unreachable" else f"{a[2]} dev {a[4]} "
            if not any(r.startswith(prefix) for r in self.routes):
                return Result(2, "", "RTNETLINK answers: No such process\n")
            self.routes = [r for r in self.routes if not r.startswith(prefix)]
            return 0
        if verb == "link show":
            return self._show_link(a[3], details)
        if verb == "link add":
            self.links[a[2]] = Link(type=a[4], if_id=a[8] if a[4] == "xfrm" else "")
            return 0
        if verb == "link set":
            link = self.links[a[3]]
            rest = args[4:]
            i = 0
            while i < len(rest):
                if rest[i] == "mtu":
                    link.mtu = rest[i + 1]
                    i += 1
                elif rest[i] == "up":
                    link.up = True
                i += 1
            return 0
        if verb == "link del":
            if a[3] not in self.links:
                return 1
            del self.links[a[3]]
            return 0
        if verb == "addr show":
            if a[2] == "dev":
                return self._show_addrs(a[3])
            out = f"2: eth0    inet {self.eth0_address} brd + scope global eth0\n"
            return out + "".join(self._show_addrs(name) for name in sorted(self.links))
        if verb == "addr flush":
            self.links[a[3]].addrs = []
            return 0
        if verb == "addr add":
            self.links.setdefault(a[4], Link(type="")).addrs.append(a[2])
            return 0
        return Result(2, "", f"ip stub: unexpected {' '.join(call.argv[1:])}\n")

    # --- nft, ufw -------------------------------------------------------------

    def cmd_nft(self, call: Call) -> int:
        verb = call.argv[1]
        if verb == "list":
            return 0 if self.nft_loaded else 1
        if verb == "delete":
            if not self.nft_loaded:
                return 1
            self.nft_loaded = False
            return 0
        # Like nft, refuses a ruleset file that is not there, and any ruleset
        # while nft_refuses is set.
        if verb == "-f":
            if not os.path.isfile(call.argv[2]) or self.nft_refuses:
                return 1
            self.nft_loaded = True
            return 0
        return 2

    def cmd_ufw(self, call: Call) -> Result | str:
        args = list(call.argv[1:])
        if args[0] == "status":
            out = self.ufw_status
            for rule in self.ufw_rules:
                if not rule:
                    continue
                match = re.match(r".* from ([^ ]*) .*", rule)
                source = match.group(1) if match else rule
                comment = next(
                    (c.rsplit("|", 1)[1] for c in self.ufw_comments if f"{rule}|" in c), ""
                )
                out += f"Anywhere ALLOW IN {source}{f' # {comment}' if comment else ''}\n"
            return out
        if args[0] == "allow":
            words = " ".join(args[1:])
            rule = re.sub(r" comment .*", "", words, count=1)
            if rule in self.ufw_rules:
                return "Skipping adding existing rule\n"
            self.ufw_rules.append(rule)
            if " comment " in words:
                self.ufw_comments.append(f"{rule}|{words.rsplit(' comment ', 1)[1]}")
            self.log.append(f"ufw-change allow {rule}")
            return "Rule added\n"
        if args[0] == "delete":
            rule = " ".join(args[2:])
            if self.ufw_delete_fails:
                return Result(1, "", "ERROR: problem running iptables\n")
            if rule in self.ufw_rules:
                self.ufw_rules = [r for r in self.ufw_rules if r != rule]
                self.log.append(f"ufw-change delete {rule}")
                return "Rule deleted\n"
            return "Could not delete non-existent rule\n"
        return ""

    # --- strongSwan, ping, sysctl, systemctl -----------------------------------

    def cmd_swanctl(self, call: Call) -> str:
        if call.argv[1] == "--list-sas":
            name = call.argv[3]
            n = name.removeprefix("tunnel")
            if n not in self.sa_up:
                return ""
            return (
                f"{name}: #{n}, ESTABLISHED, IKEv2, 0123456789abcdef_i* fedcba9876543210_r\n"
                "  AES_GCM_16-256/PRF_HMAC_SHA2_384/ECP_384\n"
                f"  {name}: #{n}, reqid {n}, INSTALLED, TUNNEL, ESP:AES_GCM_16-256/ECP_384\n"
            )
        if call.argv[1] == "--list-algs":
            return self.algs
        if call.argv[1] == "--list-conns":
            return "".join(f"{c}: IKEv2, no reauthentication\n" for c in self.conns)
        return ""

    def cmd_ping(self, call: Call) -> int:
        argv = call.argv
        dev = argv[argv.index("-I") + 1] if "-I" in argv else ""
        return 0 if dev in self.pings else 1

    def cmd_sysctl(self, call: Call) -> str | int:
        if call.argv[1] == "-n":
            return self.sysctl.get(call.argv[2], "1") + "\n"
        if call.argv[1] == "-q":
            name, _, value = call.argv[3].partition("=")
            self.sysctl[name] = value
        return 0

    def cmd_systemctl(self, call: Call) -> Result | str | int:
        args = [*call.argv[1:], "", "", ""]
        verb = args[0]
        if verb == "show":
            return "" if self.no_strongswan else "loaded\n"
        if verb == "is-active":
            quiet = args[1] == "--quiet"
            unit = args[2] if quiet else args[1]
            if unit in self.active:
                return Result(0, "" if quiet else "active\n")
            return Result(3, "" if quiet else "inactive\n")
        if verb == "is-enabled":
            return 0 if args[2] in self.enabled else 1
        if verb == "enable":
            if args[1] == "--now":
                self.enabled.add(args[2])
                self.active.add(args[2])
            else:
                self.enabled.add(args[1])
        elif verb == "disable":
            if args[1] == "--now":
                self.enabled.discard(args[2])
                self.active.discard(args[2])
            else:
                self.enabled.discard(args[1])
        elif verb == "stop":
            self.active.discard(args[1])
        elif verb == "restart":
            # A restart that fails leaves the unit as it was.
            if self.restart_fails:
                return 1
            self.active.add(args[1])
        return 0

    # --- docker, packages -----------------------------------------------------

    def cmd_docker(self, call: Call) -> Result | str | int:
        argv = call.argv
        if argv[1] == "exec":
            # bao kv get -mount=filone -field=<field> <path>
            fields = [a.removeprefix("-field=") for a in argv if a.startswith("-field=")]
            key = f"{argv[-1]}-{fields[-1] if fields else ''}"
            return self.bao.get(key, 2)
        if argv[1:3] == ("network", "ls"):
            return "".join(f"{name}\n" for name in sorted(self.docker_networks))
        if len(argv) > 4 and argv[4].startswith("{{.Name}} "):
            out = ""
            for network in argv[5:]:
                if network not in self.docker_networks:
                    return Result(1, out)
                out += f"{network} {self.docker_networks[network]}"
            return out
        network = argv[-1]
        if network not in self.docker_networks:
            return 1
        return self.docker_networks[network]

    def cmd_dpkg_query(self, call: Call) -> Result:
        package = call.argv[-1]
        if package not in self.packages:
            return Result(1, "", f"dpkg-query: no packages found matching {package}\n")
        return Result(0, "install ok installed")

    def cmd_apt_get(self, call: Call) -> Result | int:
        if call.argv[1] == "update":
            return 0
        if self.apt_fails:
            return Result(100, "", "E: Unable to locate package\n")
        self.packages += [a for a in call.argv[1:] if not a.startswith("-") and a != "install"]
        return 0


class VpnFiles(Files):
    """Files under the case's root that log each write, rename and removal.

    A write to the path in install_fails, or to that path with a suffix (the
    copy written beside it), fails, as does a rename onto the path in
    mv_fails. owner_drifted holds paths whose owner reads as another user's
    until they are written again.
    """

    def __init__(self, root: str, log: list[str]) -> None:
        super().__init__(root, owner=(os.getuid(), os.getgid()))
        self.log = log
        self.install_fails: str | None = None
        self.mv_fails: str | None = None
        self.owner_drifted: set[str] = set()

    def _node(self, path: str) -> str:
        return path.removeprefix(self.root) if path.startswith(self.root + "/") else path

    def write(self, path: str, data: str | bytes, mode: int = 0o644) -> None:
        node = self._node(path)
        self.log.append(f"install -m 0{mode:o} {node}")
        if self.install_fails and node.startswith(self.install_fails):
            raise OSError(28, "No space left on device")
        super().write(path, data, mode)
        self.owner_drifted.discard(node)

    def rename(self, source: str, destination: str) -> None:
        self.log.append(f"mv -f {self._node(source)} {self._node(destination)}")
        if self.mv_fails == self._node(destination):
            raise OSError(5, "Input/output error")
        super().rename(source, destination)
        self.owner_drifted.discard(self._node(destination))

    def remove(self, path: str) -> None:
        self.log.append(f"rm -f {self._node(path)}")
        super().remove(path)


class RecordingLocks(Locks):
    """Locks that log each take as `flock` lines did: the file and the wait."""

    log: list[str]

    def take(self, path: str, wait: float | None) -> bool:
        self.log.append(f"lock {path} {wait:g}" if wait is not None else f"lock {path}")
        return super().take(path, wait)


class Case:
    """One case: a root, the stubs' state, the inputs, and the last run's output."""

    def __init__(self, root: str, monkeypatch) -> None:
        self.root = root
        self.log: list[str] = []
        self.runner = VpnRunner(root, self.log)
        self.files = VpnFiles(root, self.log)
        self.clock = FakeClock()
        self.euid = 0
        self.status = 0
        self.stdout = ""
        self.stderr = ""
        self.all_output = ""
        self.held: list[int] = []
        files = self.files
        real_owner = setup_vpn.file_owner
        monkeypatch.setattr(
            setup_vpn,
            "file_owner",
            lambda h, path: (1000, 0) if path in files.owner_drifted else real_owner(h, path),
        )
        # The node's own directories, and the checkout's VPN units.
        for directory in ("/etc/systemd/system", f"{CHECKOUT}/systemd", "/keys"):
            files.make_dirs(directory)
        for unit in ("filone-vpn.service", "filone-vpn-health.service", "filone-vpn-health.timer"):
            files.write(f"{CHECKOUT}/systemd/{unit}", f"# {unit}\n")
        files.write("/keys/psk1", f"{PSK1_VALUE}\n", 0o600)
        files.write("/keys/psk2", f"{PSK2_VALUE}\n", 0o600)
        self.log.clear()
        self.inputs: dict[str, str] = {
            "VPN_SITE_PUBLIC_ADDRESS": PUBLIC,
            "VPN_BEHIND_NAT": "false",
            "VPN_SITE_PRIVATE_ADDRESS": f"{SITE}/32",
            "VPN_TUNNEL1_OUTSIDE_ADDRESS": TUNNEL1,
            "VPN_TUNNEL1_INSIDE_LOCAL": INSIDE1_LOCAL,
            "VPN_TUNNEL1_INSIDE_REMOTE": INSIDE1_REMOTE,
            "VPN_TUNNEL2_OUTSIDE_ADDRESS": TUNNEL2,
            "VPN_TUNNEL2_INSIDE_LOCAL": INSIDE2_LOCAL,
            "VPN_TUNNEL2_INSIDE_REMOTE": INSIDE2_REMOTE,
            "VPN_PSK_SOURCE": "files",
            "VPN_TUNNEL1_PSK_FILE": "/keys/psk1",
            "VPN_TUNNEL2_PSK_FILE": "/keys/psk2",
        }

    # --- Running --------------------------------------------------------------

    def set_input(self, name: str, value: str | None = None) -> None:
        """Replace one input, or with no value drop it."""
        self.inputs.pop(name, None)
        if value is not None:
            self.inputs[name] = value

    def run(self, *argv: str) -> int:
        """Run the script with only the inputs, plus any arguments, as root
        unless euid says otherwise. A Die prints as the entry point prints it."""
        env = {"PATH": "/usr/bin:/bin", **self.inputs}
        h, output = make_host(
            self.root,
            runner=self.runner,
            files=self.files,
            env=env,
            clock=self.clock,
            euid=self.euid,
        )
        locks = RecordingLocks(self.files, self.runner, self.clock, self.clock.sleep)
        locks.log = self.log
        h.locks = locks
        try:
            self.status = setup_vpn.main(h, list(argv), checkout=CHECKOUT)
        except Die as error:
            h.err.write(f"ERROR: {error.message}\n")
            self.status = error.status
        finally:
            locks.release_all()
        self.stdout = output.stdout.getvalue()
        self.stderr = output.stderr.getvalue()
        self.all_output += output.getvalue()
        return self.status

    def hold_lock(self, path: str) -> None:
        """Hold a lock as another process would, so the script's take finds it held."""
        self.files.make_dirs(os.path.dirname(path))
        fd = os.open(self.files.path(path), os.O_WRONLY | os.O_CREAT, 0o644)
        fcntl.flock(fd, fcntl.LOCK_EX)
        self.held.append(fd)

    def release_held(self) -> None:
        for fd in self.held:
            os.close(fd)
        self.held.clear()

    def put(self, path: str, data: str, mode: int = 0o644) -> None:
        """Write a file as the test's own setup, outside the call log."""
        Files.write(self.files, path, data, mode)

    def put_copy(self, source: str, destination: str, mode: int = 0o600) -> None:
        self.put(destination, self.files.read_text(source), mode)

    def clear_calls(self) -> None:
        self.log.clear()

    # --- Assertions -------------------------------------------------------------

    def called(self, pattern: str) -> bool:
        return any(re.search(pattern, line) for line in self.log)

    def not_called(self, pattern: str) -> bool:
        return not self.called(pattern)

    def succeeded(self) -> bool:
        return self.status == 0

    def failed(self) -> bool:
        return self.status != 0

    def said(self, text: str) -> bool:
        return text in self.stderr

    def printed(self, text: str) -> bool:
        return text in self.stdout

    def read(self, path: str) -> str:
        return self.files.read_or(path)

    def in_file(self, path: str, text: str) -> bool:
        return self.files.exists(path) and text in self.read(path)

    def never_output(self, text: str) -> bool:
        return text not in self.all_output

    def ufw_rules_only_for_tunnels(self) -> bool:
        """Every UFW rule added names one of the two tunnel addresses."""
        return all(
            re.search(f"from ({TUNNEL1}|{TUNNEL2}) ", line)
            for line in self.log
            if line.startswith("ufw-change")
        )

    def root_files(self, moved_only: bool = True) -> dict[str, tuple[int, bytes]]:
        """Every file under the moved paths, with its mode and contents."""
        found: dict[str, tuple[int, bytes]] = {}
        for directory, _, names in os.walk(self.root):
            for name in names:
                path = os.path.join(directory, name)[len(self.root) :]
                if moved_only and (not path.startswith(MOVED) or path in LOCKS):
                    continue
                with open(os.path.join(directory, name), "rb") as handle:
                    found[path] = (os.stat(os.path.join(directory, name)).st_mode, handle.read())
        return found

    def root_empty(self) -> bool:
        """No file under the moved paths. Directories may exist: the locks'
        directory is created before the checks run."""
        return not self.root_files()

    def find(self, *suffixes: str) -> list[str]:
        return [path for path in self.root_files(False) if path.endswith(suffixes)]

    def tmp_empty(self) -> bool:
        """No temporary copy left anywhere under the root."""
        return not [p for p in self.root_files(False) if os.path.basename(p).startswith(".")]

    def route_is(self, n: int) -> bool:
        return f"{VPC} dev filone-tun{n} scope link src {SITE}" in self.runner.routes

    def fallback_present(self) -> bool:
        return f"unreachable {VPC} metric 4294967295" in self.runner.routes

    def nft_chain(self, name: str) -> list[str]:
        lines: list[str] = []
        on = False
        for line in self.read(NFT).split("\n"):
            fields = line.split()
            if fields[:2] == ["chain", name]:
                on = True
            if on:
                lines.append(line)
                if fields[:1] == ["}"]:
                    break
        return lines

    def chain_has(self, name: str, rule: str) -> bool:
        return f"    {rule}" in self.nft_chain(name)

    def changed_nothing(self) -> bool:
        return self.not_called(CHANGES) and self.root_empty()

    def key_never_shown(self) -> bool:
        """Neither key, nor its base64, in anything printed or in any command's
        argv or environment."""
        keys = [PSK1_VALUE, PSK2_VALUE] + [
            base64.b64encode(k.encode()).decode() for k in (PSK1_VALUE, PSK2_VALUE)
        ]
        seen = self.all_output + "\n".join(self.log)
        seen += "\n".join(" ".join(c.argv) + repr(c.env) for c in self.runner.calls)
        return not any(key in seen for key in keys)

    def expect_input_failure(self, check: str, text: str) -> None:
        self.run()
        assert self.failed(), "exits non-zero"
        assert self.said(f"check '{check}' failed"), f"names the check '{check}'"
        assert self.said(text), f"says '{text}'"
        assert self.changed_nothing(), "changes nothing"
        assert self.key_never_shown(), "never shows a key"


def b64(value: str) -> str:
    return base64.b64encode(value.encode()).decode()
