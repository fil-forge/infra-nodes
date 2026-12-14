"""reset-apps.py: empties the apps' data directories and drops their databases.

reset-apps.sh had no test file of its own; lib.test.sh's checks on it, which
grepped the script for the order of its steps and its refusals, are here as
runs of the script, with is_app_data_dir's cases. The rest covers the main
path and every refusal.
"""

from __future__ import annotations

import os

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone.node import is_app_data_dir
from filone.scripts import reset_apps
from filone.system import Die, Result

POSTGRES = "filone-platform-postgres-1"
PIRI0_DIR = "/mnt/fil-one/data/piri-0"
PIRI1_DIR = "/mnt/fil-one/data/piri-1"
INGOT_DIR = "/var/lib/fil-one/ingot"
SEGMENTS_DIR = "/mnt/data/fil-one/ingot-segments"


class Runner(FakeRunner):
    """Docker with Postgres, two Piris and Ingot running; systemd with the timer enabled."""

    def __init__(self) -> None:
        super().__init__()
        self.containers = ["filone-piri-1", "filone-piri-0", "filone-ingot", POSTGRES, "other"]
        self.running = {POSTGRES, "filone-piri-0", "filone-piri-1", "filone-ingot"}
        self.mounts: dict[tuple[str, str], str] = {
            ("filone-piri-0", "/data/piri"): PIRI0_DIR,
            ("filone-piri-1", "/data/piri"): PIRI1_DIR,
            ("filone-ingot", "/data"): INGOT_DIR,
        }
        self.databases = ["ingot", "piri_0", "piri_1"]
        self.timer_enabled = True
        self.timer_active = True
        self.ps_fails = False
        self.inspect_fails: set[str] = set()
        self.list_databases_fails = False
        self.drop_fails = False

    def cmd_docker(self, call: Call) -> Result | str | int | None:
        args = call.argv[1:]
        if args[:2] == ("ps", "-a"):
            return 1 if self.ps_fails else "".join(f"{c}\n" for c in self.containers)
        if args[:3] == ("inspect", "-f", "{{.State.Running}}"):
            if args[3] not in self.containers:
                return 1
            return "true\n" if args[3] in self.running else "false\n"
        if args[:2] == ("inspect", "-f"):
            container = args[3]
            if container in self.inspect_fails:
                return Result(1, "", f"Error: No such object: {container}\n")
            for (name, destination), source in self.mounts.items():
                if name == container and f'.Destination "{destination}"' in args[2]:
                    return f"{source}\n"
            return "\n"
        if args[0] == "stop":
            self.running.discard(args[1])
            return None
        if args[:2] == ("exec", POSTGRES) and "-At" in args:
            if self.list_databases_fails:
                return 1
            return "".join(f"{d}\n" for d in self.databases)
        if args[:2] == ("exec", POSTGRES) and "--quiet" in args:
            return 1 if self.drop_fails else None
        return None

    def cmd_systemctl(self, call: Call) -> int | None:
        args = call.argv[1:]
        if args[0] == "is-enabled":
            return 0 if self.timer_enabled else 1
        if args[0] == "is-active":
            return 0 if self.timer_active else 3
        if args[:2] == ("disable", "--now"):
            self.timer_enabled = self.timer_active = False
        if args == ("stop", "filone-reconcile.timer"):
            self.timer_active = False
        return None


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def setup(root: str, stage: str = "staging", runner: Runner | None = None):
    files = MountedFiles(root)
    write_node(
        files,
        node_env=f"FILONE_NODE=testnode\nSTAGE={stage}\nREGION_LABEL=t\nFILONE_TAKES_BACKUPS=false\n",
    )
    for directory in (PIRI0_DIR, PIRI1_DIR, INGOT_DIR):
        files.make_dirs(f"{directory}/lost+found")
        files.make_dirs(f"{directory}/blobs/ab")
        files.write(f"{directory}/blobs/ab/cd", "blob")
        files.write(f"{directory}/config.toml", "x")
    runner = runner or Runner()
    h, output = make_host(root, runner=runner, files=files)
    return h, output, runner, files


def refused(h, argv, message: str, **kwargs) -> None:
    with pytest.raises(Die) as error:
        reset_apps.main(h, argv, **kwargs)
    assert error.value.message == message, error.value.message


def changed_nothing(runner: Runner, files) -> None:
    assert not runner.named("systemctl"), "touches no timer"
    assert not any(c.has("stop") for c in runner.named("docker")), "stops no container"
    assert not any("DROP DATABASE" in c.line for c in runner.calls), "drops no database"
    assert files.exists(f"{PIRI0_DIR}/config.toml"), "empties no data directory"


def index(runner: Runner, text: str) -> int:
    return next(i for i, line in enumerate(runner.lines) if text in line)


# --- The main path -------------------------------------------------------------


def test_reset_with_yes(root):
    h, output, runner, files = setup(root)
    assert reset_apps.main(h, ["--yes"]) == 0
    text = output.stdout.getvalue()
    assert text.startswith(
        "=== reset apps (testnode, staging) ===\n"
        "  containers to stop, and the data directories to empty:\n"
        f"    filone-piri-0  {PIRI0_DIR}\n"
        f"    filone-piri-1  {PIRI1_DIR}\n"
        f"    filone-ingot  {INGOT_DIR}\n"
        "  databases to drop; provision-apps.py recreates them empty:\n"
        "    ingot\n    piri_0\n    piri_1\n"
        "  kept: OpenBao, the seal token, every key and wallet, the hilt proof\n"
        "[1/3] Stopping the apps\n"
        "  disabled filone-reconcile.timer\n"
        "  stopping filone-ingot\n"
        "  stopping filone-piri-0\n"
        "  stopping filone-piri-1\n"
        "[2/3] Dropping the databases\n"
        "  dropped ingot\n  dropped piri_0\n  dropped piri_1\n"
        "[3/3] Emptying the data directories\n"
        f"  emptied {PIRI0_DIR}\n  emptied {PIRI1_DIR}\n  emptied {INGOT_DIR}\n"
        "\n=== apps reset; they stay stopped ===\n"
    ), text
    assert "  3. scripts/host/provision-apps.py\n" in text, "names the next steps"
    assert "Type reset-" not in output.getvalue(), "asks nothing with --yes"
    for directory in (PIRI0_DIR, PIRI1_DIR, INGOT_DIR):
        assert files.listdir(directory) == ["lost+found"], f"empties {directory} but lost+found"
    assert runner.ran(
        f"docker exec {POSTGRES} psql -U admin -d admin -v ON_ERROR_STOP=1 --quiet "
        '-c DROP DATABASE IF EXISTS "piri_1" WITH (FORCE)'
    ), "drops each database with FORCE"
    assert runner.ran_matching(
        r"psql .* -At -c SELECT datname FROM pg_database WHERE datname ~ "
        r"'\^\(ingot\|piri\|piri_\[0-9\]\+\)\$' ORDER BY datname$"
    ), "lists only the app databases"
    assert runner.ran("systemctl stop filone-reconcile.service"), "stops a running reconcile pass"
    assert not runner.running - {POSTGRES}, "leaves no app running"
    assert POSTGRES in runner.running, "keeps Postgres running"
    assert h.env["FILONE_DEPLOY_LOCK_HELD"] == "1", "holds the deploy lock"
    assert not any(" -i " in f" {c.line} " for c in runner.named("docker")), "never docker exec -i"


def test_reset_apps_sh_steps_in_order(root):
    """lib.test.sh, current="reset-apps.sh": the order of the steps."""
    h, _, runner, _ = setup(root)
    runner.timer_enabled = False
    runner.timer_active = True
    reset_apps.main(h, ["--yes"])
    first_stop = index(runner, "docker stop ")
    assert not runner.ran_matching("^systemctl disable"), "leaves a timer that is not enabled"
    assert index(runner, "systemctl stop filone-reconcile.timer") < first_stop, (
        "stops a reconcile timer that is active but not enabled, before it stops the apps"
    )
    assert index(runner, 'Destination "/data/segments"') < first_stop, (
        "looks at Ingot's own catalog log filesystem before it stops the apps"
    )


def test_disables_timer_before_stopping_apps(root):
    """lib.test.sh, current="reset-apps.sh"."""
    h, _, runner, _ = setup(root)
    reset_apps.main(h, ["--yes"])
    assert runner.ran("systemctl disable --now filone-reconcile.timer")
    assert index(runner, "systemctl disable --now filone-reconcile.timer") < index(
        runner, "docker stop "
    ), "disables the reconcile timer before it stops the apps"


def test_confirmed(root):
    h, output, _runner, files = setup(root)
    prompts: list[str] = []

    def reader(host, prompt):
        prompts.append(prompt)
        return "reset-staging"

    assert reset_apps.main(h, [], reader=reader, is_terminal=lambda: True) == 0
    assert prompts == ["Type reset-staging to continue: "], "asks for reset-<stage>"
    assert "the hilt proof\n\n[1/3]" in output.stdout.getvalue(), "a blank line before the prompt"
    assert files.listdir(PIRI0_DIR) == ["lost+found"], "resets"


def test_prod_with_production_confirmed(root):
    h, output, _runner, _files = setup(root, stage="prod")
    assert (
        reset_apps.main(
            h, ["--production"], reader=lambda h, p: "reset-prod", is_terminal=lambda: True
        )
        == 0
    )
    assert "=== reset apps (testnode, prod) ===" in output.stdout.getvalue()


def test_wrong_answer(root):
    h, _, runner, files = setup(root)
    refused(
        h,
        [],
        "not confirmed; nothing was changed",
        reader=lambda h, p: "yes",
        is_terminal=lambda: True,
    )
    changed_nothing(runner, files)


def test_end_of_input(root):
    h, output, runner, files = setup(root)
    assert reset_apps.main(h, [], reader=lambda h, p: None, is_terminal=lambda: True) == 1
    assert "ERROR" not in output.getvalue(), "stops silently, as set -e did"
    changed_nothing(runner, files)


def test_no_terminal(root):
    h, _, runner, files = setup(root)
    refused(
        h,
        [],
        "no terminal to confirm on; pass --yes to reset without asking",
        reader=lambda h, p: "reset-staging",
        is_terminal=lambda: False,
    )
    changed_nothing(runner, files)


def test_timer_already_off_and_apps_already_stopped(root):
    h, output, runner, _ = setup(root)
    runner.timer_enabled = runner.timer_active = False
    runner.running = {POSTGRES}
    reset_apps.main(h, ["--yes"])
    text = output.stdout.getvalue()
    assert "[1/3] Stopping the apps\n  the apps were already stopped\n[2/3]" in text
    assert not runner.ran_matching("^systemctl (disable|stop filone-reconcile.timer)")


def test_no_databases_left(root):
    h, output, runner, _ = setup(root)
    runner.databases = []
    reset_apps.main(h, ["--yes"])
    text = output.stdout.getvalue()
    assert "recreates them empty:\n    none left\n" in text
    assert "[2/3] Dropping the databases\n[3/3]" in text


def test_data_dir_through_symlink(root):
    h, output, runner, files = setup(root)
    files.make_dirs("/srv")
    os.symlink(files.path(PIRI0_DIR), files.path("/srv/piri-link"))
    runner.mounts[("filone-piri-0", "/data/piri")] = "/srv/piri-link"
    reset_apps.main(h, ["--yes"])
    assert f"    filone-piri-0  {PIRI0_DIR}\n" in output.stdout.getvalue(), "resolves the mount"
    assert files.listdir(PIRI0_DIR) == ["lost+found"]
    assert os.path.islink(files.path("/srv/piri-link"))


def test_only_ingot(root):
    h, _output, runner, files = setup(root)
    runner.containers = ["filone-ingot", POSTGRES]
    reset_apps.main(h, ["--yes"])
    assert files.listdir(INGOT_DIR) == ["lost+found"]
    assert files.exists(f"{PIRI0_DIR}/config.toml"), "leaves a directory no container mounts"


def test_piris_in_version_order(root):
    h, output, runner, files = setup(root)
    runner.containers = ["filone-piri-10", "filone-piri-2", "filone-piri", POSTGRES]
    for name in ("filone-piri-10", "filone-piri-2", "filone-piri"):
        directory = f"/mnt/fil-one/{name.removeprefix('filone-')}"
        files.make_dirs(directory)
        runner.mounts[(name, "/data/piri")] = directory
    reset_apps.main(h, ["--yes"])
    assert (
        "    filone-piri  /mnt/fil-one/piri\n"
        "    filone-piri-2  /mnt/fil-one/piri-2\n"
        "    filone-piri-10  /mnt/fil-one/piri-10\n"
    ) in output.stdout.getvalue(), "lists the Piris as sort -V does"


def test_segments_mount_empty(root):
    h, _, runner, files = setup(root)
    files.make_dirs(f"{SEGMENTS_DIR}/lost+found")
    runner.mounts[("filone-ingot", "/data/segments")] = SEGMENTS_DIR
    assert reset_apps.main(h, ["--yes"]) == 0, "passes with only lost+found in the log's filesystem"


@pytest.mark.parametrize("leftover", ["seg-000001", "lost+found/#1234"])
def test_segments_mount_holds_data(root, leftover):
    h, _, runner, files = setup(root)
    files.make_dirs(f"{SEGMENTS_DIR}/lost+found")
    files.write(f"{SEGMENTS_DIR}/{leftover}", "x")
    runner.mounts[("filone-ingot", "/data/segments")] = SEGMENTS_DIR
    refused(
        h,
        ["--yes"],
        f"filone-ingot keeps its catalog log in {SEGMENTS_DIR}, a mount of its own that this\n"
        f"       reset does not empty, and it holds data ({SEGMENTS_DIR}/{leftover}). "
        "Nothing was changed.",
    )
    changed_nothing(runner, files)


def test_segments_mount_missing(root):
    h, _, runner, _files = setup(root)
    runner.mounts[("filone-ingot", "/data/segments")] = SEGMENTS_DIR
    refused(h, ["--yes"], f"could not look in {SEGMENTS_DIR}")


def test_could_not_empty(root, monkeypatch):
    h, _, _runner, _ = setup(root)
    monkeypatch.setattr(reset_apps, "_remove_tree", lambda h, path, device: False)
    refused(h, ["--yes"], f"could not empty {PIRI0_DIR}")


# --- Refusals before anything changes ------------------------------------------


@pytest.mark.parametrize(
    ("stage", "argv", "message"),
    [
        (
            "staging",
            ["--production"],
            "--production is for the prod stage; this node's stage is 'staging'",
        ),
        ("prod", ["--yes"], "refusing to reset the apps on stage 'prod' without --production"),
        ("prod", [], "refusing to reset the apps on stage 'prod' without --production"),
        (
            "prod",
            ["--production", "--yes"],
            "--yes is refused with --production; the confirmation is always asked for on prod",
        ),
        (
            "test",
            ["--yes"],
            "refusing to reset the apps on stage 'test'; only staging and prod can be reset",
        ),
        (
            "",
            ["--yes"],
            "refusing to reset the apps on stage ''; only staging and prod can be reset",
        ),
    ],
)
def test_stage_refusals(root, stage, argv, message):
    """lib.test.sh, current="reset-apps.sh": the prod refusals."""
    h, _, runner, _files = setup(root, stage=stage)
    refused(h, argv, message)
    assert not runner.calls, "asks Docker nothing"


def test_unknown_argument(root):
    h, _, _runner, _ = setup(root)
    refused(
        h, ["--force"], "unknown argument: --force (usage: reset-apps.py [--yes] | --production)"
    )


def test_help(root):
    h, output, runner, _ = setup(root)
    assert reset_apps.main(h, ["--help"]) == 0
    assert "  scripts/host/reset-apps.py --production\n" in output.stdout.getvalue()
    assert not runner.calls


def test_postgres_not_running(root):
    h, _, runner, files = setup(root)
    runner.running.discard(POSTGRES)
    refused(h, ["--yes"], f"{POSTGRES} is not running; run deploy-platform.py first")
    changed_nothing(runner, files)


def test_docker_ps_fails(root):
    h, _, runner, _ = setup(root)
    runner.ps_fails = True
    refused(h, ["--yes"], "could not list containers")


def test_no_app_container(root):
    h, _, runner, _ = setup(root)
    runner.containers = [POSTGRES, "filone-piri-x", "filone-ingot-old"]
    refused(h, ["--yes"], "no filone-piri* or filone-ingot container on this box; nothing to reset")


def test_inspect_fails(root):
    h, _, runner, files = setup(root)
    runner.inspect_fails.add("filone-piri-1")
    refused(h, ["--yes"], "could not inspect filone-piri-1")
    changed_nothing(runner, files)


def test_nothing_mounted(root):
    h, _, runner, files = setup(root)
    del runner.mounts[("filone-ingot", "/data")]
    refused(h, ["--yes"], "filone-ingot has nothing mounted at /data")
    changed_nothing(runner, files)


@pytest.mark.parametrize(
    ("source", "message"),
    [
        ("/nowhere/at/all", "filone-piri-0 mounts /nowhere/at/all, which does not resolve"),
        ("/", "filone-piri-0 mounts /, which resolves to '/'"),
        (
            "/mnt/fil-one/piri-9",
            "filone-piri-0 mounts /mnt/fil-one/piri-9, which is not a directory",
        ),
        (
            "/mnt/fil-one/control/piri",
            "filone-piri-0 mounts /mnt/fil-one/control/piri, on the control volume; "
            "refusing to empty it",
        ),
        (
            "/mnt/fil-one/control",
            "filone-piri-0 mounts /mnt/fil-one/control, on the control volume; "
            "refusing to empty it",
        ),
        (
            "/srv/piri-0",
            "filone-piri-0 mounts /srv/piri-0, outside /mnt/fil-one, /mnt/data/fil-one and "
            "/var/lib/fil-one; refusing to empty it",
        ),
        (
            "/mnt/fil-one/data",
            "filone-piri-0 mounts /mnt/fil-one/data, which is not named for an app; "
            "refusing to empty it",
        ),
    ],
)
def test_data_dir_refusals(root, source, message):
    h, _, runner, files = setup(root)
    files.make_dirs("/mnt/fil-one/control/piri")
    files.make_dirs("/srv/piri-0")
    runner.mounts[("filone-piri-0", "/data/piri")] = source
    refused(h, ["--yes"], message)
    changed_nothing(runner, files)


def test_list_databases_fails(root):
    h, _, runner, files = setup(root)
    runner.list_databases_fails = True
    refused(h, ["--yes"], f"could not list the databases in {POSTGRES}")
    changed_nothing(runner, files)


def test_drop_fails(root):
    h, _, runner, files = setup(root)
    runner.drop_fails = True
    refused(h, ["--yes"], "could not drop database ingot")
    assert files.exists(f"{PIRI0_DIR}/config.toml"), "empties nothing after a failed drop"


# --- is_app_data_dir (lib.test.sh, current="is_app_data_dir") ------------------


@pytest.mark.parametrize(
    "path",
    [
        "/mnt/fil-one/piri",
        "/mnt/fil-one/piri-0",
        "/mnt/data/fil-one/piri/piri-12",
        "/var/lib/fil-one/ingot",
        "/mnt/data/fil-one/ingot/blobs",
    ],
)
def test_is_app_data_dir_accepts(path):
    assert is_app_data_dir(path), f"accepts {path}"


@pytest.mark.parametrize(
    "path",
    [
        "/mnt/data/fil-one/control",
        "/mnt/data/fil-one/ingot/segments",
        "/mnt/data/fil-one/blobs",
        "/mnt/data/fil-one/piri/blobs",
        "/mnt/fil-one/piri-x",
        "/mnt/fil-one",
    ],
)
def test_is_app_data_dir_refuses(path):
    assert not is_app_data_dir(path), f"refuses {path}"
