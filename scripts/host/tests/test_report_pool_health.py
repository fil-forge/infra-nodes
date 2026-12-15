"""report-pool-health.py: the ZFS pools' scrub results and error counts as zfs_pool.prom.

The port of report-pool-health.test.sh, case for case. A fake zpool answers
with JSON in the shape OpenZFS 2.4's `zpool status -j --json-int` prints.
"""

from __future__ import annotations

import os
import re

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone.scripts import report_pool_health
from filone.system import Die, Result

CONTROL = "/mnt/data/fil-one/control"
METRICS = f"{CONTROL}/state/metrics"
PROM = f"{METRICS}/zfs_pool.prom"
NODE_ENV = (
    "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\n"
    "FILONE_CONTROL_DIR=/mnt/data/fil-one/control\n"
)


class ZpoolRunner(FakeRunner):
    """zpool prints status, or fails when fails is set."""

    def __init__(self) -> None:
        super().__init__()
        self.status = ""
        self.fails = False

    def cmd_zpool(self, call: Call) -> Result:
        if self.fails:
            return Result(1, "", "zpool stub: failing\n")
        return Result(0, self.status)


def pool_json(
    name: str,
    state: str,
    function: str,
    scan_state: str,
    end: str,
    scan_errors: str,
    data_errors: str,
    checksum_errors: str,
) -> str:
    """One pool as `zpool status -j --json-int <pool>` reports it.

    The vdev tree nested under "vdevs", the latest scan under "scan_stats",
    and the count of permanent data errors as "error_count". function "-"
    leaves scan_stats out.
    """
    scan = ""
    if function != "-":
        scan = (
            f',"scan_stats":{{"function":"{function}","state":"{scan_state}",'
            f'"start_time":1699990000,"end_time":{end},"to_examine":1000,"examined":1000,'
            f'"skipped":0,"processed":0,"errors":{scan_errors},"bytes_per_scan":0,'
            '"pass_start":1699990000,"scrub_pause":0,"scrub_spent_paused":0,'
            '"issued_bytes_per_scan":0,"issued":1000}'
        )
    return f"""\
"{name}": {{
  "name": "{name}", "type": "POOL", "state": "{state}", "guid": 1, "txg": 1,
  "spa_version": 5000, "zpl_version": 5,
  "vdevs": {{
    "{name}": {{
      "name": "{name}", "vdev_type": "root", "guid": 2, "state": "{state}",
      "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
      "vdevs": {{
        "mirror-0": {{
          "name": "mirror-0", "vdev_type": "mirror", "guid": 3, "state": "{state}",
          "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
          "vdevs": {{
            "disk-a": {{
              "name": "disk-a", "vdev_type": "disk", "guid": 4, "state": "ONLINE",
              "read_errors": 0, "write_errors": 0, "checksum_errors": 0, "slow_ios": 0
            }},
            "disk-b": {{
              "name": "disk-b", "vdev_type": "disk", "guid": 5, "state": "ONLINE",
              "read_errors": 1, "write_errors": 2, "checksum_errors": {checksum_errors},
              "slow_ios": 0
            }}
          }}
        }}
      }}
    }}
  }},
  "error_count": {data_errors}{scan}
}}"""


def status_json(*pools: str) -> str:
    return (
        '{"output_version": {"command": "zpool status", "vers_major": 0, "vers_minor": 1},'
        ' "pools": {\n' + ",\n".join(pools) + "\n}}\n"
    )


class Case:
    def __init__(self, root: str) -> None:
        self.files = MountedFiles(root)
        write_node(self.files, node_env=NODE_ENV)
        self.files.make_dirs(CONTROL)
        self.runner = ZpoolRunner()
        self.status = 0
        self.output = ""

    def run(self, *argv: str) -> None:
        h, output = make_host(self.files.root, runner=self.runner, files=self.files)
        self.runner.calls.clear()
        try:
            self.status = report_pool_health.main(h, list(argv))
        except Die as error:
            output.write(f"ERROR: {error.message}\n")
            self.status = error.status
        self.output = output.getvalue()

    # --- Checks ------------------------------------------------------------

    def prom(self) -> str | None:
        return self.files.read_text(PROM) if self.files.is_file(PROM) else None

    def has_line(self, line: str) -> bool:
        prom = self.prom()
        return prom is not None and line in prom.split("\n")

    def lacks_metric(self, name: str) -> bool:
        prom = self.prom()
        return prom is not None and not any(
            re.match(re.escape(name) + r"[{ ]", line) for line in prom.split("\n")
        )

    def no_temp_files(self) -> bool:
        return not [
            name
            for name in self.files.listdir(METRICS)
            if name.startswith(".") and self.files.is_file(f"{METRICS}/{name}")
        ]

    def well_formed(self) -> bool:
        """Every sample's family has exactly one HELP and one TYPE line."""
        prom = self.prom()
        if prom is None:
            return False
        lines = prom.split("\n")[:-1]
        families = {re.sub(r"[{ ].*", "", line) for line in lines if not line.startswith("#")}
        for family in families:
            if sum(line.startswith(f"# HELP {family} ") for line in lines) != 1:
                return False
            if lines.count(f"# TYPE {family} gauge") != 1:
                return False
        return all(
            line.startswith("#") or re.fullmatch(r"[a-z_]+\{[^}]*\} [0-9]+", line) for line in lines
        )


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


def test_healthy_mirror_last_scrub_clean(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0")
    )
    case.run()
    assert case.status == 0, "succeeds"
    assert case.runner.ran("zpool status -j --json-int"), (
        "asks zpool for every pool as JSON with integers"
    )
    assert case.files.mode(PROM) == 0o644, "writes zfs_pool.prom readable by Alloy"
    assert case.well_formed(), "the file parses as one family per name"
    assert case.has_line('zfs_pool_scan_errors{zpool="data",function="scrub"} 0'), (
        "reports the scrub's errors"
    )
    assert case.has_line('zfs_pool_scan_end_timestamp{zpool="data",function="scrub"} 1700000000'), (
        "reports when the scrub ended"
    )
    assert case.has_line('zfs_pool_data_errors{zpool="data"} 0'), "reports the pool's data errors"
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="data",type="checksum"} 0'), (
        "reports the root vdev"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="mirror-0",type="read"} 0'), (
        "reports the mirror"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="read"} 1'), (
        "reports each disk's read errors"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="write"} 2'), (
        "reports each disk's write errors"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 0'), (
        "reports each disk's checksum errors"
    )
    assert case.no_temp_files(), "leaves no temporary file behind"
    assert case.lacks_metric("zfs_pool_state"), "leaves the pool state to the zfs collector"


def test_scrub_found_errors(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "3", "2", "7")
    )
    case.run()
    assert case.status == 0, "succeeds"
    assert case.has_line('zfs_pool_scan_errors{zpool="data",function="scrub"} 3'), (
        "reports the scrub's errors"
    )
    assert case.has_line('zfs_pool_data_errors{zpool="data"} 2'), (
        "reports the permanent data errors"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 7'), (
        "reports the disk's checksum errors"
    )


def test_resilver_in_progress(case):
    case.runner.status = status_json(
        pool_json("data", "DEGRADED", "RESILVER", "SCANNING", "0", "0", "0", "0")
    )
    case.run()
    assert case.status == 0, "succeeds"
    assert case.has_line('zfs_pool_scan_errors{zpool="data",function="resilver"} 0'), (
        "labels the scan a resilver"
    )
    assert case.has_line('zfs_pool_scan_end_timestamp{zpool="data",function="resilver"} 0'), (
        "reports no end time while it runs"
    )
    assert case.lacks_metric('zfs_pool_scan_errors{zpool="data",function="scrub"}'), (
        "reports no scrub"
    )


def test_never_scanned(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "NONE", "NONE", "0", "0", "0", "0")
    )
    case.run()
    assert case.status == 0, "succeeds"
    assert case.lacks_metric("zfs_pool_scan_errors"), "reports no scan"
    assert case.lacks_metric("zfs_pool_scan_end_timestamp"), "reports no scan end"
    assert case.has_line('zfs_pool_data_errors{zpool="data"} 0'), "still reports the data errors"
    assert case.well_formed(), "the file parses as one family per name"


def test_no_scan_stats_at_all(case):
    case.runner.status = status_json(pool_json("data", "ONLINE", "-", "-", "-", "-", "0", "0"))
    case.run()
    assert case.status == 0, "succeeds"
    assert case.lacks_metric("zfs_pool_scan_errors"), "reports no scan"
    assert case.well_formed(), "the file parses as one family per name"


def test_two_pools(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"),
        pool_json("spare", "ONLINE", "SCRUB", "FINISHED", "1700000500", "1", "0", "0"),
    )
    case.run()
    assert case.status == 0, "succeeds"
    assert case.has_line('zfs_pool_scan_errors{zpool="data",function="scrub"} 0'), (
        "reports the first pool"
    )
    assert case.has_line('zfs_pool_scan_errors{zpool="spare",function="scrub"} 1'), (
        "reports the second pool"
    )
    assert case.has_line('zfs_pool_vdev_errors{zpool="spare",vdev="disk-b",type="read"} 1'), (
        "keeps each pool's vdevs apart"
    )
    assert case.well_formed(), "the file parses as one family per name"


def test_zpool_fails(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0")
    )
    case.run()
    previous = case.prom() or "no first report\n"
    case.runner.fails = True
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "zpool status" in case.output, "says zpool status failed"
    assert case.prom() == previous, "leaves the last report in place"
    assert case.no_temp_files(), "leaves no temporary file behind"


def test_zpool_prints_something_other_than_json(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0")
    )
    case.run()
    previous = case.prom() or "no first report\n"
    case.runner.status = "no pools available\n"
    case.run()
    assert case.status != 0, "exits non-zero"
    assert case.prom() == previous, "leaves the last report in place"
    assert case.no_temp_files(), "leaves no temporary file behind"


def test_control_volume_not_mounted(case):
    case.runner.status = status_json(
        pool_json("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0")
    )
    case.files.unmounted.add(CONTROL)
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "control volume is not mounted" in case.output, "says the control volume is not mounted"
    assert not os.path.lexists(case.files.path(PROM)), "writes nothing"


def test_help_and_unknown_options(case):
    case.run("--help")
    assert case.status == 0, "help succeeds"
    assert "Usage:" in case.output, "help prints the header"
    case.run("--bogus")
    assert case.status != 0, "an unknown option fails"
    assert "unknown option: --bogus" in case.output, "and names it"
