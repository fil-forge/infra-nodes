"""filone.walg and backup-postgres.py: the Postgres WAL archive.

The port of walg.test.sh, case by case. Covers a node that takes backups but
pins no WAL-G, for which nothing runs at all; a node that pins it with
archiving off in versions.env, which renders nothing, disables the base backup
timer and forgets the archive's base backup; the nodes' versions.env, which
turn it on; the config WAL-G gets, its archive under the cluster's system
identifier, the stale configs it removes and the WAL-G version it hands
archive_command; the optional encryption key, which starts an archive of its
own, refuses anything but a public key block and never falls back to
plaintext when OpenBao cannot be read; the archiver's metrics, the off
switch's and a standby's, and a report that cannot be written, which does not
end a reconcile pass; when a first base backup is started; the container the
base backup runs in; backup-postgres.py, which counts a base backup only when
the off switch stayed clear while it ran; and each node's archive_command
wrapper, which stays a shell script and runs with the real sh here.

Every command goes to WalgRunner, whose docker answers pg_controldata, psql
and `bao kv get` from its fields, as the bash stubs answered from files.
"""

from __future__ import annotations

import fcntl
import hashlib
import json
import os
import re
import shutil
import subprocess
from collections.abc import Callable
from pathlib import Path

import pytest
from fakes import (
    Call,
    FakeClock,
    FakeRunner,
    MountedFiles,
    Output,
    make_host,
    timed_out,
    write_node,
)

from filone import node as node_mod
from filone import walg
from filone.node import Node
from filone.scripts import backup_postgres
from filone.system import Die, Host, Result

REPO = Path(__file__).resolve().parents[3]
NODES = REPO / "nodes"
UNIT = REPO / "systemd" / "filone-postgres-backup.service"

SYSID = "7300000000000000001"
PUBLIC_KEY = (
    "-----BEGIN PGP PUBLIC KEY BLOCK-----\n"
    "\n"
    "mQENBGNotARealKeyJustTheArmourTheChecksRead\n"
    "=AbCd\n"
    "-----END PGP PUBLIC KEY BLOCK-----"
)
# The private block's armour is built from parts, so that no secret scanner
# takes the fixture for a key.
PRIVATE = "PRIVATE"
PRIVATE_KEY = (
    f"-----BEGIN PGP {PRIVATE} KEY BLOCK-----\n"
    "\n"
    "lQNotARealKeyJustTheArmourTheChecksRead\n"
    f"-----END PGP {PRIVATE} KEY BLOCK-----"
)

CONFIG = f"{walg.WALG_DIR}/{SYSID}.json"
METRICS = "/mnt/fil-one/control/state/metrics"
ARCHIVE_PROM = f"{METRICS}/postgres-archive.prom"
BACKUP_PROM = f"{METRICS}/postgres-backup.prom"
RECORD = walg.postgres_backup_record()
CLAIM = walg.postgres_backup_claim()
START = "systemctl start --no-block filone-postgres-backup.service"


class WalgRunner(FakeRunner):
    """docker and systemctl as the bash stubs answered them."""

    def __init__(self) -> None:
        super().__init__()
        self.container = "cid-postgres"
        self.sysid: str | None = SYSID
        self.psql_state: str | None = "on f"
        self.psql_archiver: str | None = None
        self.bao: dict[str, str] = {
            "bucket": "backups-bucket",
            "key_prefix": "us-east-2/",
            "aws_region": "us-east-2",
            "access_key_id": "AKIDEXAMPLE",
            "secret_access_key": "EXAMPLESECRET/NOTAKEY+0=",
        }
        self.bao_down = False
        self.bao_json_down = False
        # Kinds of docker call (ps, exec) that hang until killed.
        self.docker_hangs: set[str] = set()
        self.psql_hangs = False
        self.run_status = 0
        self.during_run: Callable[[], None] | None = None
        self.timer_enabled = False
        self.service_state = "inactive"
        # As SubprocessRunner keeps them: the descriptors children inherit.
        self.inherited_fds: set[int] = set()
        self.run_held_lock = False

    def keep_fd(self, fd: int) -> None:
        self.inherited_fds.add(fd)

    def cmd_docker(self, call: Call) -> Result | int | str | None:
        args = call.argv[1:]
        if args[0] in self.docker_hangs:
            return timed_out()
        line = call.line
        if args[0] == "ps":
            return f"{self.container}\n" if self.container else ""
        if args[0] == "inspect":
            return "sha256:postgres-image\n"
        if args[0] == "rm":
            return None
        if args[0] == "run":
            # Whether the client holds backup-postgres.py's lock, which it must not.
            self.run_held_lock = bool(self.inherited_fds)
            if self.during_run is not None:
                self.during_run()
            return self.run_status
        if args[0] != "exec":
            return 2
        if "psql" in line and self.psql_hangs:
            return timed_out()
        if "pg_controldata" in line:
            if self.sysid is None:
                return 1
            return (
                "pg_control version number:            1800\n"
                f"Database system identifier:           {self.sysid}\n"
            )
        if "printenv PGDATA" in line:
            return "/var/lib/postgresql/18/docker\n"
        if "pg_stat_archiver" in line:
            return f"{self.psql_archiver}\n" if self.psql_archiver is not None else 2
        if "psql" in line:
            return f"{self.psql_state}\n" if self.psql_state is not None else 2
        if "kv get" in line and "-format=json" in line:
            if self.bao_down or self.bao_json_down:
                return 2
            return json.dumps({"data": {"data": dict(self.bao)}}) + "\n"
        if "kv get" in line:
            if self.bao_down:
                return 2
            field = next((a[len("-field=") :] for a in args if a.startswith("-field=")), "")
            return self.bao.get(field, 2)
        return 2

    def cmd_systemctl(self, call: Call) -> Result | int | str | None:
        verb = call.argv[1]
        if verb == "is-enabled":
            return 0 if self.timer_enabled else 1
        if verb == "enable":
            self.timer_enabled = True
        elif verb == "disable":
            self.timer_enabled = False
        elif verb == "show":
            return f"{self.service_state}\n"
        return None


class Case:
    """One case's node: a temporary root, its runner, and a Host and Node made afresh per run."""

    def __init__(self, root: str, version: str, mode: str) -> None:
        self.files = MountedFiles(root)
        node_env = "FILONE_NODE=testnode\nFILONE_TAKES_BACKUPS=true\nREGION_LABEL=us-east-2\n"
        if version:
            node_env += f"WALG_VERSION={version}\n"
        write_node(self.files, node_env=node_env)
        versions = "# pinned images\n"
        if mode:
            versions += f"POSTGRES_ARCHIVE_MODE={mode}\n"
        self.files.write("/opt/fil-one/nodes/testnode/platform/versions.env", versions)
        self.files.write("/etc/fil-one/bao-token", "test-token\n")
        if version:
            self.install_walg(version)
        self.files.make_dirs("/etc/ssl/certs")
        self.files.write(
            walg.HOST_CA_BUNDLE, "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n"
        )
        self.runner = WalgRunner()
        self.clock = FakeClock()
        self.env: dict[str, str] = {"PATH": "/usr/bin:/bin"}
        self.status = 0
        self.error = ""
        self.h, self.output = self.host()
        self.n = node_mod.load(self.h)

    def install_walg(self, version: str) -> None:
        self.files.make_dirs(f"{walg.WALG_LIB}/{version}")
        self.files.write(f"{walg.WALG_LIB}/{version}/wal-g", "#!/bin/sh\n", 0o755)

    def host(self) -> tuple[Host, Output]:
        return make_host(
            self.files.root, runner=self.runner, files=self.files, env=self.env, clock=self.clock
        )

    def run(self, function: Callable[..., object], *args: object) -> object:
        """Call a walg function on a fresh Host, as a script would, keeping its Die."""
        self.h, self.output = self.host()
        self.n = node_mod.load(self.h)
        self.status, self.error = 0, ""
        try:
            return function(self.n, *args)
        except Die as error:
            self.status, self.error = error.status, error.message
            return None
        finally:
            self.h.locks.release_all()

    def backup(self) -> None:
        """backup-postgres.py, as the timer runs it."""
        self.h, self.output = self.host()
        self.status, self.error = 0, ""
        try:
            self.status = backup_postgres.main(self.h, [])
        except Die as error:
            self.status, self.error = error.status, error.message
        finally:
            self.h.locks.release_all()

    def said(self, text: str) -> bool:
        return text in self.output.getvalue() or text in self.error

    def called(self, pattern: str) -> bool:
        return self.runner.ran_matching(pattern)

    def config_field(self, name: str) -> str:
        return json.loads(self.files.read_text(CONFIG)).get(name, "")

    def metric(self, line: str) -> bool:
        return line in self.files.read_text(ARCHIVE_PROM).split("\n")

    def no_metric(self, name: str) -> bool:
        return not any(
            line.startswith(f"{name} ") for line in self.files.read_text(ARCHIVE_PROM).split("\n")
        )

    def stamped(self) -> bool:
        return bool(
            re.search(
                r"^postgres_basebackup_last_success_timestamp [0-9]",
                self.files.read_or(BACKUP_PROM),
                re.M,
            )
        )

    def recorded(self, archive: str) -> bool:
        return self.files.read_or(RECORD).rstrip("\n") == archive

    def exists(self, path: str) -> bool:
        return self.files.exists(path)

    def touch(self, path: str) -> None:
        self.files.make_dirs(os.path.dirname(path))
        self.files.touch(path)

    def write(self, path: str, text: str) -> None:
        self.files.make_dirs(os.path.dirname(path))
        self.files.write(path, text)

    def claim(self) -> bool:
        return walg.claim_postgres_backup(self.h)

    def clear_calls(self) -> None:
        self.runner.calls.clear()


@pytest.fixture
def case(tmp_path: Path) -> Callable[[str, str], Case]:
    count = 0

    def make(version: str, mode: str) -> Case:
        nonlocal count
        count += 1
        root = tmp_path / f"case{count}"
        root.mkdir()
        return Case(str(root), version, mode)

    return make


# --- Nodes that do not archive -------------------------------------------------


def test_a_node_that_takes_backups_and_pins_no_walg(case):
    c = case("", "")
    c.touch(ARCHIVE_PROM)
    c.run(walg.refresh_walg_config)
    c.run(walg.stamp_postgres_archive)
    c.run(walg.sync_postgres_backups)
    c.run(walg.request_postgres_backup)
    assert not walg.node_has_walg(c.n), "is not set up to archive"
    assert not c.runner.named("docker"), "asks Docker nothing"
    assert not c.runner.named("systemctl"), "asks systemd nothing"
    assert not c.exists(walg.WALG_DIR), "renders nothing"
    assert c.exists(ARCHIVE_PROM), "leaves the metrics directory as it was"


def test_walg_pinned_archiving_off_in_versions_env(case):
    c = case("v3.0.10", "off")
    c.runner.timer_enabled = True
    c.touch(ARCHIVE_PROM)
    c.run(walg.refresh_walg_config)
    assert not c.exists(walg.WALG_DIR), "renders no config"
    c.write(RECORD, f"{SYSID}\n")
    c.run(walg.stamp_postgres_archive)
    assert not c.exists(ARCHIVE_PROM), "removes an earlier archive report"
    assert not c.exists(RECORD), (
        "forgets the archive's base backup, so turning it on again starts one"
    )
    # A deploy that turns archiving off and on again between two passes leaves
    # no pass to see the gap, so the deploy forgets the base backup itself.
    c.write(RECORD, f"{SYSID}\n")
    c.claim()
    c.run(walg.sync_postgres_backups)
    assert c.called(r"^systemctl disable --now filone-postgres-backup\.timer"), (
        "disables the base backup timer"
    )
    assert not c.exists(RECORD) and not c.exists(CLAIM), (
        "forgets the archive's base backup and a running one's claim"
    )
    c.write(RECORD, f"{SYSID}\n")
    c.run(walg.sync_postgres_backups)
    assert not c.exists(RECORD), "forgets it with the timer already disabled"
    assert not c.called(r"^systemctl start"), "starts no base backup"
    assert not c.runner.named("docker"), "asks Postgres nothing"


@pytest.mark.parametrize("node", ["prod/us-east-2", "staging/eu-central-3"])
def test_the_nodes_versions_env(case, node):
    # Both nodes archive (docs/decisions/2026-12-postgres-wal-archive.md).
    c = case("v3.0.10", "")
    versions = (NODES / node / "platform" / "versions.env").read_text()
    c.write("/opt/fil-one/nodes/testnode/platform/versions.env", versions)
    assert walg.postgres_archive_mode_wanted(c.n) == "on", "turns archiving on"
    assert "POSTGRES_ARCHIVE_TIMEOUT=60" in versions.split("\n"), "and archive_timeout 60 with it"
    node_env = (NODES / node / "node.env").read_text()
    assert re.search(r"^WALG_SHA256=[0-9a-f]{64}$", node_env, re.M), (
        f"{node.split('/')[0]}'s node.env pins WAL-G with its checksum"
    )


# --- Rendering the config ------------------------------------------------------


def test_rendering_the_config(case):
    c = case("v3.0.10", "on")
    c.write(f"{walg.WALG_DIR}/1234.json", "{}\n")
    c.run(walg.write_walg_config)
    assert c.status == 0, "succeeds"
    assert c.config_field("WALG_S3_PREFIX") == f"s3://backups-bucket/us-east-2/postgres/{SYSID}", (
        "archives under the cluster's system identifier"
    )
    assert c.config_field("AWS_REQUEST_CHECKSUM_CALCULATION") == "WHEN_SUPPORTED", (
        "sends a checksum with every upload"
    )
    assert c.config_field("S3_ENABLE_VERSIONING") == "disabled", (
        "never asks for the bucket's versioning"
    )
    assert c.config_field("WALG_S3_CA_CERT_FILE") == "/etc/wal-g/ca-certificates.crt", (
        "verifies the bucket against the host's CA bundle"
    )
    assert c.files.read_bytes(walg.HOST_CA_BUNDLE) == c.files.read_bytes(
        f"{walg.WALG_DIR}/ca-certificates.crt"
    ), "copies the host's CA bundle beside the config"
    assert c.config_field("WALG_UPLOAD_CONCURRENCY") == "", (
        "sets no upload concurrency, which each command sets"
    )
    assert c.config_field("WALG_PGP_KEY") == "", "has no encryption key"
    assert c.files.mode(CONFIG) == 0o400, "is readable by its owner alone"
    assert c.runner.ran(f"chown 999:999 {c.files.path(CONFIG)}"), (
        "hands it to the container's postgres user"
    )
    assert not c.exists(f"{walg.WALG_DIR}/1234.json"), "removes another cluster's config"
    assert c.files.read_text(f"{walg.WALG_DIR}/wal-g-version") == "v3.0.10\n", (
        "hands archive_command the pinned WAL-G"
    )
    assert walg.walg_config_archive(c.h, SYSID) == SYSID, "names the archive"
    assert not any("EXAMPLESECRET" in line for line in c.runner.lines), (
        "keeps the secret out of every argv"
    )


def test_a_host_without_a_ca_bundle(case):
    c = case("v3.0.10", "on")
    c.files.remove(walg.HOST_CA_BUNDLE)
    c.run(walg.write_walg_config)
    assert c.status != 0, "fails"
    assert not c.exists(CONFIG), "writes no config"


def test_a_new_pin_not_installed_yet(case):
    c = case("v3.0.10", "on")
    c.run(walg.write_walg_config)
    node_env = "/opt/fil-one/nodes/testnode/node.env"
    c.files.write(node_env, c.files.read_text(node_env).replace("v3.0.10", "v3.0.11"))
    c.run(walg.write_walg_config)
    assert c.exists(CONFIG), "still renders the config"
    assert c.files.read_text(f"{walg.WALG_DIR}/wal-g-version") == "v3.0.10\n", (
        "keeps archive_command on the installed WAL-G"
    )
    assert c.said("Run scripts/host/install-tools.py"), "says to install it"


def test_postgres_not_running(case):
    c = case("v3.0.10", "on")
    c.runner.container = ""
    c.run(walg.write_walg_config)
    assert c.status != 0, "fails"
    c.run(walg.refresh_walg_config)
    assert c.status == 0, "a refresh only warns"
    assert c.said("could not render WAL-G's config"), "and says so"


def test_an_encryption_key(case):
    c = case("v3.0.10", "on")
    c.runner.bao["pgp_public_key"] = PUBLIC_KEY
    c.run(walg.write_walg_config)
    assert c.status == 0, "succeeds"
    assert c.config_field("WALG_PGP_KEY").rstrip("\n") == PUBLIC_KEY, "encrypts to it"
    digest = hashlib.sha256(f"{PUBLIC_KEY}\n".encode()).hexdigest()[:16]
    assert (
        c.config_field("WALG_S3_PREFIX")
        == f"s3://backups-bucket/us-east-2/postgres/{SYSID}-pgp-{digest}"
    ), "starts an archive of its own"


def test_a_private_key_in_pgp_public_key(case):
    c = case("v3.0.10", "on")
    c.run(walg.write_walg_config)
    c.runner.bao["pgp_public_key"] = PRIVATE_KEY
    c.run(walg.write_walg_config)
    assert c.status != 0, "is refused"
    assert c.said("is not one ASCII-armoured PGP public key block"), "says why"
    assert c.config_field("WALG_PGP_KEY") == "", "leaves the plaintext config as it was"
    assert not any(
        "PRIVATE" in c.files.read_or(f"{walg.WALG_DIR}/{name}")
        for name in c.files.listdir(walg.WALG_DIR)
    ), "and writes no private key anywhere"


def test_openbao_answers_the_key_fields_then_not_the_document(case):
    c = case("v3.0.10", "on")
    c.runner.bao["pgp_public_key"] = PUBLIC_KEY
    c.run(walg.write_walg_config)
    # Only the JSON read fails: the field reads go on answering.
    c.runner.bao_json_down = True
    c.run(walg.write_walg_config)
    assert c.status != 0, "fails"
    assert c.said("could not read the archive's encryption key"), "says why"
    assert c.config_field("WALG_PGP_KEY") != "", "keeps the encrypted config, not a plaintext one"


# --- The archiver's metrics ----------------------------------------------------


def test_the_archivers_state(case):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = "on f 120 3 1700000100 1700000050 2 1700000000"
    c.run(walg.stamp_postgres_archive)
    assert c.metric("postgres_wal_archived_total 120"), "reports the segments archived"
    assert c.metric("postgres_wal_archive_failed_total 3"), "reports the failures"
    assert c.metric("postgres_wal_archive_pending 2"), "reports the segments waiting"
    assert c.metric("postgres_wal_archive_oldest_pending_timestamp 1700000000"), (
        "reports when the oldest became ready"
    )
    assert c.no_metric("postgres_wal_archive_discarding_since_timestamp"), "reports no off switch"


def test_nothing_waiting(case):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = "on f 120 0 1700000100 0 0 0"
    c.run(walg.stamp_postgres_archive)
    assert c.no_metric("postgres_wal_archive_oldest_pending_timestamp"), "reports no oldest segment"


def test_the_off_switch(case):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = "on f 120 0 1700000100 0 0 0"
    c.write(RECORD, f"{SYSID}\n")
    c.claim()
    c.touch(walg.WALG_DISCARD)
    c.run(walg.stamp_postgres_archive)
    assert re.search(
        r"^postgres_wal_archive_discarding_since_timestamp [0-9]",
        c.files.read_text(ARCHIVE_PROM),
        re.M,
    ), "reports since when it is set"
    assert not c.exists(RECORD), "forgets the archive's base backup, so a new one follows"
    assert not c.exists(CLAIM), "and drops a running backup's claim"
    assert not c.claim(), "a backup's claim fails while it is set"
    c.runner.timer_enabled = True
    c.run(walg.write_walg_config)
    c.run(walg.request_postgres_backup)
    assert not c.called(r"^systemctl start"), "starts no base backup while it is set"


@pytest.mark.parametrize(
    ("row", "standby"),
    [("on t 0 0 0 0 0 0", True), ("off f 0 0 0 0 0 0", False)],
    ids=["a standby", "the running server has archiving off"],
)
def test_a_server_that_does_not_archive(case, row, standby):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = row
    c.touch(ARCHIVE_PROM)
    c.write(RECORD, f"{SYSID}\n")
    c.run(walg.stamp_postgres_archive)
    assert not c.exists(ARCHIVE_PROM), "reports no archive"
    assert not c.exists(RECORD), (
        "forgets the archive's base backup, so a promotion starts one"
        if standby
        else "forgets the archive's base backup"
    )


def test_postgres_does_not_answer(case):
    c = case("v3.0.10", "on")
    c.write(ARCHIVE_PROM, "stale\n")
    c.write(RECORD, f"{SYSID}\n")
    c.run(walg.stamp_postgres_archive)
    assert c.status == 0, "only warns"
    assert c.files.read_text(ARCHIVE_PROM) == "stale\n", (
        "leaves the last report, whose age goes on growing"
    )
    assert c.recorded(SYSID), "keeps the record of the base backup"


# --- Docker or Postgres not answering in time ------------------------------------
# Reconcile reads Postgres under the deploy lock, so a Docker daemon that has
# stopped answering must not hold those reads past their deadline. Each case
# shortens it; the runner answers a hung call as killed at its deadline.


def _docker_calls_had_deadline(c: Case, wait: float) -> bool:
    calls = [call for call in c.runner.named("docker")]
    return bool(calls) and all(call.timeout == wait for call in calls) and not c.clock.slept


def test_docker_not_listing_containers_in_time(case):
    c = case("v3.0.10", "on")
    c.write(ARCHIVE_PROM, "stale\n")
    c.runner.timer_enabled = True
    c.runner.docker_hangs.add("ps")
    c.env["FILONE_POSTGRES_WAL_DOCKER_WAIT"] = "0.2"
    c.run(walg.stamp_postgres_archive)
    assert c.status == 0, "the archiver's state only warns"
    assert c.said("could not ask Docker whether Postgres is running"), "and says why"
    assert c.files.read_text(ARCHIVE_PROM) == "stale\n", "and leaves the last report"
    c.run(walg.refresh_walg_config)
    assert c.said("could not render WAL-G's config"), "a config refresh only warns"
    c.run(walg.request_postgres_backup)
    assert c.status == 0, "a backup request gives up"
    assert not c.called(r"^systemctl start"), "and starts none"
    assert _docker_calls_had_deadline(c, 0.2), "each at the deadline"


def test_docker_not_answering_an_exec_in_time(case):
    c = case("v3.0.10", "on")
    c.write(ARCHIVE_PROM, "stale\n")
    c.runner.timer_enabled = True
    c.runner.docker_hangs.add("exec")
    c.env["FILONE_POSTGRES_WAL_DOCKER_WAIT"] = "0.5"
    c.run(walg.stamp_postgres_archive)
    assert c.status == 0, "the archiver's state only warns"
    assert c.said("could not read the WAL archiver's state"), "and says why"
    assert c.files.read_text(ARCHIVE_PROM) == "stale\n", "and leaves the last report"
    c.run(walg.refresh_walg_config)
    assert c.said("could not render WAL-G's config"), "a config refresh only warns"
    c.run(walg.request_postgres_backup)
    assert not c.called(r"^systemctl start"), "a backup request starts none"
    assert _docker_calls_had_deadline(c, 0.5), "each at the deadline"


def test_psql_not_answering_in_time(case):
    c = case("v3.0.10", "on")
    c.write(ARCHIVE_PROM, "stale\n")
    c.runner.timer_enabled = True
    c.run(walg.write_walg_config)
    c.runner.psql_hangs = True
    c.env["FILONE_POSTGRES_WAL_DOCKER_WAIT"] = "0.5"
    c.clear_calls()
    c.run(walg.stamp_postgres_archive)
    assert c.status == 0, "the archiver's state only warns"
    assert c.said("could not read the WAL archiver's state from Postgres (status 137)"), (
        "and says why, with the status"
    )
    c.run(walg.request_postgres_backup)
    assert not c.called(r"^systemctl start"), (
        "a backup request, past the system identifier, starts none"
    )
    assert _docker_calls_had_deadline(c, 0.5), "each at the deadline"


# --- A report that cannot be written ---------------------------------------------
# reconcile.py writes the report before it fetches, so a report it cannot
# write must not end the pass.


def test_a_report_that_cannot_be_written(case, monkeypatch):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = "on f 120 0 1700000100 0 0 0"
    c.write("/mnt/fil-one/control/state/not-a-directory", "")
    blocked = "/mnt/fil-one/control/state/not-a-directory/metrics"

    def in_blocked_dir(n: Node) -> None:
        n.metrics_dir = blocked
        walg.stamp_postgres_archive(n)

    c.run(in_blocked_dir)
    assert c.status == 0, "a directory that cannot be made does not end the pass"
    assert c.said(f"could not create a file in {blocked}"), "and says why"

    c.write(ARCHIVE_PROM, "stale\n")
    real_replace = os.replace
    destination = c.files.path(ARCHIVE_PROM)

    def failing_replace(source, target, *args, **kwargs):
        if os.fspath(target) == destination:
            raise OSError(5, "Input/output error")
        return real_replace(source, target, *args, **kwargs)

    monkeypatch.setattr(os, "replace", failing_replace)
    c.run(walg.stamp_postgres_archive)
    monkeypatch.undo()
    assert c.status == 0, "a file that cannot be moved into place does not end the pass"
    assert c.said(f"could not write {ARCHIVE_PROM}"), "and says why"
    assert c.files.read_text(ARCHIVE_PROM) == "stale\n", "leaves the last report"
    assert not [n for n in c.files.listdir(METRICS) if n.startswith(".postgres-archive.")], (
        "and no file aside"
    )


# --- Base backups: the record, the stamp and the requests --------------------------


def test_the_record_of_the_last_base_backup():
    assert walg.postgres_backup_record() == "/run/fil-one/walg/basebackup-archive", (
        "is on tmpfs beside the off switch, so a reboot clears it with the switch"
    )


def test_stamping_a_base_backup(case):
    c = case("v3.0.10", "on")
    c.run(walg.write_walg_config)
    c.claim()
    ok = c.run(walg.stamp_postgres_backup_success, SYSID)
    assert ok is True, "succeeds with the run's claim in place"
    assert c.recorded(SYSID), "records the archive"
    assert c.stamped(), "stamps its time"
    assert not c.exists(CLAIM), "and drops the claim"
    c.files.remove(BACKUP_PROM)
    ok = c.run(walg.stamp_postgres_backup_success, SYSID)
    assert ok is False, "fails once a pass has dropped the claim"
    assert not c.exists(RECORD), "forgetting the record"
    assert not c.exists(BACKUP_PROM), "and stamping nothing"
    c.write(RECORD, f"{SYSID}\n")
    c.claim()
    c.touch(walg.WALG_DISCARD)
    ok = c.run(walg.stamp_postgres_backup_success, SYSID)
    assert ok is False, "fails while the off switch is set"
    assert not c.exists(RECORD) and not c.exists(CLAIM), "forgetting the record and the claim"
    assert not c.exists(BACKUP_PROM), "and stamping nothing"


def test_archiving_turned_on_no_base_backup_yet(case):
    c = case("v3.0.10", "on")
    c.run(walg.write_walg_config)
    c.run(walg.sync_postgres_backups)
    assert c.called(r"^systemctl enable --now filone-postgres-backup\.timer"), "enables the timer"
    assert c.runner.ran(START), "starts a first base backup"
    c.clear_calls()
    c.write(RECORD, f"{SYSID}\n")
    c.run(walg.sync_postgres_backups)
    assert not c.called(r"^systemctl start"), "starts none once the archive has one"
    c.runner.bao["pgp_public_key"] = PUBLIC_KEY
    c.run(walg.write_walg_config)
    c.run(walg.sync_postgres_backups)
    assert c.runner.ran(START), "starts one for a new archive"


def test_a_base_backup_already_running(case):
    c = case("v3.0.10", "on")
    c.runner.timer_enabled = True
    c.runner.service_state = "activating"
    c.run(walg.write_walg_config)
    c.run(walg.request_postgres_backup)
    assert not c.called(r"^systemctl start"), "starts no second one"


def _hold(c: Case) -> int:
    """Hold the base backup lock as a run by hand's process does."""
    c.touch(walg.POSTGRES_BACKUP_LOCK)
    fd = os.open(c.files.path(walg.POSTGRES_BACKUP_LOCK), os.O_WRONLY)
    fcntl.flock(fd, fcntl.LOCK_EX)
    return fd


def test_a_base_backup_run_by_hand(case):
    c = case("v3.0.10", "on")
    c.runner.timer_enabled = True
    holder = _hold(c)
    try:
        c.run(walg.write_walg_config)
        c.run(walg.request_postgres_backup)
        assert not c.called(r"^systemctl start"), (
            "makes a pass start none, which would wait and take a second"
        )
        assert c.runner.named("systemctl")[-1].has("show") and c.h.locks.held == {}, (
            "found from its lock"
        )
    finally:
        os.close(holder)
    c.run(walg.request_postgres_backup)
    assert c.runner.ran(START), "once it is over and recorded none, a pass starts one"


@pytest.mark.skipif(shutil.which("flock") is None, reason="no flock here")
def test_a_base_backup_run_by_hand_with_the_real_lock(case):
    c = case("v3.0.10", "on")
    c.runner.timer_enabled = True
    # The unit's ExecStopPost, with the lock moved to the case's and docker
    # replaced by a command that says it ran.
    stop_post = next(
        line[len("ExecStopPost=-") :]
        for line in UNIT.read_text().split("\n")
        if line.startswith("ExecStopPost=-")
    )
    argv = stop_post.replace(
        walg.POSTGRES_BACKUP_LOCK, c.files.path(walg.POSTGRES_BACKUP_LOCK)
    ).split()
    argv[0] = shutil.which("flock") or "flock"
    flock_part = argv[: argv.index("/usr/bin/docker")]

    def stop_post_removes() -> bool:
        return subprocess.run([*flock_part, "true"], check=False).returncode == 0

    c.run(walg.write_walg_config)
    # This process holds the lock, as the hand run's does.
    holder = _hold(c)
    try:
        c.run(walg.request_postgres_backup)
        assert not c.called(r"^systemctl start"), "makes a pass start none"
        assert not stop_post_removes(), "and keeps a stopped unit from removing its container"
    finally:
        os.close(holder)
    assert stop_post_removes(), (
        "a stopped unit removes a container left behind once the lock is free"
    )
    c.run(walg.request_postgres_backup)
    assert c.runner.ran(START), "and a pass then starts a base backup"


def test_the_base_backup_unit():
    lines = UNIT.read_text().split("\n")
    assert (
        f"ExecStopPost=-/usr/bin/flock -n {walg.POSTGRES_BACKUP_LOCK} "
        "/usr/bin/docker rm -f filone-postgres-backup"
    ) in lines, "removes a container left behind only while no run holds the lock"
    assert any(line.endswith(f"docker rm -f {walg.POSTGRES_BACKUP_CONTAINER}") for line in lines), (
        "and names the container the script runs"
    )


def test_a_standbys_timer_pass(case):
    c = case("v3.0.10", "on")
    c.runner.timer_enabled = True
    c.runner.psql_state = "on t"
    c.run(walg.write_walg_config)
    c.run(walg.request_postgres_backup)
    assert not c.called(r"^systemctl start"), "starts no base backup"


def test_the_base_backups_container(case):
    c = case("v3.0.10", "on")
    ok = c.run(walg.postgres_base_backup, "cid-postgres", SYSID)
    assert ok is True, "succeeds"
    assert c.runner.ran("docker rm -f filone-postgres-backup"), "removes one a killed run left"
    run = " ".join(c.runner.named("docker")[-1].argv)
    assert re.search(r"^docker run .* sha256:postgres-image ", run), (
        "runs the Postgres container's own image"
    )
    assert re.search(r"^docker run .* --volumes-from cid-postgres:ro ", run), (
        "mounts what Postgres mounts, read-only"
    )
    assert re.search(
        r"^docker run .* --network container:cid-postgres .* -e PGHOST=127\.0\.0\.1 ", run
    ), "reaches Postgres on its loopback"
    assert re.search(r"^docker run .* --user 999:999 ", run), "as the postgres user"
    assert re.search(r"^docker run .* --memory 1g --memory-swap 1g ", run), (
        "bounded in memory, swap included"
    )
    assert re.search(r"^docker run .* --cpus 2 ", run), "and in CPU"
    assert re.search(r"^docker run .* -e WALG_UPLOAD_CONCURRENCY=2 ", run), "uploads two at a time"
    assert re.search(
        r"^docker run .* --entrypoint timeout sha256:postgres-image -k 300 41400 ", run
    ), "gives up inside the container"
    assert run.endswith(
        f" /opt/wal-g/v3.0.10/wal-g --config /etc/wal-g/{SYSID}.json "
        "backup-push /var/lib/postgresql/18/docker"
    ), "pushes the data directory with the cluster's config"
    c.runner.run_status = 1
    ok = c.run(walg.postgres_base_backup, "cid-postgres", SYSID)
    assert ok is False, "passes on WAL-G's failure"


# --- backup-postgres.py ------------------------------------------------------------


def test_backup_postgres(case):
    c = case("v3.0.10", "on")
    takes: list[tuple[str, float | None]] = []
    real_host = c.host

    def host() -> tuple[Host, Output]:
        h, output = real_host()
        take = h.locks.take

        def recording(path: str, wait: float | None) -> bool:
            takes.append((path, wait))
            return take(path, wait)

        h.locks.take = recording  # type: ignore[method-assign]
        return h, output

    c.host = host  # type: ignore[method-assign]
    c.backup()
    assert c.status == 0, "succeeds"
    assert takes == [(walg.POSTGRES_BACKUP_LOCK, 600)], (
        "waits up to ten minutes for another run's lock"
    )
    assert c.exists(CONFIG), "renders the config first"
    assert c.called(r"^docker run .* backup-push "), "pushes a base backup"
    assert c.recorded(SYSID), "records the archive"
    assert c.stamped(), "stamps its time"
    assert not c.exists(CLAIM), "leaves no claim behind"
    assert c.exists(walg.POSTGRES_BACKUP_LOCK), "holds the lock in the run directory"
    assert not c.runner.run_held_lock, "and keeps it from the docker client"


def test_backup_postgres_after_a_failed_run(case):
    c = case("v3.0.10", "on")
    c.runner.run_status = 1
    c.backup()
    assert c.status != 0, "the failed run fails"
    assert c.exists(CLAIM), "leaving its claim"
    c.runner.run_status = 0
    c.backup()
    assert c.status == 0, "the next run succeeds"
    assert c.recorded(SYSID), "and records the archive"


def test_backup_postgres_on_a_node_that_does_not_archive(case):
    c = case("v3.0.10", "off")
    c.backup()
    assert c.status == 0, "succeeds"
    assert c.said("does not archive"), "says why it took none"
    assert not c.runner.named("docker"), "asks Docker nothing"


def test_backup_postgres_while_another_run_holds_the_lock(case):
    c = case("v3.0.10", "on")
    holder = _hold(c)
    try:
        c.backup()
    finally:
        os.close(holder)
    assert c.status != 0, "fails"
    assert c.said("fuser -v"), "and says what to look at"
    assert not c.called(r"^docker run"), "pushes nothing"
    assert c.clock.now - 1_700_000_000 >= 600, "after waiting its ten minutes"


def test_backup_postgres_with_the_off_switch_set(case):
    c = case("v3.0.10", "on")
    c.touch(walg.WALG_DISCARD)
    c.backup()
    assert c.status != 0, "fails"
    assert c.said("discard-wal is set"), "says why"
    assert not c.called(r"^docker run"), "pushes nothing"


def test_backup_postgres_on_a_standby(case):
    c = case("v3.0.10", "on")
    c.runner.psql_state = "on t"
    c.backup()
    assert c.status == 0, "succeeds"
    assert c.said("Postgres is a standby"), "says the primary takes them"
    assert not c.called(r"^docker run"), "pushes nothing"
    assert not c.exists(BACKUP_PROM), "stamps nothing"


def test_backup_postgres_with_the_servers_archiving_still_off(case):
    c = case("v3.0.10", "on")
    c.runner.psql_state = "off f"
    c.backup()
    assert c.status != 0, "fails"
    assert c.said("archive_mode=off"), "says so"
    assert not c.called(r"^docker run"), "pushes nothing"


def test_backup_postgres_when_walg_fails(case):
    c = case("v3.0.10", "on")
    c.runner.run_status = 1
    c.backup()
    assert c.status != 0, "fails"
    assert not c.exists(RECORD), "records nothing"
    assert not c.exists(BACKUP_PROM), "stamps nothing"


def test_backup_postgres_with_the_off_switch_set_while_it_runs(case):
    c = case("v3.0.10", "on")
    c.run(walg.write_walg_config)
    c.write(RECORD, f"{SYSID}\n")
    c.runner.during_run = lambda: c.touch(walg.WALG_DISCARD)
    c.backup()
    assert c.status != 0, "fails"
    assert c.said("the archive gained a gap while it ran"), "says the backup does not count"
    assert not c.exists(RECORD), "forgets the earlier base backup"
    assert not c.exists(BACKUP_PROM), "stamps nothing"


def test_backup_postgres_when_a_pass_finds_the_switch_set_and_it_is_cleared_again(case):
    c = case("v3.0.10", "on")
    c.runner.psql_archiver = "on f 120 0 1700000100 0 0 0"

    def pass_sees_switch() -> None:
        # A reconcile pass, from inside WAL-G's upload: the off switch is set,
        # a pass finds it, and it is cleared again.
        c.touch(walg.WALG_DISCARD)
        h, _ = c.host()
        walg.stamp_postgres_archive(node_mod.load(h))
        c.files.remove(walg.WALG_DISCARD)

    c.runner.during_run = pass_sees_switch
    c.backup()
    assert c.status != 0, "fails"
    assert not c.exists(walg.WALG_DISCARD), "with the switch clear again"
    assert not c.exists(RECORD), "records nothing"
    assert not c.exists(BACKUP_PROM), "stamps nothing"
    c.runner.during_run = None
    c.runner.timer_enabled = True
    c.clear_calls()
    c.run(walg.request_postgres_backup)
    assert c.runner.ran(START), "and the next pass starts another"


# --- The wrapper -----------------------------------------------------------------
# Each node that pins WAL-G, from a copy pointed at the case's directory in
# place of /etc/wal-g and /opt/wal-g, with pg_controldata stubbed, run with the
# real sh as Postgres runs it. The fake WAL-G records its concurrency and
# arguments.

WRAPPED_NODES = sorted(
    str(path.parent.relative_to(NODES))
    for path in NODES.glob("*/*/node.env")
    if re.search(r"^WALG_VERSION=", path.read_text(), re.M)
)


def test_some_node_pins_walg():
    assert WRAPPED_NODES, "some node pins WAL-G, so the wrapper cases ran"


@pytest.mark.parametrize("node", WRAPPED_NODES)
def test_archive_command(tmp_path, node):
    node_dir = NODES / node
    wrapper = node_dir / "platform" / "config" / "postgres" / "wal-push.sh"
    compose = (node_dir / "platform" / "compose.yml").read_text()
    assert os.access(wrapper, os.X_OK), "has a wrapper"
    assert "archive_command=/usr/local/bin/filone-wal-push %p" in compose, "compose.yml runs it"
    assert re.search(r"^ +source: /usr/local/lib/fil-one/wal-g$", compose, re.M), (
        "compose.yml binds the installed WAL-G into Postgres"
    )
    assert re.search(r"^ +source: /run/fil-one/walg$", compose, re.M), (
        "and the directory its config is rendered in"
    )
    # archive_timeout moves with the mode: 0 while it is off, so the segments it
    # would cut do not count as WAL the node wrote.
    mode_and_timeout = "".join(
        line.split("=", 1)[1] + " "
        for line in (node_dir / "platform" / "versions.env").read_text().split("\n")
        if line.startswith(("POSTGRES_ARCHIVE_MODE=", "POSTGRES_ARCHIVE_TIMEOUT="))
    )
    assert mode_and_timeout in ("on 60 ", "off 0 "), (
        "versions.env sets the mode and the timeout together"
    )

    w = tmp_path / "wrapper"
    for sub in ("etc", "opt/v3.0.10", "bin", "data"):
        (w / sub).mkdir(parents=True)
    (w / "wal-push.sh").write_text(
        wrapper.read_text().replace("/etc/wal-g", f"{w}/etc").replace("/opt/wal-g", f"{w}/opt")
    )
    pg_controldata = w / "bin" / "pg_controldata"
    pg_controldata.write_text(f'#!/bin/sh\necho "Database system identifier:           {SYSID}"\n')
    fake_walg = w / "opt" / "v3.0.10" / "wal-g"
    fake_walg.write_text(f'#!/bin/sh\necho "$WALG_UPLOAD_CONCURRENCY $*" >"{w}/pushed"\n')
    pg_controldata.chmod(0o755)
    fake_walg.chmod(0o755)
    pushed = w / "pushed"
    env = {**os.environ, "PATH": f"{w}/bin:{os.environ.get('PATH', '')}"}

    def push() -> subprocess.CompletedProcess[str]:
        pushed.unlink(missing_ok=True)
        return subprocess.run(
            ["sh", str(w / "wal-push.sh"), "pg_wal/000000010000000000000001"],
            cwd=w / "data",
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    result = push()
    assert result.returncode == 1, "fails, counted, with no WAL-G version yet"
    assert "no WAL-G version" in result.stderr, "and says so"
    (w / "etc" / "wal-g-version").write_text("v3.0.11\n")
    assert push().returncode == 1, "fails, counted, when that version is not installed"
    (w / "etc" / "wal-g-version").write_text("v3.0.10\n")
    result = push()
    assert result.returncode == 1, "fails, counted, with no config for this cluster"
    assert f"no WAL-G config for cluster {SYSID}" in result.stderr, "and names the cluster"
    (w / "etc" / f"{SYSID}.json").write_text("{}\n")
    result = push()
    assert result.returncode == 0, "pushes with the cluster's config"
    assert (
        pushed.read_text()
        == f"1 --config {w}/etc/{SYSID}.json wal-push pg_wal/000000010000000000000001\n"
    ), "runs the pinned WAL-G on the segment, one upload at a time"
    (w / "etc" / "discard-wal").touch()
    result = push()
    assert result.returncode == 0, "the off switch reports the segment archived"
    assert not pushed.exists(), "without running WAL-G"
    assert "is discarded, not archived" in result.stderr, "and says it was discarded"
