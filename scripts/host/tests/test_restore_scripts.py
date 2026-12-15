"""restore-openbao.py and simulate-openbao-loss.py, in process.

Neither had a bash test of its own; lib.test.sh checked only that the rollback
script simulate-openbao-loss.sh writes puts the store back with move_dir_back,
which test_rollback_script_puts_the_store_back_with_move_dir_back ports.
RestoreRunner plays a node's OpenBao container, its apps, systemd and central,
and the stat, install and cp move_dir_aside runs.
"""

from __future__ import annotations

import errno
import json
import os
import shutil

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone.scripts import restore_openbao, simulate_openbao_loss
from filone.system import Die, Result

CONTROL = "/mnt/fil-one/control"
STORE = f"{CONTROL}/openbao"
SOCKET = "/run/fil-one/bao"
SEAL = "/etc/fil-one/seal-token"
HOST_TOKEN = "/etc/fil-one/bao-token"
STAMP = "20231114T221320Z"  # FakeClock's start, as date -u +%Y%m%dT%H%M%SZ prints it
THROWAWAY = "s.throwaway"
TIMERS = (
    "filone-reconcile.timer",
    "filone-openbao-snapshot.timer",
    "filone-seal-token-renew.timer",
)

BAO_HCL = """listener "tcp" {
  address = "127.0.0.1:8200"
}

seal "transit" {
  address = "https://central.example:8200"
  key_name = "appliance-unseal-test-1"
}
"""


class RestoreFiles(MountedFiles):
    """Files where moving a token off the root disk fails with EXDEV, as on a node, when asked."""

    def __init__(self, root: str) -> None:
        super().__init__(root)
        self.cross_device = False

    def rename(self, source: str, destination: str) -> None:
        if self.cross_device and source.startswith("/etc/") and destination.startswith(CONTROL):
            raise OSError(errno.EXDEV, os.strerror(errno.EXDEV))
        super().rename(source, destination)


class RestoreRunner(FakeRunner):
    """The OpenBao container, Ingot and the Piris, systemd, and central.

    OpenBao starts uninitialised on an empty raft directory, unseals as soon
    as it is initialised, and serves the snapshot once restored: from then on
    it rejects the throwaway root token. host_token is its answer to the host
    token.
    """

    def __init__(self, root: str) -> None:
        super().__init__()
        self.root = root
        self.enabled: set[str] = set()
        self.running: set[str] = set()
        self.piris: list[str] = []
        self.initialised = False
        self.restored = False
        self.restore_fails = False
        self.stop_fails = False
        self.host_token: Result = Result(0, "token info\n")
        self.curl = Result(0, '{"auth":{"client_token":"s.seal"}}\n200')

    def cmd_docker(self, call: Call) -> Result | int | str | None:
        args = call.argv[1:]
        if args[0] == "inspect":
            return "true\n" if args[-1] in self.running else "false\n"
        if args[0] == "ps":
            return "".join(f"{name}\n" for name in ["filone-openbao", "filone-ingot", *self.piris])
        if args[0] == "stop":
            if self.stop_fails:
                return Result(1, "", "Error: cannot stop\n")
            self.running.discard(args[-1])
            return None
        if args[0] == "compose" and args[-3:] == ("up", "-d", "openbao"):
            self.running.add("filone-openbao")
            return None
        if args[0] == "exec":
            return self.bao(call, list(args[args.index("bao") + 1 :]))
        return None

    def bao(self, call: Call, args: list[str]) -> Result | str | int | None:
        if "filone-openbao" not in self.running:
            return 1
        if args[0] == "status":
            status = 0 if self.initialised else 2
            if "-format=json" in args:
                return Result(status, json.dumps({"initialized": self.initialised}) + "\n")
            return status
        if args[:2] == ["operator", "init"]:
            self.initialised = True
            # The throwaway store's files, which a failed restore leaves behind.
            os.makedirs(f"{self.root}{STORE}/raft", exist_ok=True)
            with open(f"{self.root}{STORE}/vault.db", "w") as handle:
                handle.write("throwaway\n")
            return json.dumps({"root_token": THROWAWAY}) + "\n"
        if args[:4] == ["operator", "raft", "snapshot", "restore"]:
            if self.restore_fails:
                return 2
            self.restored = True
            return None
        if args[:2] == ["token", "lookup"]:
            if call.env.get("BAO_TOKEN") == THROWAWAY:
                return Result(2, "Error: Code: 403. permission denied\n") if self.restored else 0
            return self.host_token
        return None

    def cmd_systemctl(self, call: Call) -> int:
        if call.argv[1] == "is-enabled":
            return 0 if call.argv[-1] in self.enabled else 1
        if call.argv[1] == "disable":
            self.enabled.discard(call.argv[-1])
        return 0

    def cmd_curl(self, call: Call) -> Result:
        return self.curl

    def cmd_stat(self, call: Call) -> Result:
        return Result(0, "0 0 700\n")

    def cmd_install(self, call: Call) -> None:
        os.makedirs(call.argv[-1], exist_ok=True)
        os.chmod(call.argv[-1], int(call.argv[call.argv.index("-m") + 1], 8))

    def cmd_cp(self, call: Call) -> None:
        source, destination = call.argv[-2], call.argv[-1]
        shutil.copytree(source.removesuffix("/."), destination, symlinks=True, dirs_exist_ok=True)

    def cmd_ls(self, call: Call) -> str:
        return f"total 0\nls of {call.argv[-1]}\n"


class Case:
    def __init__(self, root: str, stage: str = "staging") -> None:
        self.root = root
        self.files = RestoreFiles(root)
        write_node(
            self.files,
            node_env=f"FILONE_NODE=testnode\nSTAGE={stage}\nREGION_LABEL=test-1\n"
            "FILONE_TAKES_BACKUPS=false\n",
        )
        self.runner = RestoreRunner(root)
        self.h, self.output = make_host(root, runner=self.runner, files=self.files)
        directory = "/opt/fil-one/nodes/testnode/platform/config/openbao"
        self.files.make_dirs(directory)
        self.files.write(f"{directory}/bao.hcl", BAO_HCL)
        self.files.write(SEAL, "s.seal-on-disk\n", 0o400)
        self.files.write(HOST_TOKEN, "s.hosttoken\n", 0o400)
        self.files.make_dirs(SOCKET)
        self.prompts: list[str] = []

    def with_store(self) -> None:
        self.files.make_dirs(f"{STORE}/raft")
        self.files.write(f"{STORE}/vault.db", "store\n")
        self.files.write(f"{STORE}/raft/raft.db", "log\n")

    def holds_store(self, directory: str) -> bool:
        return (
            self.files.read_or(f"{directory}/vault.db") == "store\n"
            and self.files.read_or(f"{directory}/raft/raft.db") == "log\n"
        )

    def is_empty_dir(self, directory: str) -> bool:
        return self.files.is_dir(directory) and not self.files.listdir(directory)

    def reader(self, answer: str | None):
        def read(h, prompt: str) -> str | None:
            self.prompts.append(prompt)
            return answer

        return read

    def run(self, main, argv: list[str], answer: str | None = None) -> tuple[int | None, str]:
        """main's status, or None when it died, and the ERROR line or ''."""
        try:
            return main(self.h, argv, self.reader(answer)), ""
        except Die as error:
            return None, f"ERROR: {error.message}"

    @property
    def stdout(self) -> str:
        return self.output.stdout.getvalue()

    @property
    def stderr(self) -> str:
        return self.output.stderr.getvalue()


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


# --- restore-openbao -------------------------------------------------------------


def restore(case: Case, *argv: str, answer: str | None = None):
    return case.run(restore_openbao.main, list(argv), answer)


def snapshot(case: Case, name: str = "restore.snap", data: str = "snapshot\n") -> str:
    case.files.write(f"{SOCKET}/{name}", data, 0o600)
    return f"{SOCKET}/{name}"


def test_restore_into_an_empty_raft_directory(case):
    path = snapshot(case)
    status, error = restore(case, path)
    assert (status, error) == (0, ""), "succeeds"
    assert case.stdout == (
        "=== restore OpenBao (testnode) ===\n"
        "[1/5] Pausing the timers\n"
        "  none was enabled\n"
        "[2/5] Stopping the apps and OpenBao\n"
        "  no app container was running\n"
        "[3/5] Seal token already present\n"
        "[4/5] Restoring restore.snap\n"
        "  restored and unsealed; restore.snap deleted\n"
        "[5/5] Checking the host token\n"
        "  the restored store accepts the host token on disk\n"
        "\n"
        "=== OpenBao restored ===\n"
        "Next: provision-platform.py. It asks for the root token from 1Password, and\n"
        "enables the snapshot timer. filone-reconcile.timer and\n"
        "filone-seal-token-renew.timer stay disabled until the node checks out.\n"
    ), "prints each step"
    assert case.is_empty_dir(STORE) is False and case.files.is_dir(STORE), "creates the raft dir"
    assert case.files.mode(STORE) == 0o700, "the raft directory is 0700"
    assert not case.files.exists(path), "deletes the snapshot"
    assert case.runner.restored, "restores the snapshot"
    assert case.runner.ran_matching(
        r"bao operator raft snapshot restore -force /openbao/logs/restore\.snap$"
    ), "restores the file from the container's /openbao/logs"
    assert case.files.read_text(HOST_TOKEN) == "s.hosttoken\n", "keeps an accepted host token"
    assert case.prompts == [], "asks nothing with a seal token on disk"
    assert not any(THROWAWAY in line for line in case.runner.lines), "no token in an argv"
    assert THROWAWAY not in case.output.getvalue(), "never prints the throwaway token"


def test_restore_after_a_long_outage_over_a_damaged_store(case):
    """Timers on, apps and OpenBao running, a store in the way, no seal token, a lapsed token."""
    case.with_store()
    case.runner.enabled = set(TIMERS)
    case.runner.running = {"filone-ingot", "filone-piri", "filone-openbao"}
    case.runner.piris = ["filone-piri"]
    case.runner.host_token = Result(2, "Error: Code: 403. permission denied\n")
    case.files.remove(SEAL)
    path = snapshot(case)
    # Through a symlink in the socket directory, which realpath -e resolves.
    os.symlink(case.files.path(path), case.files.path(f"{SOCKET}/link.snap"))

    status, error = restore(case, "--move-aside-damaged-store", f"{SOCKET}/link.snap", answer="w")
    assert (status, error) == (0, ""), "succeeds"
    out = case.stdout
    for timer in TIMERS:
        assert f"  disabled {timer}\n" in out, f"disables {timer}"
    assert "  stopping filone-ingot\n  stopping filone-piri\n" in out, "stops Ingot, then Piri"
    assert "  stopping filone-openbao\n" in out, "stops OpenBao"
    damaged = f"{STORE}.damaged-{STAMP}"
    assert f"  moved the damaged store to {damaged}\n" in out, "says where the store went"
    assert case.holds_store(damaged), "the damaged store is kept"
    assert (
        "[3/5] Claiming a seal token from https://central.example:8200\n"
        "\n"
        "  Central runs 'make mint-appliance-credentials' in infra-central with\n"
        "  MINT_ARGS=--reissue-unseal-token and hands back a wrapping token. Paste it\n"
        "  here; it is not echoed. Exchanging it spends it, and what comes back is\n"
        "  stored 0400 root.\n"
    ) in out, "explains the one prompt"
    assert case.prompts == ["unseal-token wrapping token: "], "asks for the wrapping token"
    assert case.files.read_text(SEAL) == "s.seal\n", "stores the claimed seal token"
    rejected = f"{HOST_TOKEN}.rejected-{STAMP}"
    assert (
        "  the restored store rejects the host token on disk; moved it to "
        f"{rejected},\n  and provision-platform.py mints a new one\n"
    ) in out, "says the host token was moved aside"
    assert case.files.read_text(rejected) == "s.hosttoken\n", "the rejected token is kept"
    assert not case.files.exists(HOST_TOKEN), "no host token is left in place"
    assert not case.files.exists(path), "deletes the snapshot"
    lookups = [c for c in case.runner.named("docker") if c.has("lookup")]
    assert lookups[-1].env.get("BAO_TOKEN") == "s.hosttoken", "asks about the file's token"


def test_restore_ignores_bao_token_from_the_environment(case):
    case.h.env["BAO_TOKEN"] = "s.from-env"
    restore(case, snapshot(case))
    assert "BAO_TOKEN" not in case.h.env, "unsets BAO_TOKEN"


def test_restore_without_a_host_token(case):
    case.files.remove(HOST_TOKEN)
    status, _ = restore(case, snapshot(case))
    assert status == 0, "succeeds"
    assert "  no host token on disk; provision-platform.py mints one\n" in case.stdout


def test_restore_help(case):
    status, _ = restore(case, "--help")
    assert status == 0
    assert case.stdout == restore_openbao.__doc__, "prints the header"
    assert "scripts/host/restore-openbao.py [--move-aside-damaged-store]" in case.stdout


@pytest.mark.parametrize(
    ("argv", "message"),
    [
        (["--force", "x"], "ERROR: unknown option: --force"),
        ([], f"ERROR: {restore_openbao.USAGE}"),
        (["a", "b"], f"ERROR: {restore_openbao.USAGE}"),
        (["x", "--move-aside-damaged-store"], f"ERROR: {restore_openbao.USAGE}"),
        ([f"{SOCKET}/missing.snap"], f"ERROR: {SOCKET}/missing.snap does not exist"),
    ],
)
def test_restore_refuses_its_arguments(case, argv, message):
    status, error = restore(case, *argv)
    assert (status, error) == (None, message), message
    assert case.runner.calls == [], "runs nothing"


def test_restore_usage_message(case):
    assert restore_openbao.USAGE == (
        "usage: restore-openbao.py [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>"
    )


def test_restore_refuses_a_snapshot_outside_the_socket_dir(case):
    case.files.make_dirs("/root")
    case.files.write("/root/restore.snap", "snapshot\n")
    _, error = restore(case, "/root/restore.snap")
    assert error == (
        "ERROR: /root/restore.snap is not in /run/fil-one/bao. Stream the snapshot there: it is\n"
        "       the tmpfs mounted into the OpenBao container, so the file stays off this\n"
        "       host's disks and OpenBao can read it."
    )
    assert case.runner.calls == [], "runs nothing"


def test_restore_refuses_an_empty_snapshot(case):
    _, error = restore(case, snapshot(case, data=""))
    assert error == f"ERROR: {SOCKET}/restore.snap is empty"


def test_restore_refuses_a_store_already_there(case):
    case.with_store()
    path = snapshot(case)
    _, error = restore(case, path)
    assert error == (
        f"ERROR: {STORE} holds a store already. If it is the damaged one this restore\n"
        "       replaces, run again with --move-aside-damaged-store."
    )
    assert case.stderr == f"total 0\nls of {case.files.path(STORE)}\n", "lists it on stderr"
    assert case.holds_store(STORE), "leaves the store alone"
    assert case.files.exists(path), "keeps the snapshot"
    assert not case.runner.named("systemctl"), "pauses nothing"


def test_restore_could_not_stop_openbao(case):
    case.runner.running = {"filone-openbao"}
    case.runner.stop_fails = True
    _, error = restore(case, snapshot(case))
    assert error == "ERROR: could not stop filone-openbao"


def test_restore_refuses_an_initialised_store_on_the_empty_dir(case):
    case.runner.initialised = True
    _, error = restore(case, snapshot(case))
    assert error == f"ERROR: filone-openbao reports an initialised store on the empty {STORE}"
    assert not case.runner.ran_matching("operator init"), "initialises nothing"


def test_restore_failure_empties_the_raft_directory_again(case):
    case.runner.restore_fails = True
    path = snapshot(case)
    _, error = restore(case, path)
    assert error == "ERROR: OpenBao in filone-openbao refused the snapshot restore.snap"
    assert case.is_empty_dir(STORE), "empties the raft directory"
    assert "filone-openbao" not in case.runner.running, "stops OpenBao"
    assert case.stderr.endswith(
        f"  emptied {STORE} again, so a re-run starts from the same state\n"
    ), "says so"
    assert case.files.exists(path), "keeps the snapshot"


def test_restore_without_an_answer_about_the_host_token(case):
    case.runner.host_token = Result(2, "Error: connection refused\n")
    path = snapshot(case)
    _, error = restore(case, path)
    assert error == (
        "ERROR: could not ask the restored store about the host token on disk. The store\n"
        "       is restored and unsealed; check 'docker logs filone-openbao', then\n"
        "       run provision-platform.py. If the token turns out to be rejected, move\n"
        f"       {HOST_TOKEN} aside first so it mints a new one."
    )
    assert case.files.read_text(HOST_TOKEN) == "s.hosttoken\n", "leaves the token alone"
    assert not case.is_empty_dir(STORE), "keeps the restored store"
    assert not case.files.exists(path), "the snapshot was already deleted"


def test_restore_without_a_wrapping_token(case):
    case.files.remove(SEAL)
    _, error = restore(case, snapshot(case), answer="")
    assert error == "ERROR: no wrapping token given"
    assert not case.runner.ran_matching("compose"), "starts nothing"


# --- simulate-openbao-loss -------------------------------------------------------


def simulate(case: Case, *argv: str, answer: str | None = "testnode"):
    return case.run(simulate_openbao_loss.main, list(argv), answer)


DRILL = f"{CONTROL}/openbao-drill-{STAMP}"


def test_simulate_a_failed_control_storage(case):
    case.with_store()
    case.runner.running = {"filone-openbao"}
    status, error = simulate(case)
    assert (status, error) == (0, ""), "succeeds"
    assert case.prompts == ["Type the node name to continue: "], "asks for the node name"
    assert case.stdout == (
        "This takes testnode out of service and simulates a failed control storage:"
        " the raft directory alone.\n"
        "=== simulate OpenBao loss (testnode) ===\n"
        "[1/3] Pausing the timers\n"
        "  none was enabled\n"
        "[2/3] Stopping the apps and OpenBao\n"
        "  no app container was running\n"
        "  stopping filone-openbao\n"
        f"[3/3] Moving the store aside to {DRILL}\n"
        f"  {STORE} is now empty\n"
        "\n"
        "=== testnode has lost its OpenBao store ===\n"
        "Next: the restore, as docs/runbook/restore-openbao-from-snapshot.md describes.\n"
        "\n"
        "To roll back to the original store instead, at any point, run:\n"
        "\n"
        f"  {DRILL}/rollback.sh\n"
    ), "prints each step and the rollback"
    assert case.is_empty_dir(STORE), "leaves an empty raft directory"
    assert case.holds_store(f"{DRILL}/openbao"), "the store is in the drill directory"
    assert case.files.mode(DRILL) == 0o700, "the drill directory is 0700"
    assert case.files.read_text(SEAL) == "s.seal-on-disk\n", "the seal token stays"
    assert case.files.read_text(HOST_TOKEN) == "s.hosttoken\n", "the host token stays"
    assert case.files.read_text(f"{DRILL}/bao-token") == "s.hosttoken\n", "copies the host token"
    assert case.files.mode(f"{DRILL}/bao-token") == 0o400, "with its mode"
    assert not case.files.exists(f"{DRILL}/seal-token"), "moves no seal token"
    assert case.files.mode(f"{DRILL}/rollback.sh") == 0o700, "the rollback script is 0700"


def test_simulate_losing_the_root_disk_tokens(case):
    case.with_store()
    case.runner.enabled = set(TIMERS)
    case.runner.running = {"filone-ingot"}
    case.files.cross_device = True
    status, error = simulate(case, "--lose-root-disk-tokens")
    assert (status, error) == (0, ""), "succeeds"
    out = case.stdout
    assert out.startswith(
        "This takes testnode out of service and simulates an outage of 72 hours or more:"
        " the raft directory, the seal token and the host token.\n"
    ), "names the scenario"
    for timer in TIMERS:
        assert f"  disabled {timer}\n" in out, f"disables {timer}"
    assert "  stopping filone-ingot\n" in out, "stops Ingot"
    assert f"  {STORE} is now empty\n  moved {SEAL} aside\n  moved {HOST_TOKEN} aside\n" in out, (
        "says what it moved"
    )
    assert not case.files.exists(SEAL), "the seal token is gone"
    assert not case.files.exists(HOST_TOKEN), "the host token is gone"
    assert case.files.read_text(f"{DRILL}/seal-token") == "s.seal-on-disk\n", "across devices"
    assert case.files.mode(f"{DRILL}/seal-token") == 0o400, "keeps the seal token's mode"
    assert case.files.read_text(f"{DRILL}/bao-token") == "s.hosttoken\n", "moves the host token"


def test_simulate_without_a_host_token(case):
    case.with_store()
    case.files.remove(HOST_TOKEN)
    status, _ = simulate(case, "--lose-root-disk-tokens")
    assert status == 0, "succeeds"
    assert f"moved {HOST_TOKEN}" not in case.stdout, "moves no host token"
    assert not case.files.exists(f"{DRILL}/bao-token")


def test_rollback_script_puts_the_store_back_with_move_dir_back(case):
    """lib.test.sh: its rollback script puts the store back with move_dir_back."""
    case.with_store()
    simulate(case)
    script = case.files.read_text(f"{DRILL}/rollback.sh")
    assert (
        f"python3 -I -B - {STORE} {DRILL}/openbao {DRILL}/openbao.restored <<'PYTHON'\n"
        'sys.path.insert(0, "/opt/fil-one/scripts/host")\n'
    ) in script.replace("import sys\n", ""), "passes the three directories"
    assert "entrypoint(lambda h, argv: openbao.move_dir_back(h, *argv))\n" in script
    assert script.startswith(
        "#!/usr/bin/env bash\n"
        "# Roll testnode back to the OpenBao store simulate-openbao-loss.py moved\n"
        f"# aside into {DRILL}.\n"
    )
    assert (
        f"if [ ! -d {DRILL}/openbao ] || [ -e {DRILL}/openbao.restored ]; then\n"
        f'  echo "ERROR: {DRILL} no longer holds the original store; was it rolled back'
        ' already?" >&2\n'
    ) in script, "refuses a second rollback"
    assert "docker stop filone-openbao >/dev/null\n" in script
    assert f"[ ! -e {DRILL}/bao-token ] || mv -f {DRILL}/bao-token {HOST_TOKEN}\n" in script
    assert f"[ -e {SEAL} ] || mv {DRILL}/seal-token {SEAL}\n" in script
    assert (
        "/opt/fil-one/scripts/host/deploy-platform.py\n/opt/fil-one/scripts/host/deploy-apps.py\n"
    ) in script, "redeploys through the .py entry points"
    assert (
        "systemctl enable --now filone-reconcile.timer filone-openbao-snapshot.timer"
        " filone-seal-token-renew.timer\n"
        'echo "testnode runs on its original OpenBao store again."\n'
    ) in script, "re-enables the timers"
    assert "lib.sh" not in script and ".sh " not in script, "calls no bash helper"


def test_rollback_script_python_compiles(case):
    case.with_store()
    simulate(case)
    script = case.files.read_text(f"{DRILL}/rollback.sh")
    body = script.split("<<'PYTHON'\n", 1)[1].split("PYTHON\n", 1)[0]
    compile(body, "rollback.sh", "exec")


def test_simulate_help(case):
    status, _ = simulate(case, "-h")
    assert status == 0
    assert case.stdout == simulate_openbao_loss.__doc__


def test_simulate_refuses_an_unknown_option(case):
    status, error = simulate(case, "--now")
    assert (status, error) == (None, "ERROR: unknown option: --now")
    assert case.runner.calls == [], "runs nothing"


def test_simulate_refuses_a_stage_other_than_staging(tmp_path):
    case = Case(str(tmp_path), stage="production")
    case.with_store()
    _, error = simulate(case)
    assert error == "ERROR: this node's stage is production. Restore drills run on staging only."
    assert case.prompts == [], "asks nothing"


@pytest.mark.parametrize("empty", [True, False])
def test_simulate_refuses_an_empty_or_missing_raft_directory(case, empty):
    if empty:
        case.files.make_dirs(STORE)
    _, error = simulate(case)
    assert error == f"ERROR: {STORE} is empty or missing, so there is no store to lose"
    assert case.prompts == [], "asks nothing"


def test_simulate_refuses_the_wrong_node_name(case):
    case.with_store()
    _, error = simulate(case, answer="othernode")
    assert error == "ERROR: 'othernode' is not testnode; nothing was changed"
    assert case.holds_store(STORE), "changes nothing"
    assert case.runner.calls == [], "runs nothing"


def test_simulate_stops_at_the_end_of_input(case):
    case.with_store()
    status, error = simulate(case, answer=None)
    assert (status, error) == (1, ""), "exits 1 without a message, as read under set -e did"
    assert case.holds_store(STORE), "changes nothing"


def test_simulate_could_not_stop_openbao(case):
    case.with_store()
    case.runner.running = {"filone-openbao"}
    case.runner.stop_fails = True
    _, error = simulate(case)
    assert error == "ERROR: could not stop filone-openbao"
    assert case.holds_store(STORE), "moves nothing"
