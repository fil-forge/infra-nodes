"""import_firewall: the import service's nftables table, case for case with
import-firewall.test.sh.

nft is a FakeRunner method: the loaded table is a copy of the last file
`nft -f` read, and `nft list table` prints it. Every case starts from a fresh
root, and runs the script as many times as the bash case did.
"""

from __future__ import annotations

import os
import re
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, make_host

from filone.scripts import import_firewall
from filone.system import Die, Files, Result

# Documentation addresses (RFC 5737).
CLIENT1 = "192.0.2.21"
CLIENT2 = "198.51.100.0/28"
CLIENT3 = "203.0.113.9"

CLIENTS_FILE = "/etc/fil-one/import-clients"
RULESET = "/run/fil-one/import-nftables.conf"
DROP = "    ct direction original ct status dnat tcp dport 8443 ip saddr != @clients drop"
NODES = Path(__file__).resolve().parents[3] / "nodes"


class Nft(FakeRunner):
    """nft as the bash stub answered it; ufw and iptables only log."""

    def __init__(self) -> None:
        super().__init__()
        self.loaded: str | None = None
        self.refuses = False

    def cmd_nft(self, call: Call) -> Result:
        args = call.argv[1:]
        if args[:1] == ("list",):
            if args != ("list", "table", "ip", "filone_import"):
                return Result(2)
            if self.loaded is None:
                return Result(1, "", "Error: No such file or directory\n")
            return Result(0, self.loaded)
        if args[:1] == ("-f",):
            if self.refuses:
                return Result(1, "", "Error: syntax error\n")
            if not os.path.isfile(args[1]):
                return Result(1)
            self.loaded = Path(args[1]).read_text()
            return Result(0)
        return Result(2)


class Case:
    def __init__(self, root: str) -> None:
        self.root = root
        self.files = Files(root, owner=(os.getuid(), os.getgid()))
        self.files.make_dirs("/etc/fil-one")
        self.files.make_dirs("/run/fil-one/secrets")
        self.nft = Nft()
        self.uid = 0
        self.status = 0
        self.stdout = ""
        self.stderr = ""

    def clients(self, *lines: str) -> None:
        """The host-local client list."""
        self.files.write(CLIENTS_FILE, "".join(f"{line}\n" for line in lines))

    def run(self, *argv: str) -> None:
        h, output = make_host(self.root, runner=self.nft, files=self.files, euid=self.uid)
        try:
            self.status = import_firewall.main(h, list(argv))
        except Die as error:
            h.warn(f"ERROR: {error.message}")
            self.status = error.status
        self.stdout = output.stdout.getvalue()
        self.stderr = output.stderr.getvalue()

    # --- Assertions ----------------------------------------------------------

    def failed(self) -> bool:
        return self.status != 0

    def succeeded(self) -> bool:
        return self.status == 0

    def said(self, text: str) -> bool:
        return text in self.stderr

    def printed(self, text: str) -> bool:
        return text in self.stdout

    def not_printed_line(self, line: str) -> bool:
        return line not in self.stdout.split("\n")

    def loads(self) -> int:
        return sum(1 for call in self.nft.calls if call.argv[:2] == ("nft", "-f"))

    def loaded_has(self, line: str) -> bool:
        return self.nft.loaded is not None and line in self.nft.loaded.split("\n")

    def loaded_lacks(self, text: str) -> bool:
        return self.nft.loaded is None or text not in self.nft.loaded

    def ruleset(self) -> str:
        return self.files.read_text(RULESET)

    def ruleset_has(self, line: str) -> bool:
        return line in self.ruleset().split("\n")

    def no_ruleset(self) -> bool:
        return not self.files.exists(RULESET)

    def nothing_loaded(self) -> bool:
        return self.nft.loaded is None

    def only_own_table(self) -> bool:
        """Every table the ruleset names is the script's own, and no other
        firewall tool is ever called."""
        lines = self.ruleset().split("\n")
        tables = [line for line in lines if re.match(r" *table ", line)]
        removals = [line for line in lines if re.search("delete|flush", line)]
        nft_lines = [call.line for call in self.nft.calls if call.name == "nft"]
        own_calls = {"nft list table ip filone_import", f"nft -f {self.files.path(RULESET)}"}
        return (
            all(re.fullmatch(r" *table ip filone_import( \{)?", line) for line in tables)
            and all(line == "delete table ip filone_import" for line in removals)
            and not any(
                call.name in ("ufw", "iptables", "ip6tables", "iptables-nft")
                for call in self.nft.calls
            )
            and all(line in own_calls for line in nft_lines)
        )

    def tmp_empty(self) -> bool:
        """No temporary file left beside the ruleset or in the secrets directory."""
        return self.files.listdir("/run/fil-one") == [
            "import-nftables.conf",
            "secrets",
        ] and not self.files.listdir("/run/fil-one/secrets")

    # --- Changes to the loaded table, as nft commands by hand make them ------

    def flush_table(self) -> None:
        """What `nft flush table` leaves: the table, its set and its chain, with no rule."""
        self.nft.loaded = (
            "table ip filone_import {\n  set clients {\n    type ipv4_addr\n"
            "    flags interval\n  }\n  chain forward {\n"
            "    type filter hook forward priority filter - 10; policy accept;\n  }\n}\n"
        )

    def set_elements(self, elements: str | None = None) -> None:
        """What `nft flush set` or `nft add element` leaves: the set holding these
        elements, or none."""
        assert self.nft.loaded is not None
        lines = [
            line
            for line in self.nft.loaded.splitlines(keepends=True)
            if not line.startswith("    elements = ")
        ]
        if elements is not None:
            lines = [
                line + f"    elements = {{ {elements} }}\n"
                if line == "    flags interval\n"
                else line
                for line in lines
            ]
        self.nft.loaded = "".join(lines)

    def add_other_set(self, elements: str) -> None:
        """A set added to the table by hand after the clients set."""
        assert self.nft.loaded is not None
        self.nft.loaded = "".join(
            f"  set others {{\n    type ipv4_addr\n    elements = {{ {elements} }}\n  }}\n{line}"
            if line == "  chain forward {\n"
            else line
            for line in self.nft.loaded.splitlines(keepends=True)
        )

    def rename_set(self) -> None:
        assert self.nft.loaded is not None
        self.nft.loaded = "".join(
            "  set renamed {\n" if line == "  set clients {\n" else line
            for line in self.nft.loaded.splitlines(keepends=True)
        )

    def unload(self) -> None:
        self.nft.loaded = None


@pytest.fixture
def case(tmp_path):
    return Case(str(tmp_path))


# --- An empty or missing list ----------------------------------------------


def test_no_client_list(case):
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.said("closed to every address"), "says the port is closed to every address"
    assert case.loaded_has("table ip filone_import {"), "loads the table"
    assert case.loaded_has(DROP), "drops the service's port from everyone not listed"
    assert case.loaded_lacks("elements"), "lists no client"
    assert case.only_own_table(), "touches nothing but its own table"
    assert case.tmp_empty(), "leaves no temporary file"


def test_only_comments_and_blank_lines(case):
    case.clients("# the boxes that import", "", "   ", "# none yet")
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.said("closed to every address"), "says the port is closed to every address"
    assert case.loaded_lacks("elements"), "lists no client"
    assert case.loaded_has(DROP), "drops the service's port from everyone"


# --- A list ------------------------------------------------------------------


def test_two_clients(case):
    case.clients("# the clients", CLIENT1, f"  {CLIENT2}  ")
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loaded_has(f"    elements = {{ {CLIENT1}, {CLIENT2} }}"), "admits both"
    assert case.loaded_has(DROP), "drops everyone else"
    assert case.printed(f"{CLIENT1} {CLIENT2}"), "names them"
    assert (
        case.files.mode(RULESET) == 0o600
        and os.stat(case.files.path(RULESET)).st_uid == os.getuid()
    ), "writes the ruleset root-only"
    assert case.only_own_table(), "touches nothing but its own table"
    first = case.ruleset()

    case.run()
    assert case.succeeded(), "a second run succeeds"
    assert case.loads() == 1, "a second run loads nothing"
    assert case.ruleset() == first, "a second run leaves the ruleset as it was"
    assert case.printed("unchanged"), "a second run says it changed nothing"

    case.clients(CLIENT2, CLIENT3)
    case.run()
    assert case.succeeded(), "a changed list succeeds"
    assert case.loads() == 2, "a changed list loads again"
    assert case.loaded_lacks(CLIENT1), "the address taken off the list is no longer admitted"
    assert case.loaded_has(f"    elements = {{ {CLIENT2}, {CLIENT3} }}"), (
        "the remaining and the new one are"
    )
    assert case.ruleset_has("delete table ip filone_import"), "the old table goes in the same load"

    case.clients("# all removed")
    case.run()
    assert case.succeeded(), "emptying the list succeeds"
    assert case.loads() == 3, "emptying the list loads again"
    assert case.loaded_lacks("elements"), "emptying the list admits no one"
    assert case.said("closed to every address"), "emptying the list says the port is closed"


def test_table_gone_while_the_list_stayed(case):
    case.clients(CLIENT1)
    case.run()
    case.unload()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "loads the table again"
    assert case.loaded_has(f"    elements = {{ {CLIENT1} }}"), "with the same client"


def test_table_flushed_while_the_list_stayed(case):
    case.clients(CLIENT1)
    case.run()
    case.flush_table()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "loads the table again"
    assert case.loaded_has(DROP), "with the drop rule"
    assert case.loaded_has(f"    elements = {{ {CLIENT1} }}"), "and the same client"


def test_an_address_added_to_the_loaded_set_by_hand(case):
    case.clients(CLIENT1)
    case.run()
    case.set_elements(f"{CLIENT1}, {CLIENT3}")
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "loads the table again"
    assert case.loaded_has(f"    elements = {{ {CLIENT1} }}"), (
        "the added address is no longer admitted"
    )


def test_the_loaded_set_flushed_by_hand(case):
    case.clients(CLIENT1, CLIENT3)
    case.run()
    case.set_elements()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "loads the table again"
    assert case.loaded_has(f"    elements = {{ {CLIENT1}, {CLIENT3} }}"), (
        "the listed clients are admitted again"
    )


def test_the_loaded_set_as_nft_may_format_it(case):
    """nft lists a set in its own order, may print a network as a range, and
    wraps long element lists over several lines."""
    case.clients(CLIENT1, CLIENT2, CLIENT3)
    case.run()
    case.set_elements(f"{CLIENT3},\t198.51.100.0-198.51.100.15,\n\t\t\t     {CLIENT1}")
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 1, "loads nothing"
    assert case.printed("unchanged"), "says it changed nothing"
    case.run("status")
    assert case.succeeded(), "status succeeds"
    assert case.printed(
        f"admitted to the import service's port: {CLIENT3} 198.51.100.0-198.51.100.15 {CLIENT1}"
    ), "status names what the loaded set holds"


def test_the_loaded_set_changed_by_hand_another_set_holding_the_list(case):
    case.clients(CLIENT1)
    case.run()
    case.set_elements(CLIENT3)
    case.add_other_set(CLIENT1)
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "reads the clients set, not the other one, and loads the table again"
    assert case.loaded_has(f"    elements = {{ {CLIENT1} }}"), "the listed client is admitted again"
    assert case.loaded_lacks("set others"), "the other set is gone"


def test_the_table_holding_no_clients_set(case):
    case.clients(CLIENT1)
    case.run()
    case.rename_set()
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 2, "loads the table again"
    assert case.loaded_has("  set clients {"), "with the clients set"


def test_the_loaded_set_covering_the_lists_adjacent_networks_as_one(case):
    """Adjacent entries are allowed on the list, and nft may print them merged,
    or split the same addresses differently."""
    case.clients("198.51.100.0/28", "198.51.100.16/28", CLIENT1)
    case.run()
    case.set_elements(f"{CLIENT1}, 198.51.100.0/27")
    case.run()
    assert case.succeeded(), "succeeds"
    assert case.loads() == 1, "loads nothing"
    assert case.printed("unchanged"), "says it changed nothing"
    case.run("status")
    assert case.succeeded(), "status succeeds"
    case.set_elements(f"198.51.100.0-198.51.100.20, 198.51.100.16/28, {CLIENT1}")
    case.run()
    assert case.loads() == 1, "overlapping elements covering the same addresses load nothing"
    case.set_elements(f"198.51.100.0/28, 198.51.100.17-198.51.100.31, {CLIENT1}")
    case.run()
    assert case.loads() == 2, "a gap between elements loads the table again"


def test_the_loaded_set_holding_a_reversed_range(case):
    case.clients("198.51.100.0/28")
    case.run()
    case.set_elements("198.51.100.0-198.51.100.15, 198.51.100.9-198.51.100.3")
    case.run()
    assert case.loads() == 2, "loads the table again"


def test_the_port_matches_the_services_published_container_port(case):
    """The rule runs on the forward hook, after Docker has translated the host
    port to the container's, so it has to name the container port and never
    the host port the clients connect to."""
    compose = (NODES / "prod/us-east-2/apps/compose.yml").read_text().split("\n")
    assert any(
        re.fullmatch(r'      - "0\.0\.0\.0:\$\{IMPORT_SERVICE_PORT\}:8443"', line)
        for line in compose
    ), "prod/us-east-2 publishes the service on container port 8443"
    assert any(re.fullmatch(r'      IST1_IMPORT_PORT: "8443"', line) for line in compose), (
        "and the service listens there"
    )
    node_env = (NODES / "prod/us-east-2/node.env").read_text().split("\n")
    assert "IMPORT_SERVICE_PORT=8080" in node_env, "prod/us-east-2 publishes it on host port 8080"
    case.clients(CLIENT1)
    case.run()
    assert case.loaded_has(DROP), "the drop matches translated connections to the container port"
    assert case.loaded_lacks("8080"), "and never the host port"


# --- Refusals ----------------------------------------------------------------

REFUSALS = [
    ("an octet over 255", "not an IPv4 address or network", [CLIENT1, "192.0.2.256"], None),
    ("three octets", "not an IPv4 address or network", ["192.0.2"], None),
    ("a host name", "not an IPv4 address or network", ["client.example"], None),
    ("an IPv6 address", "not an IPv4 address or network", ["2001:db8::1"], None),
    ("two on one line", "not an IPv4 address or network", [f"{CLIENT1} {CLIENT3}"], None),
    ("a trailing comment", "not an IPv4 address or network", [f"{CLIENT1} # box 1"], None),
    ("an octet with a leading zero", "not an IPv4 address or network", ["198.51.100.010"], None),
    ("a prefix with a leading zero", "not an IPv4 address or network", ["198.51.100.0/08"], None),
    ("a prefix over 32", "not an IPv4 address or network", ["198.51.100.0/33"], None),
    ("host bits set", "host bits set", ["198.51.100.1/28"], None),
    ("every address", "would admit every address", ["0.0.0.0/0"], None),
    ("the same address twice", "overlaps", [CLIENT1, CLIENT1], None),
    ("an address inside a listed network", "overlaps", [CLIENT2, "198.51.100.3"], "line 2"),
]


@pytest.mark.parametrize(
    ("message", "lines", "names"),
    [pytest.param(m, lines, names, id=d) for d, m, lines, names in REFUSALS],
)
def test_refuses(case, message, lines, names):
    case.clients(CLIENT3)
    case.run()
    before = case.ruleset()
    case.clients(*lines)
    case.run()
    assert case.failed(), "fails"
    assert case.said(message), "says why"
    assert case.ruleset() == before, "keeps the ruleset"
    assert case.loads() == 1, "loads nothing"
    assert case.loaded_has(f"    elements = {{ {CLIENT3} }}"), "still admits only the earlier list"
    if names is not None:
        assert case.said(names), "names both lines"


def test_refused_on_a_first_run(case):
    case.clients("not-an-address")
    case.run()
    assert case.failed(), "fails"
    assert case.said(f"{CLIENTS_FILE} line 1"), "names the file and the line"
    assert case.no_ruleset(), "writes no ruleset"
    assert case.nothing_loaded(), "loads nothing"


def test_not_root(case):
    case.uid = 1000
    case.clients(CLIENT1)
    case.run()
    assert case.failed(), "fails"
    assert case.said("must run as root"), "says so"
    assert case.no_ruleset(), "writes no ruleset"


def test_nft_refuses_the_ruleset(case):
    case.clients(CLIENT1)
    case.nft.refuses = True
    case.run()
    assert case.failed(), "fails"
    assert case.said("nft refused"), "says so"
    assert case.nothing_loaded(), "loads nothing"


def test_nft_refuses_a_changed_list_once(case):
    case.clients(CLIENT1, CLIENT3)
    case.run()
    case.clients(CLIENT3)
    case.nft.refuses = True
    case.run()
    assert case.failed(), "fails"
    assert case.loaded_has(f"    elements = {{ {CLIENT1}, {CLIENT3} }}"), (
        "the removed address is still in the loaded table"
    )
    case.nft.refuses = False
    case.run()
    assert case.succeeded(), "the next run succeeds"
    assert case.loads() == 3, "the next run loads the new list"
    assert case.loaded_lacks(CLIENT1), "the removed address is no longer admitted"


def test_an_unknown_command(case):
    case.run("open")
    assert case.failed(), "fails"
    assert case.said("usage:"), "prints the usage"


# --- status ------------------------------------------------------------------


def test_status_with_the_table_loaded(case):
    case.clients(CLIENT1, CLIENT3)
    case.run()
    case.run("status")
    assert case.succeeded(), "succeeds"
    assert case.printed("filone_import loaded"), "says the table is loaded"
    assert case.printed(f"{CLIENT1} {CLIENT3}"), "names the clients"
    assert case.loads() == 1, "changes nothing"


def test_status_with_no_clients(case):
    case.run()
    case.run("status")
    assert case.succeeded(), "succeeds"
    assert case.printed("closed to every address"), "says the port is closed"


def test_status_after_an_edit_not_yet_applied(case):
    case.clients(CLIENT1, CLIENT3)
    case.run()
    case.clients(CLIENT3)
    case.run("status")
    assert case.failed(), "fails"
    assert case.printed(f"admitted to the import service's port: {CLIENT1} {CLIENT3}"), (
        "names what the loaded table admits"
    )
    assert case.not_printed_line(f"admitted to the import service's port: {CLIENT3}"), (
        "does not report the edited list as admitted"
    )
    assert case.printed("has not been applied"), "says the list has not been applied"
    assert case.loads() == 1, "loads nothing"


def test_status_after_an_edit_the_script_would_refuse(case):
    case.clients(CLIENT1)
    case.run()
    case.clients("not-an-address")
    case.run("status")
    assert case.failed(), "fails"
    assert case.printed(f"admitted to the import service's port: {CLIENT1}"), (
        "names what the loaded table admits"
    )
    assert case.said(f"{CLIENTS_FILE} line 1"), "says why the list is refused"


def test_status_with_the_table_gone(case):
    case.clients(CLIENT1)
    case.run()
    case.unload()
    case.run("status")
    assert case.failed(), "fails"
    assert case.printed("filone_import is missing"), "says the table is missing"
    assert case.loads() == 1, "loads nothing"


def test_status_with_the_table_flushed(case):
    case.clients(CLIENT1)
    case.run()
    case.flush_table()
    case.run("status")
    assert case.failed(), "fails"
    assert case.printed("has lost its drop rule"), "says the drop rule is gone"
    assert case.loads() == 1, "loads nothing"


def test_status_with_the_loaded_set_changed_by_hand(case):
    case.clients(CLIENT1)
    case.run()
    case.set_elements(f"{CLIENT1}, {CLIENT3}")
    case.run("status")
    assert case.failed(), "fails"
    assert case.printed(f"admitted to the import service's port: {CLIENT1} {CLIENT3}"), (
        "names what the loaded set admits"
    )
    assert case.printed("changed outside this script"), (
        "says the set was changed outside the script"
    )
    assert case.loads() == 1, "loads nothing"


def test_loaded(case):
    case.clients(CLIENT1)
    case.run()
    case.run("loaded")
    assert case.succeeded(), "succeeds with the table loaded"
    case.set_elements()
    case.run("loaded")
    assert case.succeeded(), "succeeds whatever the set holds"
    case.flush_table()
    case.run("loaded")
    assert case.failed(), "fails with the table flushed"
    case.unload()
    case.run("loaded")
    assert case.failed(), "fails with the table gone"
    assert case.loads() == 1, "loads nothing"
