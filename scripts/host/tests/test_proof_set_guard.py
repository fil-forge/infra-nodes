"""The rule that only provision-apps lets a Piri create a proof set.

The Python form of proof-set-guard.test.sh, less its two checks on
provision-apps.sh itself. Covers both halves: filone.lib's
write_new_proof_set_markers, which provision-apps runs before its deploy, and
the Piri entrypoint, which passes --require-existing-proof-set to every init
the marker does not allow.

The entrypoint is a shell script that runs in a container, so each case runs a
copy of the staging entrypoint with real sh, its absolute paths (/data/piri,
/keys, /usr/bin/piri, /proc/mounts and the rest) moved under a temporary
directory. A stub piri stands in for the binary: its init writes the
arguments it got to $STUB_STATE/init-args and acts on a fake database,
$STUB_STATE/db-proof-set. With a proof set there it writes a config naming
it; with none it creates proof set 7, unless it got
--require-existing-proof-set, and then refuses. The prod entrypoint must match
staging's apart from comments and its one extra flag, which the last case
checks.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import lib
from filone import node as node_mod
from filone.system import SubprocessRunner

NODES = Path(__file__).resolve().parents[3] / "nodes"
ENTRYPOINT = NODES / "staging/eu-central-3/apps/config/piri/entrypoint.sh"
PROD_ENTRYPOINT = NODES / "prod/us-east-2/apps/config/piri/entrypoint.sh"

# --- write_new_proof_set_markers -------------------------------------------------


class Docker(FakeRunner):
    """compose.yml's apps project: piri-<n> mounts /volumes/piri-<n> at /data/piri."""

    def cmd_docker(self, call: Call) -> str | None:
        if call.argv[1] == "compose" and "config" in call.argv:
            services = {
                f"piri-{i}": {
                    "volumes": [
                        {"type": "bind", "source": f"/volumes/piri-{i}", "target": "/data/piri"}
                    ]
                }
                for i in range(4)
            }
            return json.dumps({"services": services})
        return None


def test_write_new_proof_set_markers(tmp_path):
    root = str(tmp_path)
    files = MountedFiles(root)
    write_node(files)
    h, output = make_host(root, runner=Docker(), files=files)
    n = node_mod.load(h)
    for i in range(3):
        files.make_dirs(f"/volumes/piri-{i}")
    files.write("/volumes/piri-1/piri-config.toml", "[pdp]\nproof_set = 12\n")
    files.write("/volumes/piri-2/piri-config.toml", "[pdp]\n")

    lib.write_new_proof_set_markers(n, "piri-0", "piri-1", "piri-2", "piri-3")

    marker = "/volumes/piri-0/allow-new-proof-set"
    assert files.is_file(marker), "allows a Piri with no config"
    assert files.mode(marker) == 0o644, "writes the marker mode 0644"
    assert os.stat(files.path(marker)).st_uid == os.getuid(), (
        "writes it as the running user, root on a node"
    )
    assert not files.exists("/volumes/piri-1/allow-new-proof-set"), (
        "does not allow a Piri whose config names a proof set"
    )
    assert files.is_file("/volumes/piri-2/allow-new-proof-set"), (
        "allows a Piri whose config names no proof set"
    )
    assert not files.exists("/volumes/piri-3"), "skips a Piri whose data directory does not exist"
    assert "piri-0: allowed to create a proof set" in output.getvalue(), (
        "says which Piris it allowed"
    )


# --- The entrypoint --------------------------------------------------------------

STUB_PIRI = """#!/usr/bin/env bash
case "$1" in
  version) cat "$STUB_STATE/version" 2>/dev/null; exit 0 ;;
  serve) echo serve >>"$STUB_STATE/calls"; exit 0 ;;
  init) ;;
  *) exit 2 ;;
esac
printf '%s\\n' "$0" "$@" >"$STUB_STATE/init-args"
echo init >>"$STUB_STATE/calls"
guarded=""
for arg in "$@"; do [ "$arg" = --require-existing-proof-set ] && guarded=1; done
[ -f "$STUB_STATE/init-fails" ] && { echo "init: chain RPC unreachable" >&2; exit 1; }
if [ -f "$STUB_STATE/db-proof-set" ]; then
  proof_set="$(cat "$STUB_STATE/db-proof-set")"
elif [ -n "$guarded" ]; then
  echo "init: no proof set in the database and --require-existing-proof-set given" >&2
  exit 1
else
  proof_set=7
  echo "$proof_set" >"$STUB_STATE/db-proof-set"
  echo created >>"$STUB_STATE/calls"
fi
printf 'config_version = %s\\n[pdp]\\nproof_set = %s\\nlotus_auth_token = "secret"\\n' \\
  "$(cat "$STUB_STATE/version" 2>/dev/null || echo 1)" "$proof_set" >piri-config.toml
"""


@pytest.fixture(scope="module")
def stub_bin(tmp_path_factory) -> Path:
    bin_dir = tmp_path_factory.mktemp("bin")
    piri = bin_dir / "piri"
    piri.write_text(STUB_PIRI)
    piri.chmod(0o755)
    return bin_dir


class Entrypoint:
    """A fresh copy of the entrypoint and its directories for one case."""

    def __init__(self, root: Path, bin_dir: Path) -> None:
        self.root = root
        self.data = root / "data/piri"
        self.stub = root / "stub"
        self.status: int | None = None
        for directory in ("keys", "config", "run", "data/piri", "stub"):
            (root / directory).mkdir(parents=True, exist_ok=True)
        (root / "keys/piri.pem").write_text("key\n")
        (root / "keys/owner-wallet.hex").write_text("wallet\n")
        self.base_config.write_text("[server]\nport = 3000\n")
        (root / "mounts").write_text(f"tmpfs {root}/run tmpfs rw 0 0\n")
        lines = []
        for original in ENTRYPOINT.read_text().split("\n"):
            # As the bash test's sed: the first three everywhere, the rest once a line.
            line = original.replace("/usr/bin/piri", f"{bin_dir}/piri")
            line = line.replace("/keys/", f"{root}/keys/")
            line = line.replace(
                "/config/piri-base-config.toml", f"{root}/config/piri-base-config.toml"
            )
            line = line.replace("DATA_DIR=/data/piri", f"DATA_DIR={self.data}", 1)
            line = line.replace("TEMP_DIR=/tmp/piri", f"TEMP_DIR={root}/tmp", 1)
            line = line.replace("INIT_DIR=/run/piri-init", f"INIT_DIR={root}/run", 1)
            line = line.replace("/proc/mounts", f"{root}/mounts")
            lines.append(line)
        (root / "entrypoint.sh").write_text("\n".join(lines))

    @property
    def base_config(self) -> Path:
        return self.root / "config/piri-base-config.toml"

    def start(self) -> None:
        env = dict(os.environ)
        env.update(
            STUB_STATE=str(self.stub),
            PIRI_PDP_LOTUS_ENDPOINT="http://lotus.invalid/rpc/v1",
            PIRI_PDP_LOTUS_AUTH_TOKEN="secret",
            PUBLIC_URL="https://piri-0.example.invalid",
            REGISTRAR_URL="https://registrar.example.invalid",
            PLC_DIRECTORY_URL="https://plc.example.invalid",
            OPERATOR_EMAIL="ops@example.invalid",
            PIRI_DB_POSTGRES_URL="postgres://piri:x@postgres:5432/piri_0",
        )
        result = SubprocessRunner().run(
            "sh", str(self.root / "entrypoint.sh"), env=env, cwd=str(self.root)
        )
        self.status = result.status
        self.output = result.stdout + result.stderr

    # --- What happened ---------------------------------------------------------

    @property
    def succeeded(self) -> bool:
        return self.status == 0

    def allowed(self) -> None:
        (self.data / "allow-new-proof-set").touch()

    @property
    def has_marker(self) -> bool:
        return (self.data / "allow-new-proof-set").exists()

    def _calls(self) -> list[str]:
        path = self.stub / "calls"
        return path.read_text().split("\n") if path.exists() else []

    @property
    def ran_init(self) -> bool:
        return "init" in self._calls()

    @property
    def created(self) -> bool:
        return "created" in self._calls()

    @property
    def served(self) -> bool:
        return "serve" in self._calls()

    def _init_args(self) -> list[str]:
        path = self.stub / "init-args"
        return path.read_text().splitlines() if path.exists() else []

    @property
    def guarded(self) -> bool:
        return "--require-existing-proof-set" in self._init_args()

    def config_names(self, proof_set: int) -> bool:
        config = self.data / "piri-config.toml"
        return config.exists() and f"proof_set = {proof_set}" in config.read_text().split("\n")

    def said(self, text: str) -> bool:
        return text in self.output

    def forget_calls(self) -> None:
        for name in ("calls", "init-args"):
            (self.stub / name).unlink(missing_ok=True)

    def set_db_proof_set(self, proof_set: int | None) -> None:
        path = self.stub / "db-proof-set"
        if proof_set is None:
            path.unlink()
        else:
            path.write_text(f"{proof_set}\n")

    def expected_inputs(self) -> str:
        """The hash of init's inputs as the entrypoint computed it before the guard.

        The base config and init's arguments, which the stub recorded, less
        the guard. A re-run's timeout prefix is not in it, since timeout execs
        piri.
        """
        args = [a for a in self._init_args() if a != "--require-existing-proof-set"]
        data = self.base_config.read_bytes() + "".join(f"{a}\n" for a in args).encode()
        return hashlib.sha256(data).hexdigest()

    def stamp(self) -> str:
        return (self.data / "piri-init.stamp").read_text().rstrip("\n")


@pytest.fixture
def entry(tmp_path, stub_bin) -> Entrypoint:
    return Entrypoint(tmp_path / "case", stub_bin)


def test_first_start_allowed_by_provision_apps(entry):
    entry.allowed()
    entry.start()
    assert entry.succeeded, "succeeds"
    assert not entry.guarded, "runs init without the guard"
    assert entry.created, "creates a proof set"
    assert entry.config_names(7), "installs a config naming it"
    assert not entry.has_marker, "deletes the marker"
    assert entry.served, "serves"
    assert entry.stamp() == entry.expected_inputs(), (
        "writes the stamp of the inputs without the guard"
    )
    entry.forget_calls()
    entry.start()
    assert not entry.ran_init, "the next start finds the config current and skips init"
    assert entry.served, "the next start serves"


def test_first_start_without_the_marker_empty_database(entry):
    entry.start()
    assert not entry.succeeded, "fails"
    assert entry.guarded, "runs init with the guard"
    assert not entry.created, "creates no proof set"
    assert not (entry.data / "piri-config.toml").exists(), "installs no config"
    assert not entry.served, "does not serve"
    assert entry.said("A new Piri's first start is provision-apps.sh"), (
        "points at provision-apps.sh"
    )


def test_first_start_on_a_standby_after_a_failover(entry):
    # An empty data directory against the promoted database, which names the
    # proof set the active machine was proving.
    entry.set_db_proof_set(5)
    entry.start()
    assert entry.succeeded, "succeeds"
    assert entry.guarded, "runs init with the guard"
    assert not entry.created, "creates no proof set"
    assert entry.config_names(5), "installs a config naming the existing one"
    assert entry.stamp() == entry.expected_inputs(), (
        "writes the stamp of the inputs without the guard"
    )


def test_first_init_allowed_and_it_fails(entry):
    entry.allowed()
    (entry.stub / "init-fails").touch()
    entry.start()
    assert not entry.succeeded, "fails"
    assert entry.has_marker, "keeps the marker, so rerunning provision-apps.sh retries"
    (entry.stub / "init-fails").unlink()
    entry.forget_calls()
    entry.start()
    assert not entry.guarded, "the retry runs init without the guard"
    assert entry.created, "the retry creates the proof set"
    assert not entry.has_marker, "the retry deletes the marker"


def test_marker_next_to_a_config_that_names_a_proof_set(entry):
    entry.set_db_proof_set(7)
    entry.start()  # standby-style first start writes the config and stamp
    entry.forget_calls()
    entry.allowed()
    entry.start()
    assert entry.succeeded, "succeeds"
    assert not entry.has_marker, "deletes the marker"
    assert entry.said(f"deleting {entry.data}/allow-new-proof-set"), "warns about it"
    assert not entry.ran_init, "does not run init for it"


def test_rerun_after_inits_inputs_changed_with_a_stale_marker(entry):
    entry.set_db_proof_set(7)
    entry.start()
    entry.forget_calls()
    entry.base_config.write_text("[server]\nport = 3001\n")
    entry.allowed()
    entry.start()
    assert entry.succeeded, "succeeds"
    assert entry.guarded, "runs init with the guard"
    assert not entry.has_marker, "deletes the marker"
    assert entry.config_names(7), "keeps the proof set"
    assert entry.stamp() == entry.expected_inputs(), (
        "writes the stamp of the inputs without the guard"
    )


def test_rerun_against_a_database_that_lost_the_proof_set(entry):
    entry.set_db_proof_set(7)
    entry.start()
    entry.forget_calls()
    entry.set_db_proof_set(None)
    entry.base_config.write_text("[server]\nport = 3001\n")
    entry.start()
    assert entry.guarded, "runs init with the guard"
    assert not entry.created, "creates no proof set"
    assert entry.config_names(7), "leaves the config naming the old one"


def test_failed_rerun_records_the_attempt_without_the_guard(entry):
    entry.set_db_proof_set(7)
    entry.start()
    entry.forget_calls()
    (entry.stub / "version").write_text("2\n")  # the binary now writes config version 2
    (entry.stub / "init-fails").touch()
    entry.start()
    assert entry.served, "serves the existing config"
    assert entry.guarded, "runs init with the guard"
    failed = (entry.data / "piri-init.failed").read_text().split("\n")
    assert f"inputs={entry.expected_inputs()}" in failed, (
        "records the inputs without the guard in piri-init.failed"
    )


def _code_of(path: Path) -> list[str]:
    """The entrypoint less its comments and prod's --db-type=postgres line."""
    return [
        line
        for line in path.read_text().split("\n")
        if not re.match(r"[ \t\n\v\f\r]*#", line)
        and not re.fullmatch(r"[ \t\v\f\r]+--db-type=postgres \\", line)
    ]


def test_the_prod_entrypoint():
    assert _code_of(ENTRYPOINT) == _code_of(PROD_ENTRYPOINT), (
        "matches staging's code apart from --db-type"
    )
