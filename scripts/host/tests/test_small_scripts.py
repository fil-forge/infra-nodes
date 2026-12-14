"""bootstrap-staging-eu-central-3.py, reload-staging-host-caddy.py and pdp-gate.py.

None of the three had a bash test of their own; deploy-apps and deploy-platform
stub pdp-gate out. These run each in process against a FakeRunner.
"""

from __future__ import annotations

import pytest
from fakes import Call, FakeClock, FakeRunner, MountedFiles, make_host, write_node

from filone.scripts import bootstrap_staging_eu_central_3 as bootstrap
from filone.scripts import pdp_gate, reload_staging_host_caddy
from filone.system import Die, Files, Result


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def put_executable(files: Files, *names: str) -> None:
    files.make_dirs("/usr/bin")
    for name in names:
        files.write(f"/usr/bin/{name}", "", 0o755)


# --- pdp-gate --------------------------------------------------------------------


class PiriRunner(FakeRunner):
    """Piris by service name. Each field maps a service to its answer.

    running: whether docker inspect says it runs (default True).
    config/init/proof_set: the exit status of each probe (default 0).
    checks: the upgrade-check answers, one per poll; the last repeats.
    """

    def __init__(self) -> None:
        super().__init__()
        self.running: dict[str, bool] = {}
        self.config: dict[str, int] = {}
        self.init: dict[str, int] = {}
        self.proof_set: dict[str, int] = {}
        self.checks: dict[str, list[Result]] = {}

    def cmd_docker(self, call: Call) -> Result | int:
        args = call.argv[1:]
        if args[0] == "inspect":
            return Result(0, "true\n" if self.running.get(args[-1][7:], True) else "false\n")
        assert args[:2] == ("exec", "-i")
        service = args[2][len("filone-") :]
        command = args[3:]
        if command[:2] == ("sh", "-c") and command[2] == 'test -f "$1"':
            return self.config.get(service, 0)
        if command[:2] == ("sh", "-c"):
            return self.init.get(service, 0)
        if command[0] == "grep":
            return self.proof_set.get(service, 0)
        assert command[:3] == ("piri", "status", "upgrade-check")
        answers = self.checks.get(service, [Result(0)])
        return answers.pop(0) if len(answers) > 1 else answers[0]


def gate(root, runner, *services, env=None):
    clock = FakeClock()
    h, out = make_host(root, runner=runner, clock=clock, env=env)
    error = None
    status = None
    try:
        status = pdp_gate.main(h, list(services))
    except Die as e:
        error = e.message
    return status, error, out.getvalue(), clock


def test_pdp_gate_usage(root):
    status, error, _, _ = gate(root, PiriRunner())
    assert error == "usage: pdp-gate.py <piri service>...", "usage names the .py"
    assert status is None


def test_pdp_gate_nothing_to_wait_for(root):
    runner = PiriRunner()
    runner.running["piri-0"] = False
    runner.config["piri-1"] = 1
    runner.init["piri-1"] = 1
    runner.proof_set["piri-2"] = 1
    status, error, out, clock = gate(root, runner, "piri-0", "piri-1", "piri-2")
    assert (status, error) == (0, None), "passes when no Piri owes proofs"
    assert out == (
        "  piri-0 is not running; nothing to wait for\n"
        "  piri-1 has not run init yet; nothing to wait for\n"
        "  piri-2 has no proof set yet; nothing to wait for\n"
    ), "says why each is skipped"
    assert not runner.ran_matching("upgrade-check"), "never asks upgrade-check"
    assert clock.slept == [], "does not wait"


def test_pdp_gate_waits_until_every_piri_is_safe_in_one_poll(root):
    runner = PiriRunner()
    runner.checks["piri-0"] = [Result(1, "not safe: proving\n"), Result(0)]
    runner.checks["piri-1"] = [Result(0), Result(2, "", "rpc down\n"), Result(0)]
    status, error, out, clock = gate(
        root, runner, "piri-0", "piri-1", env={"PDP_GATE_INTERVAL": "5"}
    )
    assert (status, error) == (0, None), "passes once both are safe together"
    assert out == (
        "  waiting for a safe window for piri-0 piri-1 (timeout 2700s)\n"
        "  piri-0: not safe: proving\n"
        "  piri-1: safe to restart\n"
        "  piri-0: safe to restart\n"
        "  piri-1: cannot determine: rpc down\n"
        "  piri-0: safe to restart\n"
        "  piri-1: safe to restart\n"
    ), "reports each answer of each poll"
    assert clock.slept == [5.0, 5.0], "sleeps PDP_GATE_INTERVAL between polls"
    assert runner.ran(
        "docker exec -i filone-piri-0 piri status upgrade-check"
        " --config /data/piri/piri-config.toml"
    ), "asks upgrade-check with the container's config"


def test_pdp_gate_times_out(root):
    runner = PiriRunner()
    runner.checks["piri-0"] = [Result(1, "not safe: in challenge window\n")]
    status, error, _, clock = gate(
        root, runner, "piri-0", env={"PDP_GATE_TIMEOUT": "60", "PDP_GATE_INTERVAL": "30"}
    )
    assert status is None
    assert error == (
        "no safe restart window for piri-0 within 60s.\n"
        "       Deploy aborted rather than risking a missed proof. The last answers were:\n"
        "         piri-0: not safe: in challenge window\n"
        "       Re-run once the challenge window has passed, or raise PDP_GATE_TIMEOUT if the\n"
        "       proving period is longer than this. If a Piri is wedged and cannot answer at all,\n"
        "       'docker stop filone-<service>' and re-run: a Piri that is already down has no\n"
        "       proof in flight, and the deploy will proceed."
    ), "dies with the last answers"
    assert clock.slept == [30.0, 30.0], "polls until the deadline"


@pytest.mark.parametrize(
    ("config", "init", "proof_set", "message"),
    [
        (
            1,
            0,
            0,
            "/data/piri/piri-config.toml is gone from filone-piri-0 but init's stamp"
            " (or the older\n"
            "       snapshot) is still there, so init has completed before and this Piri may"
            " hold a\n"
            "       proof set and owe a proof. The deploy stops rather than restarting it."
            " Restore\n"
            "       the config, or if this Piri is being decommissioned, 'docker stop"
            " filone-piri-0' and\n"
            "       re-run: a Piri that is already down has no proof in flight.",
        ),
        (
            1,
            125,
            0,
            "could not look for init's stamp or snapshot in filone-piri-0 (docker exec exited"
            " 125).\n"
            "       Whether this Piri owes a proof is unknown, so the deploy stops rather than"
            " restarting it.",
        ),
        (
            126,
            0,
            0,
            "could not look for /data/piri/piri-config.toml in filone-piri-0 (docker exec"
            " exited 126).\n"
            "       Whether this Piri owes a proof is unknown, so the deploy stops rather than"
            " restarting it.",
        ),
        (
            0,
            0,
            2,
            "could not read /data/piri/piri-config.toml in filone-piri-0 (exit 2).\n"
            "       Whether this Piri owes a proof is unknown, so the deploy stops rather than"
            " restarting it.",
        ),
    ],
    ids=["config-gone-after-init", "init-probe-fails", "config-probe-fails", "grep-fails"],
)
def test_pdp_gate_fails_closed(root, config, init, proof_set, message):
    runner = PiriRunner()
    runner.config["piri-0"] = config
    runner.init["piri-0"] = init
    runner.proof_set["piri-0"] = proof_set
    _, error, _, _ = gate(root, runner, "piri-0")
    assert error == message, "dies when whether it owes a proof is unknown"
    assert not runner.ran_matching("upgrade-check"), "stops before the wait"


# --- reload-staging-host-caddy ---------------------------------------------------


def reload_host(root, conf_extra="FILONE_HOST_CADDY=true\n", caddy=True, caddyfile=True):
    files = MountedFiles(root)
    write_node(files, conf_extra=conf_extra)
    if caddy:
        put_executable(files, "caddy")
    if caddyfile:
        files.make_dirs("/root/storacha/caddy")
        files.write(reload_staging_host_caddy.CADDYFILE, "x\n")
    return files


def test_reload_caddy_validates_and_reloads(root):
    files = reload_host(root)
    runner = FakeRunner()
    h, out = make_host(root, runner=runner, files=files)
    assert reload_staging_host_caddy.main(h, []) == 0
    assert runner.lines == [
        f"caddy validate --config {root}/root/storacha/caddy/Caddyfile --adapter caddyfile",
        "systemctl reload caddy-guppy",
    ], "validates, then reloads"
    assert out.getvalue() == "host Caddy validated and caddy-guppy reloaded\n"


def test_reload_caddy_skipped_without_host_caddy(root):
    files = reload_host(root, conf_extra="", caddy=False, caddyfile=False)
    runner = FakeRunner()
    h, out = make_host(root, runner=runner, files=files)
    assert reload_staging_host_caddy.main(h, []) == 0
    assert runner.calls == [], "does nothing on a node without host Caddy"
    assert out.getvalue() == ""


def test_reload_caddy_stops_when_validation_fails(root):
    class Invalid(FakeRunner):
        def cmd_caddy(self, call: Call) -> Result:
            return Result(1, "", "bad config\n")

    files = reload_host(root)
    runner = Invalid()
    h, out = make_host(root, runner=runner, files=files)
    assert reload_staging_host_caddy.main(h, []) == 1, "exits with caddy's status"
    assert not runner.ran("systemctl reload caddy-guppy"), "does not reload"
    assert out.getvalue() == "bad config\n", "caddy's output passes through"


@pytest.mark.parametrize(
    ("caddy", "caddyfile", "message"),
    [
        (True, False, "host Caddyfile is missing: /root/storacha/caddy/Caddyfile"),
        (False, True, "caddy is not installed on the host"),
    ],
)
def test_reload_caddy_refuses(root, caddy, caddyfile, message):
    files = reload_host(root, caddy=caddy, caddyfile=caddyfile)
    h, _ = make_host(root, files=files)
    with pytest.raises(Die) as error:
        reload_staging_host_caddy.main(h, [])
    assert error.value.message == message


# --- bootstrap-staging-eu-central-3 ----------------------------------------------


class BootstrapRunner(FakeRunner):
    def __init__(self) -> None:
        super().__init__()
        self.compose = Result(0, "2.40.3+ds1-0ubuntu1\n")
        self.network: str | None = None

    def cmd_docker(self, call: Call) -> Result | int | str:
        if call.has("compose"):
            return self.compose
        if call.has("network", "inspect"):
            if self.network is None:
                return 1
            return self.network + "\n" if call.has("-f") else 0
        if call.has("network", "create"):
            return "abc123\n"
        return 0


def bootstrap_host(root, runner=None, units=("filone-a.service", "filone-a.timer"), euid=0):
    files = MountedFiles(root)
    checkout = bootstrap.CHECKOUT
    for directory in (
        f"{checkout}/.git",
        f"{checkout}/systemd",
        "/root/storacha/caddy",
        "/etc/tmpfiles.d",
        "/etc/systemd/system",
    ):
        files.make_dirs(directory)
    files.make_dirs(bootstrap.SNIPPET.rsplit("/", 1)[0])
    files.write(bootstrap.SNIPPET, "snippet\n")
    files.write(bootstrap.CADDYFILE, "other.site {\n}\n")
    for unit in units:
        files.write(f"{checkout}/systemd/{unit}", f"{unit}\n")
    put_executable(files, "docker", "ufw")
    runner = runner or BootstrapRunner()
    h, out = make_host(root, runner=runner, files=files, euid=euid)
    return h, out, files, runner


def test_bootstrap_first_run(root):
    h, out, files, runner = bootstrap_host(root)
    assert bootstrap.main(h, []) == 0
    assert files.read_text("/etc/fil-one/node.conf") == (
        "FILONE_NODE=staging/eu-central-3\n"
        "FILONE_CHECKOUT=/root/fil-one/infra-nodes\n"
        "FILONE_GIT_REF=main\n"
        "FILONE_HOST_CADDY=true\n"
    ), "writes node.conf byte for byte"
    assert files.read_text("/etc/tmpfiles.d/filone.conf") == (
        "d /run/fil-one 0700 root root -\n"
        "d /run/fil-one/secrets 0700 root root -\n"
        "d /run/fil-one/bao 0700 root root -\n"
    ), "writes the tmpfiles rule"
    assert files.mode("/run/fil-one/secrets") == 0o700, "secrets directory is 0700"
    assert files.mode("/mnt/data/fil-one/data/piri-2") == 0o755, "data directories are 0755"
    assert files.read_text("/etc/systemd/system/filone-a.timer") == "filone-a.timer\n"
    assert files.read_text(bootstrap.CADDYFILE) == (
        "other.site {\n}\n"
        "\n# FilOne staging appliance. The snippet stays in the checked-out repository.\n"
        f"import {bootstrap.SNIPPET}\n"
    ), "appends the import"
    assert runner.lines == [
        "docker compose version --short",
        "docker network inspect filone",
        "docker network create --subnet 172.18.0.0/16 filone",
        "systemctl daemon-reload",
        "ufw allow from 172.18.0.0/16 to any port 443 proto tcp comment FilOne Docker to host"
        " Caddy",
        "ufw allow from 172.18.0.0/16 to any port 4318 proto tcp comment FilOne Docker to host"
        " Alloy OTLP",
        "/root/fil-one/infra-nodes/scripts/host/reload-staging-host-caddy.py",
    ], "runs the steps in order"
    assert out.getvalue() == "abc123\nstaging bootstrap complete\n"
    stamp = files.read_text("/etc/fil-one/bootstrap-complete")
    assert stamp.endswith("\n") and stamp[-7] in "+-" and stamp[-4] == ":", "date -Is form"

    # A second run keeps the network and does not add the import twice.
    runner.network = "172.18.0.0/16"
    runner.calls.clear()
    before = files.read_text(bootstrap.CADDYFILE)
    assert bootstrap.main(h, []) == 0
    assert files.read_text(bootstrap.CADDYFILE) == before, "the import is added once"
    assert not runner.ran_matching("network create"), "the network is kept"


def test_bootstrap_refuses_a_network_on_another_subnet(root):
    runner = BootstrapRunner()
    runner.network = "172.19.0.0/16"
    h, _, _, _ = bootstrap_host(root, runner)
    with pytest.raises(Die) as error:
        bootstrap.main(h, [])
    assert error.value.message == "filone network uses 172.19.0.0/16, expected 172.18.0.0/16"


@pytest.mark.parametrize(
    ("compose", "message"),
    [
        (Result(1), "the docker compose plugin is not installed"),
        (Result(0, "garbage\n"), "cannot read the Compose version from 'garbage'"),
        (
            Result(0, "v2.39.9\n"),
            "Docker Compose v2.39.9 is installed; FilOne needs 2.40 or later",
        ),
        (Result(0, "1.99.0\n"), "Docker Compose 1.99.0 is installed; FilOne needs 2.40 or later"),
    ],
)
def test_bootstrap_refuses_old_compose(root, compose, message):
    runner = BootstrapRunner()
    runner.compose = compose
    h, _, _, _ = bootstrap_host(root, runner)
    with pytest.raises(Die) as error:
        bootstrap.main(h, [])
    assert error.value.message == message


def test_bootstrap_accepts_newer_compose(root):
    runner = BootstrapRunner()
    runner.compose = Result(0, "5.7.0\n")
    h, _, _, _ = bootstrap_host(root, runner)
    assert bootstrap.main(h, []) == 0


@pytest.mark.parametrize(
    ("breakage", "message"),
    [
        ("root", "must run as root"),
        ("git", "expected checkout at /root/fil-one/infra-nodes"),
        (
            "snippet",
            "staging Caddy snippet is missing: /root/fil-one/infra-nodes/nodes/staging/"
            "eu-central-3/platform/config/caddy/host-caddy.caddy",
        ),
        ("caddyfile", "host Caddyfile is missing: /root/storacha/caddy/Caddyfile"),
        ("docker", "docker is not installed"),
        ("ufw", "ufw is not installed"),
    ],
)
def test_bootstrap_preconditions(root, breakage, message):
    h, _, files, _ = bootstrap_host(root, euid=1000 if breakage == "root" else 0)
    paths = {
        "git": f"{bootstrap.CHECKOUT}/.git",
        "snippet": bootstrap.SNIPPET,
        "caddyfile": bootstrap.CADDYFILE,
        "docker": "/usr/bin/docker",
        "ufw": "/usr/bin/ufw",
    }
    if breakage in paths:
        files.remove_tree(paths[breakage])
    with pytest.raises(Die) as error:
        bootstrap.main(h, [])
    assert error.value.message == message
    assert not files.exists("/etc/fil-one/node.conf"), "writes nothing"


def test_bootstrap_stops_on_a_failed_command(root):
    class UfwFails(BootstrapRunner):
        def cmd_ufw(self, call: Call) -> int:
            return 3

    h, _, files, runner = bootstrap_host(root, UfwFails())
    assert bootstrap.main(h, []) == 3, "exits with the command's status"
    assert not runner.ran_matching("reload-staging-host-caddy"), "stops there"
    assert not files.exists("/etc/fil-one/bootstrap-complete")


def test_bootstrap_without_timer_units(root):
    h, out, files, runner = bootstrap_host(root, units=("filone-a.service",))
    assert bootstrap.main(h, []) == 1, "fails as install did"
    assert files.exists("/etc/systemd/system/filone-a.service"), "still installs the rest"
    assert out.getvalue() == (
        "abc123\n"
        "install: cannot stat '/root/fil-one/infra-nodes/systemd/filone-*.timer':"
        " No such file or directory\n"
    )
    assert not runner.ran("systemctl daemon-reload")
