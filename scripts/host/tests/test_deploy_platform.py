"""How deploy-platform.py applies a change to Alloy, and its node.env checks.

The Python form of deploy-platform.test.sh, and of lib.test.sh's checks on
deploy-platform.sh. Covers a change to Alloy's config file alone, which is
reloaded into the running Alloy with no gate, no stopped apps and no recreate;
a change to Alloy's definition, which still recreates it behind the gate with
the apps stopped; a reload Alloy refuses, which fails the deploy after the
rest of the platform has deployed, without recording Alloy's hash; and
staging's move to PostgreSQL 18 refused while the apps hold data, which fails
the deploy before it changes anything. Also that the Postgres WAL archive's
config is rendered before Postgres is recreated and again once the apps are
back, and its base backups are synced after the deploy stamps success.

As the bash test replaced lib.sh with a stub, the helpers the script calls in
filone.lib, filone.node, filone.openbao and filone.walg are replaced with
stubs that answer for OpenBao, compose and Docker; pdp-gate.py is a FakeRunner
command. Each case sets which services changed, whether Alloy's change is to
its config file alone, and whether Alloy refuses the reload. Every compose up,
gate, app stop and start, reload, hash record and stamp is appended to the
case's calls, in the bash stubs' words.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, MountedFiles, Output, make_host, write_node

from filone import lib, node, openbao, walg
from filone.node import Node
from filone.scripts import deploy_platform
from filone.system import Die, Result

NODES = Path(__file__).resolve().parents[3] / "nodes"

POSTGRES_18_REFUSAL = (
    "Postgres moves to the PostgreSQL 18 cluster in /var/lib/fil-one/postgresql, "
    "which holds none of the apps' data"
)


@dataclass
class Case:
    """One run: what it called, what it printed and how it exited."""

    calls: list[str] = field(default_factory=list)
    output: str = ""
    status: int = 0

    def called(self, pattern: str) -> bool:
        return any(re.fullmatch(pattern, line) for line in self.calls)

    def not_called(self, pattern: str) -> bool:
        return not self.called(pattern)

    def _lines(self, pattern: str) -> list[int]:
        return [i for i, line in enumerate(self.calls) if re.fullmatch(pattern, line)]

    def before(self, first: str, second: str) -> bool:
        """The first call is recorded before the second."""
        a, b = self._lines(first), self._lines(second)
        return bool(a and b) and a[0] < b[0]

    def again_after(self, first: str, second: str) -> bool:
        """The second call is recorded again after the first."""
        a, b = self._lines(first), self._lines(second)
        return bool(a and b) and a[0] < b[-1]

    def last_before(self, first: str, second: str) -> bool:
        """The last first call is recorded before the last second."""
        a, b = self._lines(first), self._lines(second)
        return bool(a and b) and a[-1] < b[-1]

    def said(self, text: str) -> bool:
        return text in self.output


class Gate(FakeRunner):
    """pdp-gate.py, logging as the stub pdp-gate.sh did."""

    def __init__(self, calls: list[str]) -> None:
        super().__init__()
        self.log = calls
        self.fails = 0

    def cmd_pdp_gate_py(self, call: Call) -> Result:
        self.log.append(f"gate {' '.join(call.argv[1:])}")
        return Result(self.fails)


@dataclass
class Stubs:
    """The bash test's stub lib.sh. Set changed and the flags before a run."""

    calls: list[str]
    changed: set[str] = field(default_factory=set)
    alloy_config_only: bool = False
    reload_fails: bool = False
    postgres_18_refused: bool = False
    ships_telemetry: bool = True
    # Not in the bash test: makes the forced recreate fail with this status.
    recreate_fails: int = 0

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        log = self.calls.append

        def require_reset_for_postgres_18(n: Node) -> None:
            log("postgres 18 check")
            if self.postgres_18_refused:
                raise Die(POSTGRES_18_REFUSAL)

        def compose_platform(n: Node, *args: str, **_: object) -> Result:
            if args[:2] == ("config", "--services"):
                return Result(0, "openbao\npostgres\ncaddy\nalloy\n")
            if args and args[0] in ("up", "pull"):
                log(" ".join(args))
                if self.recreate_fails and "--force-recreate" in args:
                    return Result(self.recreate_fails)
            return Result(0)

        def compose_config_hash(
            n: Node, compose: object, service: str = "", scope: str = ""
        ) -> str:
            return f"hash-{service}{'-' + scope if scope else ''}"

        def config_changed(n: Node, name: str, current: str) -> bool:
            return name.removeprefix("platform-") in self.changed

        def reload_alloy(n: Node) -> bool:
            log("reload alloy")
            if self.reload_fails:
                n.h.warn(
                    'ERROR: Alloy did not load the new config: unrecognized block name "bogus"'
                )
                return False
            return True

        def stop_apps(n: Node) -> bool:
            log("stop apps")
            n.stopped_apps[:] = ["filone-piri-0", "filone-ingot"]
            return True

        def logger(line: str):
            return lambda *_, **__: log(line)

        def quiet(*_: object, **__: object) -> None:
            return None

        for module, name, stub in (
            (node, "take_deploy_lock", quiet),
            (lib, "require_reset_for_postgres_18", require_reset_for_postgres_18),
            (lib, "create_volume_dirs", logger("create volume dirs")),
            (openbao, "write_openbao_env", logger("write openbao env")),
            (node, "node_ships_telemetry", lambda n: self.ships_telemetry),
            (node, "require_configured", quiet),
            (openbao, "bao_is_unsealed", lambda n: True),
            (openbao, "renew_bao_token", quiet),
            (openbao, "renew_ingot_regionkey_token", quiet),
            (openbao, "bao_get", lambda n, path, field: "value"),
            (lib, "render_template", lambda h, template, destination: False),
            (lib, "compose_platform", compose_platform),
            (lib, "image_differs", lambda n, compose, service: False),
            (lib, "compose_config_hash", compose_config_hash),
            (lib, "config_changed", config_changed),
            (lib, "caddy_only_caddyfile_changed", lambda n: False),
            (lib, "reload_caddy", logger("reload caddy")),
            (lib, "alloy_only_config_changed", lambda n: self.alloy_config_only),
            (lib, "reload_alloy", reload_alloy),
            (lib, "piri_containers", lambda h: ["filone-piri-0"]),
            (lib, "stop_apps", stop_apps),
            (lib, "start_apps", logger("start apps")),
            (lib, "wait_healthy", quiet),
            (lib, "config_hash_record", lambda n, name, value: log(f"record {name} {value}")),
            (lib, "stamp_deploy_success", lambda n, project: log(f"stamp {project}")),
            (openbao, "request_openbao_snapshot", quiet),
            (walg, "refresh_walg_config", logger("refresh walg config")),
            (walg, "sync_postgres_backups", logger("sync postgres backups")),
        ):
            monkeypatch.setattr(module, name, stub)


def run_main(h, output: Output) -> int:
    """main as the entry point runs it: a Die prints ERROR: and sets the status."""
    try:
        return deploy_platform.main(h, []) or 0
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        return error.status
    finally:
        h.locks.release_all()


@pytest.fixture
def deploy(tmp_path, monkeypatch):
    """deploy(changed, alloy config only, reload fails, postgres 18 refused) -> Case."""

    def run(
        changed: str,
        alloy_config_only: bool,
        reload_fails: bool,
        postgres_18_refused: bool = False,
        recreate_fails: int = 0,
    ) -> Case:
        case = Case()
        stubs = Stubs(
            case.calls,
            set(changed.split()),
            alloy_config_only,
            reload_fails,
            postgres_18_refused,
            recreate_fails=recreate_fails,
        )
        stubs.install(monkeypatch)
        files = MountedFiles(str(tmp_path))
        write_node(files, node="test")
        h, output = make_host(str(tmp_path), runner=Gate(case.calls), files=files)
        case.status = run_main(h, output)
        case.output = output.getvalue()
        return case

    return run


# --- Cases ---------------------------------------------------------------------


def test_only_alloys_config_file_changed(deploy):
    c = deploy("alloy", True, False)
    assert c.called("reload alloy"), "reloads Alloy"
    assert c.not_called("gate .*"), "takes no gate"
    assert c.not_called("stop apps"), "stops no app"
    assert c.not_called("up -d --force-recreate.*"), "recreates nothing"
    assert c.called("record platform-alloy hash-alloy"), "records Alloy's hash"
    assert c.called("record platform-alloy-definition hash-alloy-definition"), (
        "records Alloy's definition"
    )
    assert c.called("stamp platform"), "stamps success"
    assert c.before("stamp platform", "sync postgres backups"), (
        "syncs the Postgres base backups after it stamps"
    )
    assert c.status == 0, "succeeds"


def test_alloys_definition_changed(deploy):
    c = deploy("alloy", False, False)
    assert c.not_called("reload alloy"), "does not reload Alloy"
    assert c.called("gate piri-0"), "takes the gate"
    assert c.called("stop apps"), "stops the apps"
    assert c.called("up -d --force-recreate alloy"), "recreates Alloy"
    assert c.called("start apps"), "starts the apps again"
    assert c.called("record platform-alloy hash-alloy"), "records Alloy's hash"
    assert c.status == 0, "succeeds"


def test_alloy_refuses_its_new_config_postgres_also_changed(deploy):
    c = deploy("alloy postgres", True, True)
    assert c.called("reload alloy"), "tries the reload"
    assert c.not_called("up -d --force-recreate.*alloy.*"), "does not recreate Alloy"
    assert c.called("up -d --force-recreate postgres"), "still recreates Postgres"
    assert c.called("record platform-postgres hash-postgres"), "records Postgres's hash"
    assert c.before("refresh walg config", "up -d --force-recreate postgres"), (
        "renders WAL-G's config before it recreates Postgres"
    )
    assert c.not_called("record platform-alloy .*"), "does not record Alloy's hash"
    assert c.not_called("record platform-alloy-definition .*"), "does not record Alloy's definition"
    assert c.not_called("stamp platform"), "stamps no success"
    assert c.status != 0, "fails"
    assert c.said('unrecognized block name "bogus"'), "passes on Alloy's error"


def test_the_move_to_postgresql_18_waits_for_an_app_reset(deploy):
    c = deploy("postgres", False, False, True)
    assert c.called("postgres 18 check"), "asks whether Postgres may move"
    assert c.not_called("(write openbao env|create volume dirs)"), (
        "reads no secret and creates no directory"
    )
    assert c.not_called("pull .*"), "pulls nothing"
    assert c.not_called("up .*"), "starts nothing"
    assert c.not_called("gate .*"), "takes no gate"
    assert c.not_called("stop apps"), "stops no app"
    assert c.not_called("record .*"), "records no hash"
    assert c.not_called("stamp platform"), "stamps no success"
    assert c.status != 0, "fails"
    assert c.said("which holds none of the apps' data"), "says why"


def test_postgres_changed_the_move_to_postgresql_18_allowed(deploy):
    c = deploy("postgres", False, False, False)
    assert c.called("postgres 18 check"), "asks whether Postgres may move"
    assert c.called("gate piri-0"), "recreates Postgres behind the gate"
    assert c.called("up -d --force-recreate postgres"), "recreates Postgres"
    assert c.again_after("start apps", "refresh walg config"), (
        "renders WAL-G's config again once the apps are back"
    )
    assert c.last_before("refresh walg config", "sync postgres backups"), (
        "renders it before it syncs the base backups, which read it"
    )
    assert c.status == 0, "succeeds"


# --- Not in the bash test --------------------------------------------------------


def test_a_failed_recreate_brings_the_apps_back(deploy):
    # The bash script's EXIT trap: the recreate's own status, no message of the
    # script's own, then the apps started again.
    c = deploy("postgres", False, False, recreate_fails=3)
    assert c.called("start apps"), "starts the apps again"
    assert c.not_called("record .*"), "records no hash"
    assert c.not_called("stamp platform"), "stamps no success"
    assert c.status == 3, "exits with the recreate's status"
    assert c.output.endswith("platform deploy failed; bringing Piri and Ingot back up\n"), (
        "says it brings the apps back"
    )
    assert "ERROR:" not in c.output, "adds no message of its own"


# --- lib.test.sh's checks on deploy-platform.sh ----------------------------------


def test_asks_before_anything_it_starts_or_stops(deploy):
    # lib.test.sh compared the line numbers of require_reset_for_postgres_18
    # and create_volume_dirs in deploy-platform.sh; this compares the calls.
    c = deploy("", False, False)
    assert c.before("postgres 18 check", "create volume dirs"), (
        "asks before anything it starts or stops"
    )


def _committed_node(tmp_path, name: str) -> Node:
    files = MountedFiles(str(tmp_path))
    env = (NODES / name / "node.env").read_text()
    write_node(files, node=name, node_env=env)
    for directory in ("/mnt/data/fil-one/control/state", "/mnt/data/fil-one/data"):
        files.make_dirs(directory)
    files.mount_roots.add("/mnt/data/fil-one/control/state")
    h, _ = make_host(str(tmp_path), files=files)
    return Node.load(h)


@pytest.mark.parametrize("name", ["staging/eu-central-3", "prod/us-east-2"])
def test_committed_node_env_passes_the_placeholder_checks(tmp_path, name):
    n = _committed_node(tmp_path, name)
    # deploy-platform checks the Grafana values only on a node that ships its
    # own telemetry, which staging does not.
    if not node.node_ships_telemetry(n):
        assert name == "staging/eu-central-3", f"{name}: ships its own telemetry"
        return
    for variable, placeholder in deploy_platform.TELEMETRY_PLACEHOLDERS:
        try:
            node.require_configured(n, variable, placeholder)
            result = "pass"
        except Die:
            result = "refuse"
        assert result == "pass", f"{variable} {placeholder}: pass"


@pytest.mark.parametrize(("variable", "placeholder"), deploy_platform.TELEMETRY_PLACEHOLDERS)
def test_a_value_left_at_its_placeholder(tmp_path, variable, placeholder):
    env = (NODES / "prod/us-east-2/node.env").read_text()
    env = re.sub(rf"(?m)^{variable}=.*$", f"{variable}={placeholder}", env)
    files = MountedFiles(str(tmp_path))
    write_node(files, node="prod/us-east-2", node_env=env)
    files.make_dirs("/mnt/data/fil-one/control/state")
    files.mount_roots.add("/mnt/data/fil-one/control/state")
    h, output = make_host(str(tmp_path), runner=FakeRunner(), files=files)
    status = run_main(h, output)
    assert status != 0, f"{variable} {placeholder}: refuse"
    assert output.getvalue().endswith(
        f"ERROR: {variable} is still the placeholder {placeholder}; "
        "set it in /opt/fil-one/nodes/prod/us-east-2/node.env\n"
    ), "names the value and where to set it"
