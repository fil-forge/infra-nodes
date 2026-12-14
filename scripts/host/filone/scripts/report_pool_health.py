"""Report the node's ZFS pools' scrub results and error counts to Alloy's
textfile collector.

The pool's state (online, degraded, faulted and so on) does not come from
here: Alloy's zfs collector reads it from the kernel on every scrape, as
node_zfs_zpool_state. What the kernel does not publish is what the last scrub
found and the error counters `zpool status` prints, so this reads them from
`zpool status -j --json-int` (OpenZFS 2.3 or later) and writes zfs_pool.prom:

  zfs_pool_scan_errors{zpool, function}         errors the latest scrub or
                                                resilver could not repair
  zfs_pool_scan_end_timestamp{zpool, function}  when it ended; 0 while it runs
  zfs_pool_data_errors{zpool}                   files with permanent errors
  zfs_pool_vdev_errors{zpool, vdev, type}       read, write and checksum
                                                errors per vdev since the
                                                pool was imported (at boot)
                                                or last cleared

A pool that has never been scrubbed or resilvered has no scan series.

Runs from filone-pool-health.timer every five minutes on a node whose state
is on ZFS; the runbook enables the timer there. Run it by hand, as root, to
report now. It reads the pool and changes nothing but its own file, so it
takes no lock. When zpool fails, the last report stays in place and the run
fails: node_textfile_mtime_seconds for the file then stops moving, which is
what central's not-reporting alert reads.

Usage:
  scripts/host/report-pool-health.py
"""

from __future__ import annotations

import json
from collections.abc import Iterator
from typing import Any

from filone.node import Node
from filone.system import PASS, Die, Host

PROM_NAME = "zfs_pool.prom"


def main(h: Host, argv: list[str]) -> int:
    arg = argv[0] if argv else ""
    if arg in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if arg:
        raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    # zpool's own error goes straight to stderr, as it did in bash.
    status = h.run("zpool", "status", "-j", "--json-int", stderr=PASS)
    if not status.ok:
        raise Die("zpool status failed; see its error above")

    try:
        text = render(status.out)
    except (ValueError, TypeError) as error:
        # jq printed its own complaint here; this says what it was.
        h.warn(f"report-pool-health.py: {error}")
        raise Die("could not read zpool status output as JSON") from None

    # Written aside and moved, as deploy.prom is, so a scrape never reads half
    # a file. Every family is declared once, here, and in no other file.
    h.files.write(f"{n.metrics_dir}/{PROM_NAME}", text, 0o644)
    return 0


def render(status: str) -> str:
    """zfs_pool.prom from `zpool status -j --json-int` output, as the jq program wrote it.

    Like jq, it reads every JSON document in the input, so output with none
    gives an empty file, and fails (ValueError or TypeError) where jq failed.
    """
    lines: list[str] = []
    for document in json_documents(status):
        lines.extend(_render_one(document))
    return "".join(line + "\n" for line in lines)


def _family(name: str, help_text: str) -> list[str]:
    return [f"# HELP {name} {help_text}", f"# TYPE {name} gauge"]


def _render_one(document: Any) -> list[str]:
    pools_value = index(document, "pools")
    if pools_value is None or pools_value is False:
        pools_value = {}
    pools = [(key, item) for key, item in to_entries(pools_value)]

    scanned = []
    for pool, item in pools:
        function = index(index(item, "scan_stats"), "function")
        if function is None or function is False:
            function = "NONE"
        if function in ("SCRUB", "RESILVER"):
            scanned.append((pool, item))

    out = _family(
        "zfs_pool_scan_errors", "Errors the latest scrub or resilver of the pool could not repair."
    )
    for pool, item in scanned:
        scan = index(item, "scan_stats")
        function = _downcase(index(scan, "function"))
        out.append(
            f'zfs_pool_scan_errors{{zpool="{esc(pool)}",function="{function}"}}'
            f" {tostring(index(scan, 'errors'))}"
        )
    out += _family(
        "zfs_pool_scan_end_timestamp",
        "Unix time the latest scrub or resilver of the pool ended, 0 while it runs.",
    )
    for pool, item in scanned:
        scan = index(item, "scan_stats")
        function = _downcase(index(scan, "function"))
        out.append(
            f'zfs_pool_scan_end_timestamp{{zpool="{esc(pool)}",function="{function}"}}'
            f" {tostring(index(scan, 'end_time'))}"
        )
    out += _family("zfs_pool_data_errors", "Files in the pool with permanent errors.")
    for pool, item in pools:
        count = index(item, "error_count")
        if count is not None:
            out.append(f'zfs_pool_data_errors{{zpool="{esc(pool)}"}} {tostring(count)}')
    out += _family(
        "zfs_pool_vdev_errors",
        "Read, write and checksum errors on a vdev of the pool"
        " since it was imported or last cleared.",
    )
    for pool, item in pools:
        vdevs = index(item, "vdevs")
        if vdevs is None or vdevs is False:
            vdevs = {}
        for vdev in recurse(vdevs):
            if not isinstance(vdev, dict) or "checksum_errors" not in vdev:
                continue
            for kind in ("read", "write", "checksum"):
                out.append(
                    f'zfs_pool_vdev_errors{{zpool="{esc(pool)}",vdev="{esc(vdev.get("name"))}",'
                    f'type="{kind}"}} {tostring(vdev.get(kind + "_errors"))}'
                )
    return out


def _downcase(value: Any) -> str:
    """jq's ascii_downcase, which takes a string only."""
    if not isinstance(value, str):
        raise TypeError(f"{tostring(value)} cannot be ascii_downcased")
    return "".join(c.lower() if "A" <= c <= "Z" else c for c in value)


# --- What the jq program did -----------------------------------------------------


def json_documents(text: str) -> Iterator[Any]:
    """Every JSON value in text, one after another, as jq reads its input."""
    decoder = json.JSONDecoder()
    position = 0
    while True:
        while position < len(text) and text[position] in " \t\n\r":
            position += 1
        if position >= len(text):
            return
        value, position = decoder.raw_decode(text, position)
        yield value


def index(value: Any, key: str) -> Any:
    """jq's .key: null on null, an error on anything but an object."""
    if value is None:
        return None
    if isinstance(value, dict):
        return value.get(key)
    raise TypeError(f'Cannot index {_type(value)} with "{key}"')


def to_entries(value: Any) -> list[tuple[Any, Any]]:
    """jq's to_entries[] as (key, value) pairs."""
    if isinstance(value, dict):
        return list(value.items())
    if isinstance(value, list):
        return list(enumerate(value))
    raise TypeError(f"{_type(value)} has no keys")


def recurse(value: Any) -> Iterator[Any]:
    """jq's `..`: the value, then everything inside it, depth first."""
    yield value
    if isinstance(value, dict):
        for child in value.values():
            yield from recurse(child)
    elif isinstance(value, list):
        for child in value:
            yield from recurse(child)


def tostring(value: Any) -> str:
    """jq's tostring, as string interpolation uses it: a string as it is, else its JSON."""
    if isinstance(value, str):
        return value
    if value is None:
        return "null"
    if value is True:
        return "true"
    if value is False:
        return "false"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        # jq 1.7 prints a number as it was written; repr agrees for the plain
        # decimals JSON carries ("1.0", "1.5"), though not for exponents.
        return repr(value)
    return json.dumps(value, ensure_ascii=False, separators=(",", ":")).replace("\x7f", "\\u007f")


def esc(value: Any) -> str:
    """A label value: backslashes, double quotes and newlines escaped."""
    return tostring(value).replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


def _type(value: Any) -> str:
    if isinstance(value, bool):
        return "boolean"
    if isinstance(value, (int, float)):
        return "number"
    if isinstance(value, str):
        return "string"
    if isinstance(value, list):
        return "array"
    return "object"
