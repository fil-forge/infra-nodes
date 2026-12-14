"""The host firewall in front of the import service's port.

  import-firewall.py           apply the client list in /etc/fil-one/import-clients
  import-firewall.py status    say what the loaded table admits, and fail when the
                               table is gone or has lost its drop rule, or its client
                               set differs from the list
  import-firewall.py loaded    succeed when the table is loaded with its drop rule,
                               whatever its client set holds

The import service publishes its port through Docker, and UFW does not filter
a port Docker publishes. So the rule is an nftables table of the node's own,
filone_import, with one chain on the forward hook ahead of Docker's filter
chains: it drops every packet of a connection Docker's port publishing
translated to the service's port, unless the connection comes from an address
on the list. A drop there is final. An empty list, or no file at all, drops
them all, and the script says that the port is closed to every address.

The list is a provisioning-time input kept on the host, because this
repository is public. One entry per line: an IPv4 address, or a network as
address/prefix with no host bits set. Blank lines and lines starting with #
are ignored; anything else on a line is refused, as is an entry that overlaps
another and 0.0.0.0/0, which would admit every address. A refused list
changes nothing: the table already loaded stays as it is.

The table is replaced whole, in one atomic load, so an address taken off the
list loses its access, open connections included, in the same step as a new
one gains it. A run whose list matches the loaded table loads nothing. Docker
and UFW never flush this table, and nothing here adds to, reorders or reads
their chains, or any other table. A table that is there but has lost its
forward chain or its drop rule, as `nft flush table` leaves it, counts as
gone: it admits every address, so it is loaded again. So does a table whose
client set no longer holds exactly the list, as `nft flush set` or
`nft add element` leaves it. The set is compared as the addresses it covers,
so the order nft lists them in, a network it prints as a range, and how it
wraps and spaces them do not count as a change.

deploy-import.sh applies the list before it starts the service, on every run.
A reboot empties the table, and whichever container publishes the port cannot
start until that deploy has run again: the single process needs the
certificates it renders into the secrets tmpfs, and the replicas' load
balancer an empty directory it creates there, both only after this. Once the
service has a container, or has once come up healthy, reconcile.sh applies the
list on every pass too, so a table flushed by hand is loaded again within five
minutes. After editing the list, run this as root, then
`import-firewall.py status`.
"""

from __future__ import annotations

import re

from filone.node import SECRETS_DIR
from filone.system import DEVNULL, PASS, Die, Host

SCRIPT = "import-firewall.py"
CLIENTS_FILE = "/etc/fil-one/import-clients"
NFT_RULESET = "/run/fil-one/import-nftables.conf"
NFT_TABLE = "filone_import"
# The port the service listens on inside its container, which
# nodes/<node>/apps/compose.yml publishes. Matched after Docker's translation,
# so the host port node.env chooses does not matter here.
SERVICE_PORT = 8443

# bash's [[:space:]] in the C locale.
_SPACE = " \t\n\v\f\r"


def usage() -> Die:
    raise Die(f"usage: {SCRIPT} [status|loaded]")


# --- Addresses -------------------------------------------------------------
# As in setup-vpn.sh, except that an octet or prefix with a leading zero is
# refused: nft reads an address through inet_aton, which takes 010 as octal 8,
# so the table would admit an address other than the one on the list.

_IPV4 = re.compile(r"(0|[1-9][0-9]{0,2})(\.(0|[1-9][0-9]{0,2})){3}")
_PREFIX = re.compile(r"0|[1-9][0-9]?")


def ipv4_to_int(address: str) -> int | None:
    """The address as a number, or None."""
    if not _IPV4.fullmatch(address):
        return None
    octets = [int(octet) for octet in address.split(".")]
    if any(octet > 255 for octet in octets):
        return None
    a, b, c, d = octets
    return (a << 24) | (b << 16) | (c << 8) | d


def _address(entry: str) -> str:
    """${entry%/*}: up to the last slash."""
    return entry.rsplit("/", 1)[0]


def _prefix(entry: str) -> str:
    """${entry#*/}: after the first slash."""
    return entry.split("/", 1)[1]


def _mask(prefix: int) -> int:
    # bash's 64-bit arithmetic: a shift by 32 leaves nothing in the low 32 bits.
    return (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF


def entry_range(entry: str) -> tuple[int, int]:
    """The first and last address a valid entry covers."""
    prefix = int(_prefix(entry)) if "/" in entry else 32
    start = ipv4_to_int(_address(entry)) or 0
    mask = _mask(prefix)
    return start & mask, (start & mask) | (~mask & 0xFFFFFFFF)


def entry_problem(entry: str) -> str:
    """Why an entry is refused, or "" when it is a valid address or network."""
    prefix = 32
    if "/" in entry:
        text = _prefix(entry)
        if not _PREFIX.fullmatch(text) or int(text) > 32:
            return "is not an IPv4 address or network"
        prefix = int(text)
    start = ipv4_to_int(_address(entry))
    if start is None:
        return "is not an IPv4 address or network"
    if prefix <= 0:
        return "would admit every address"
    if start & _mask(prefix) != start:
        return "has host bits set"
    return ""


# --- The list --------------------------------------------------------------


def load_clients(h: Host) -> str:
    """The list's entries, space-separated, in file order (CLIENTS).

    Raises Die on the first refused line, naming it.
    """
    # No file is an empty list, which closes the port. As $(cat ...): trailing
    # newlines go, and bash drops NUL bytes.
    content = h.files.read_or(CLIENTS_FILE).rstrip("\n").replace("\0", "")
    entries: list[str] = []
    lines: list[int] = []
    ranges: list[tuple[int, int]] = []
    # `while read` over a here-string, which adds the newline $(...) took.
    for number, line in enumerate(content.split("\n"), start=1):
        # Surrounding blanks are not part of the entry.
        entry = line.strip(_SPACE)
        if entry == "" or entry.startswith("#"):
            continue
        problem = entry_problem(entry)
        if problem:
            raise Die(f"{CLIENTS_FILE} line {number}: '{entry}' {problem}")
        low, high = entry_range(entry)
        for other, other_line, (other_low, other_high) in zip(entries, lines, ranges, strict=True):
            if low <= other_high and other_low <= high:
                raise Die(
                    f"{CLIENTS_FILE} line {number}: '{entry}' overlaps '{other}'"
                    f" on line {other_line}"
                )
        entries.append(entry)
        lines.append(number)
        ranges.append((low, high))
    return " ".join(entries)


# --- The table -------------------------------------------------------------


def nft_ruleset(clients: str) -> str:
    # The header names the bash script on purpose: the file is compared byte
    # for byte with the last one loaded, and a different header would reload
    # the table on the first run of this port.
    text = (
        f"# Written by scripts/host/import-firewall.sh from {CLIENTS_FILE}.\n"
        "# Replaced whole on every change.\n"
        f"table ip {NFT_TABLE}\n"
        f"delete table ip {NFT_TABLE}\n"
        f"table ip {NFT_TABLE} {{\n"
        "  set clients {\n"
        "    type ipv4_addr\n"
        "    flags interval\n"
    )
    if clients:
        text += f"    elements = {{ {clients.replace(' ', ', ')} }}\n"
    text += (
        "  }\n"
        "\n"
        "  # Ahead of Docker's filter chains, so a drop here is final. Only connections\n"
        "  # Docker translated to the service's port, matched in the direction the\n"
        "  # client opened them, so the service's answers are never dropped.\n"
        "  chain forward {\n"
        "    type filter hook forward priority filter - 10; policy accept;\n"
        f"    ct direction original ct status dnat tcp dport {SERVICE_PORT}"
        " ip saddr != @clients drop\n"
        "  }\n"
        "}\n"
    )
    return text


def install_if_changed(h: Host, destination: str, data: str) -> bool:
    """Write data at destination, root-only, unless it already holds exactly that.

    True when it wrote. A failed write prints the ERROR line and counts as
    not written without stopping the script: in bash this ran at the end of a
    pipeline, a subshell, so its die ended only that subshell, and apply went
    on to compare and load the table as if nothing had changed.
    """
    if h.files.is_file(destination) and h.files.same_content(destination, data):
        return False
    try:
        h.files.write(destination, data, 0o600)
    except OSError:
        h.warn(f"ERROR: could not write {destination}")
        return False
    return True


def _list_table(h: Host) -> str | None:
    result = h.run("nft", "list", "table", "ip", NFT_TABLE, stderr=DEVNULL)
    return result.out if result.ok else None


def table_loaded(h: Host) -> bool:
    """The table is loaded with its forward chain and the drop rule in it.

    A flushed table keeps its chain but has no rule, which leaves the port open.
    """
    listing = _list_table(h)
    if listing is None:
        return False
    return "hook forward" in listing and "saddr != @clients drop" in listing


_SET_BLOCK = re.compile(r".*[{\s]set\s\s*clients\s*\{([^}]*)\}.*", re.ASCII | re.DOTALL)
_ELEMENTS = re.compile(r".*elements\s*=\s*\{(.*)", re.ASCII | re.DOTALL)


def loaded_elements(h: Host) -> str | None:
    """The loaded client set's elements as nft lists them, space-separated.

    None when the table or its client set is not there. Read from the clients
    set's own block, so another set in the table is never read in its place.
    nft may wrap the elements over several lines; an empty set has no elements
    line.
    """
    listing = _list_table(h)
    if listing is None:
        return None
    # Up to the set's first closing brace: the end of its elements, or of the
    # set itself when it has none. As `tr '\n' ' '` then sed, on the one line.
    match = _SET_BLOCK.fullmatch(listing.replace("\n", " ") + " ")
    block = match.group(1) if match else ""
    if not block:
        return None
    match = _ELEMENTS.fullmatch(block)
    elements = match.group(1) if match else ""
    # read -ra with the default IFS.
    return " ".join(re.split(r"[ \t\n]+", elements.replace(",", " ").strip(" \t\n")))


def element_ranges(elements: str) -> list[tuple[int, int]] | None:
    """The addresses the elements cover, as (first, last), sorted and merged.

    Adjacent and overlapping ranges are merged, so the same addresses give the
    same list however nft groups them; None on an element it cannot read. An
    element is an address, an address/prefix, or a first-last range.
    """
    ranges: list[tuple[int, int]] = []
    # read -ra with the default IFS.
    for element in (word for word in re.split(r"[ \t\n]+", elements) if word):
        if "-" in element:
            # ${element%-*} and ${element#*-}
            first = ipv4_to_int(element.rsplit("-", 1)[0])
            last = ipv4_to_int(element.split("-", 1)[1])
            if first is None or last is None or first > last:
                return None
            ranges.append((first, last))
        elif entry_problem(element) in ("", "would admit every address"):
            ranges.append(entry_range(element))
        else:
            return None
    merged: list[tuple[int, int]] = []
    for first, last in sorted(ranges):
        if merged and first <= merged[-1][1] + 1:
            low, high = merged[-1]
            merged[-1] = (low, max(high, last))
        else:
            merged.append((first, last))
    return merged


def set_matches(h: Host, clients: str) -> bool:
    """The loaded client set covers exactly the addresses on the list."""
    elements = loaded_elements(h)
    if elements is None:
        return False
    loaded = element_ranges(elements)
    if loaded is None:
        return False
    return loaded == element_ranges(clients)


def describe_clients(clients: str) -> str:
    if not clients:
        return "the client list is empty: the import service's port is closed to every address"
    return f"admitted to the import service's port: {clients}"


def _install_dirs(h: Host) -> bool:
    """install -d -m 0700 -o root -g root /run/fil-one <secrets>"""
    for directory in ("/run/fil-one", SECRETS_DIR):
        try:
            h.files.install_dir(directory, 0o700)
        except OSError as error:
            h.warn(f"install: cannot create directory '{directory}': {error.strerror}")
            return False
    return True


def apply(h: Host) -> int:
    clients = load_clients(h)
    if not _install_dirs(h):
        return 1
    changed = install_if_changed(h, NFT_RULESET, nft_ruleset(clients))
    if changed or not table_loaded(h) or not set_matches(h, clients):
        h.say(f"  loading nftables table {NFT_TABLE}")
        # The file on disk has to match the loaded table, or the next run would
        # find nothing changed and load nothing. Removing it makes that run load.
        if not h.run("nft", "-f", h.files.path(NFT_RULESET), stdout=PASS, stderr=PASS).ok:
            h.files.remove(NFT_RULESET)
            raise Die("nft refused the ruleset; the table loaded before stays as it was")
    else:
        h.say(f"  nftables table {NFT_TABLE} unchanged")
    # On stderr when nothing is admitted, so it shows in the journal as well.
    if not clients:
        h.warn(describe_clients(""))
    else:
        h.say(f"  {describe_clients(clients)}")
    return 0


def status(h: Host) -> int:
    """What the loaded table admits is read from the table itself.

    The list is then checked against the ruleset file, which apply keeps equal
    to the last load that succeeded, so an edit not yet applied is reported as
    such and not as admitted, and against the loaded set, so a set changed by
    hand is reported.
    """
    if table_loaded(h):
        h.say(f"nftables table {NFT_TABLE} loaded")
    else:
        h.say(
            f"nftables table {NFT_TABLE} is missing or has lost its drop rule: while the"
            " service runs, its port admits every address.",
            f"Run {SCRIPT} as root to load it.",
        )
        return 1
    loaded = loaded_elements(h)
    if loaded is None or element_ranges(loaded) is None:
        h.say(
            f"The client set of nftables table {NFT_TABLE} could not be read.",
            f"Run {SCRIPT} as root to load the list again.",
        )
        return 1
    h.say(describe_clients(loaded))
    try:
        ruleset = h.files.read_text(NFT_RULESET).rstrip("\n").replace("\0", "")
    except OSError:
        h.say(f"{NFT_RULESET} is missing. Run {SCRIPT} as root to load the list again.")
        return 1
    # In bash, $( (load_clients && nft_ruleset) 2>/dev/null ): a refused list
    # renders nothing, and its message goes nowhere.
    try:
        rendered = nft_ruleset(load_clients(h)).rstrip("\n")
    except Die:
        rendered = ""
    if rendered != ruleset:
        # Again, for the reason a refused list gives: `(load_clients) || true`
        # prints its ERROR line and goes on.
        try:
            load_clients(h)
        except Die as error:
            h.warn(f"ERROR: {error.message}")
        h.say(
            f"{CLIENTS_FILE} has changed and has not been applied."
            f" Run {SCRIPT} as root to apply it."
        )
        return 1
    clients = load_clients(h)
    if not set_matches(h, clients):
        h.say(
            f"The loaded client set differs from {CLIENTS_FILE}: it was changed outside"
            " this script.",
            f"Run {SCRIPT} as root to load the list again.",
        )
        return 1
    return 0


def main(h: Host, argv: list[str]) -> int:
    if h.euid != 0:
        raise Die("must run as root")
    command = argv[0] if argv and argv[0] else "apply"
    if command == "apply":
        return apply(h)
    if command == "status":
        return status(h)
    if command == "loaded":
        return 0 if table_loaded(h) else 1
    raise usage()
