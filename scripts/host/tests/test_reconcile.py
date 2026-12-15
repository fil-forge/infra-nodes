"""reconcile: what a pass deploys, case for case with reconcile.test.sh.

Covers the platform and the apps, the Bucket Intelligence and import service
retries, the import service's firewall, an unhealthy import replica restarted
alone, and that a failed apps deploy or an unreachable OpenBao fails the pass.
Also the Postgres WAL report every pass writes, which no failure of its own
fails the pass with, and which a failed fetch, token renewal or deploy does not
skip.

The bash test ran a real clone of a local origin; here git is a FakeRunner
method holding a HEAD and an origin, since no case moves origin past the
checkout. Docker answers as the bash stub did, from flags on the runner, and
the deploy scripts are methods that record that they ran. A case that
continued the bash case before it (`current=...`) is a test of its own that
first runs that case's passes.
"""

from __future__ import annotations

import errno
import os
import tempfile
from collections.abc import Callable

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, timed_out, write_node

from filone import lib
from filone.scripts import reconcile
from filone.system import Die, Host, Result

NODE = "testnode"
CHECKOUT = "/opt/fil-one"
STATE = "/mnt/fil-one/control/state"
METRICS = f"{STATE}/metrics"
POSTGRES_REPORT = f"{METRICS}/postgres.prom"
HEAD = "0123456789abcdef0123456789abcdef01234567"


class Machine(FakeRunner):
    """git, docker and the checkout's deploy scripts, as the bash stubs answered them."""

    def __init__(self) -> None:
        super().__init__()
        # git: the checkout's HEAD, origin's branches, and the commits it has.
        self.head = HEAD
        self.origin = {"main": HEAD}
        self.commits = {HEAD}
        self.fetch_fails = False
        self.dirty = False
        # What `git diff --name-only a b` lists, by (a, b).
        self.changes: dict[tuple[str, str], list[str]] = {}
        # OpenBao's KV store, by (path, field).
        self.bao: dict[tuple[str, str], str] = {}
        self.bao_down = False
        # Docker.
        self.docker_stop_fails = False
        self.docker_no_container = False
        self.docker_not_answering = False
        self.import_container = False
        self.import_lb_container = False
        self.import_replicas: list[str] = []
        self.unhealthy: set[str] = set()
        self.docker_restart_fails = False
        self.postgres_running = False
        self.psql_answer = ""
        self.psql_error: str | None = None
        self.psql_status = 2
        self.docker_ps_fails = False
        self.docker_ps_hangs = False
        self.docker_exec_hangs = False
        # The deploy scripts: what ran, which fail, and the firewall's table.
        self.deploys: list[str] = []
        self.fail: set[str] = set()
        self.firewall_loaded = False

    # --- git -------------------------------------------------------------------

    def cmd_git(self, call: Call) -> Result:
        args = call.argv[3:]  # after -C <checkout>
        if args[:1] == ("diff",) and "--quiet" in args:
            return Result(1 if self.dirty else 0)
        if args[:1] == ("status",):
            return Result(0, " M nodes/testnode/node.env\n")
        if args == ("rev-parse", "HEAD"):
            return Result(0, f"{self.head}\n")
        if args[:1] == ("fetch",):
            if self.fetch_fails:
                return Result(
                    128,
                    "",
                    "fatal: '/srv/origin.git' does not appear to be a git repository\n",
                )
            return Result(0)
        if args[:3] == ("reset", "--quiet", "--hard"):
            ref = args[3]
            sha = (
                self.origin.get(ref.removeprefix("origin/")) if ref.startswith("origin/") else None
            )
            if sha is None and ref in self.commits:
                sha = ref
            if sha is None:
                return Result(128, "", f"fatal: ambiguous argument '{ref}'\n")
            self.head = sha
            return Result(0)
        if args[:2] == ("cat-file", "-e"):
            return Result(0 if args[2].removesuffix("^{commit}") in self.commits else 128)
        if args[:2] == ("diff", "--name-only"):
            return Result(0, "".join(f"{p}\n" for p in self.changes.get((args[2], args[3]), [])))
        raise AssertionError(f"unexpected git call: {call.line}")

    # --- docker ----------------------------------------------------------------

    def cmd_docker(self, call: Call) -> Result:
        args = call.argv[1:]
        verb = args[0]
        last = args[-1]
        if verb == "stop" and self.docker_stop_fails:
            return Result(1)
        if verb == "inspect":
            if self.docker_no_container:
                return Result(1, "", f"Error: No such container: {last}\n")
            if self.docker_not_answering:
                return Result(1, "", "Cannot connect to the Docker daemon\n")
            if (last == "filone-import-service" and not self.import_container) or (
                last == "filone-import-lb" and not self.import_lb_container
            ):
                return Result(1, "", f"Error: No such container: {last}\n")
        if verb == "ps" and call.contains(" label=com.docker.compose.service=import-service "):
            return Result(0, "".join(f"{i}\n" for i in self.import_replicas))
        if verb == "inspect" and call.contains("{{.State.Health.Status}}"):
            health = "unhealthy" if last in self.unhealthy else "healthy"
            return Result(0, f"running {health}\n")
        if verb == "restart" and self.docker_restart_fails:
            return Result(1)
        if verb == "inspect" and call.contains(" -f {{.State.Running}} "):
            return Result(0, "true\n")
        if verb == "compose" and call.contains(" config ") and call.contains("--format json"):
            return Result(0, '{"services": {}}\n')
        if verb == "ps" and call.contains(" label=com.docker.compose.service=postgres "):
            if self.docker_ps_fails:
                return Result(1, "", "Cannot connect to the Docker daemon\n")
            if self.docker_ps_hangs:
                return self.hang(call)
            return Result(0, "pg-container\n" if self.postgres_running else "")
        if verb == "exec" and call.contains(" pg-container "):
            if self.docker_exec_hangs:
                return self.hang(call)
            if self.psql_error is not None:
                return Result(self.psql_status, "", self.psql_error)
            return Result(0, self.psql_answer)
        if verb != "exec":
            return Result(0)
        if "bao" not in args:
            return Result(0)
        bao = args[args.index("bao") + 1 :]
        if self.bao_down:
            return Result(2)
        if bao[:2] == ("kv", "get"):
            field = ""
            path = ""
            for arg in bao[2:]:
                if arg.startswith("-field="):
                    field = arg.removeprefix("-field=")
                elif not arg.startswith("-"):
                    path = arg
            if not any(p == path for p, _ in self.bao):
                return Result(2)
            if not field:
                return Result(0)
            if (path, field) not in self.bao:
                return Result(1)
            return Result(0, self.bao[(path, field)])
        return Result(0)

    def hang(self, call: Call) -> Result:
        """A Docker call that never answers: killed at its deadline, which it must have."""
        assert call.timeout is not None, f"waits forever: {call.line}"
        return timed_out()

    # --- The checkout's deploy scripts -----------------------------------------

    def deploy(self, name: str) -> Result:
        self.deploys.append(name)
        return Result(1 if name in self.fail else 0)

    def cmd_deploy_platform_py(self, call: Call) -> Result:
        return self.deploy("deploy-platform.py")

    def cmd_deploy_apps_py(self, call: Call) -> Result:
        result = self.deploy("deploy-apps.py")
        # As the real one does, when OpenBao holds no hilt proof.
        if result.ok and ("ingot", "hilt_proof") not in self.bao:
            return Result(1, "", "ERROR: OpenBao has no hilt-to-ingot delegation\n")
        return result

    def cmd_deploy_rag_py(self, call: Call) -> Result:
        return self.deploy("deploy-rag.py")

    def cmd_deploy_import_py(self, call: Call) -> Result:
        return self.deploy("deploy-import.py")

    def cmd_import_firewall_py(self, call: Call) -> Result:
        if call.argv[1:2] == ("loaded",):
            self.deploys.append("import-firewall.py loaded")
            return Result(0 if self.firewall_loaded else 1)
        return self.deploy("import-firewall.py")


class Case:
    def __init__(self, root: str, replicas: str = "") -> None:
        self.files = MountedFiles(root)
        self.root = root
        write_node(
            self.files,
            NODE,
            node_env=(
                f"FILONE_NODE={NODE}\nSTAGE=test\nREGION_LABEL=test-1\n"
                f"FILONE_TAKES_BACKUPS=false\nIMPORT_SERVICE_REPLICAS={replicas}\n"
            ),
        )
        self.files.write(f"{CHECKOUT}/nodes/{NODE}/apps/compose.yml", "services: {}\n")
        self.files.write(f"{CHECKOUT}/nodes/{NODE}/platform/compose.yml", "services: {}\n")
        self.files.write("/etc/fil-one/bao-token", "host-token\n")
        self.m = Machine()
        # A provisioned node: Ingot has its identity and its region-key token.
        self.m.bao[("ingot", "identity_pem")] = "pem"
        self.m.bao[("ingot", "regionkey_token")] = "token"
        self.status = 0
        self.output = ""
        self.host: Host | None = None

    def run(self) -> None:
        self.m.deploys = []
        h, output = make_host(self.root, runner=self.m, files=self.files)
        self.host = h
        try:
            self.status = reconcile.main(h, [])
        except Die as error:
            h.warn(f"ERROR: {error.message}")
            self.status = error.status
        finally:
            h.locks.release_all()
        self.output = output.getvalue()

    # --- Setting up ------------------------------------------------------------

    def onboarded(self) -> None:
        self.m.bao[("ingot", "hilt_proof")] = "proof"

    def deployed_at_head(self) -> None:
        """Platform and apps deployed at HEAD since boot: nothing to deploy unless a
        retry marker asks for one."""
        self.onboarded()
        self.files.make_dirs(f"{STATE}/revisions")
        self.files.write(f"{STATE}/revisions/platform", f"{self.m.head}\n")
        self.files.write(f"{STATE}/revisions/apps", f"{self.m.head}\n")
        self.files.touch("/run/fil-one/apps-deployed")

    def touch_state(self, *names: str) -> None:
        self.files.make_dirs(STATE)
        for name in names:
            self.files.touch(f"{STATE}/{name}")

    def postgres_running(self, answer: str) -> None:
        self.m.postgres_running = True
        self.m.psql_answer = f"{answer}\n"

    # --- Checks ----------------------------------------------------------------

    def succeeded(self) -> bool:
        return self.status == 0

    def failed(self) -> bool:
        return self.status != 0

    def said(self, text: str) -> bool:
        return text in self.output

    def deployed(self, name: str) -> bool:
        return name in self.m.deploys

    def only_deployed(self, name: str) -> bool:
        return self.m.deploys == [name]

    def stamped(self, project: str) -> bool:
        return self.files.is_file(f"{STATE}/deploys/{project}")

    def stopped(self, container: str) -> bool:
        return self.m.ran(f"docker stop {container}")

    def not_stopped(self) -> bool:
        return not any(line.startswith("docker stop") for line in self.m.lines)

    def restarted(self, container: str) -> bool:
        return self.m.ran(f"docker restart {container}")

    def restarted_none(self) -> bool:
        return not any(line.startswith("docker restart") for line in self.m.lines)

    def retry_marker(self) -> bool:
        return self.files.exists(f"{STATE}/import-retry")

    def reported(self) -> bool:
        return self.files.is_file(POSTGRES_REPORT)

    def reports(self, line: str) -> bool:
        return self.reported() and line in self.files.read_text(POSTGRES_REPORT).split("\n")

    def no_temp_report(self) -> bool:
        return not any(name.startswith(".postgres.") for name in self.files.listdir(METRICS))


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


@pytest.fixture
def replicas_case(tmp_path) -> Case:
    return Case(str(tmp_path), replicas="2")


def show(c: Case) -> str:
    return "\n" + "".join(f"       | {line}\n" for line in c.output.split("\n"))


# --- What a pass deploys --------------------------------------------------------


def test_onboarded(case: Case) -> None:
    c = case
    c.onboarded()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("deploy-platform.py"), "deploys the platform"
    assert c.deployed("deploy-apps.py"), "deploys the apps"
    # Not in the bash test: the deploys run under the lock reconcile holds.
    deploys = c.m.named("deploy-apps.py")
    assert deploys[0].env.get("FILONE_DEPLOY_LOCK_HELD") == "1", (
        "tells the deploys it holds the lock"
    )
    assert c.said("  platform has no deployed revision to compare against"), "says why"


def test_not_onboarded(case: Case) -> None:
    # No hilt proof, so the apps deploy refuses. The pass has to fail rather
    # than go green with the apps down.
    c = case
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.deployed("deploy-apps.py"), "attempts the apps deploy"


def test_openbao_sealed_or_unreachable(case: Case) -> None:
    c = case
    c.m.bao_down = True
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert not c.deployed("deploy-platform.py"), "deploys nothing"
    assert not c.stamped("reconcile"), "does not stamp the reconcile pass"


def test_deployed_nothing_to_retry(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.m.deploys == [], "deploys nothing"


def import_retry_case(c: Case) -> None:
    c.deployed_at_head()
    c.touch_state("import-retry")
    c.run()


def test_deployed_an_import_service_deploy_to_retry(case: Case) -> None:
    c = case
    import_retry_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("deploy-import.py"), "retries the import service"
    assert c.only_deployed("deploy-import.py"), "and nothing else"
    assert c.said("the import service has a deploy to retry"), "says so"


def test_deployed_the_import_service_retry_fails(case: Case) -> None:
    c = case
    import_retry_case(c)
    c.m.fail.add("deploy-import.py")
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("deploy-import.py"), "retried it"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def import_deployed_case(c: Case) -> None:
    c.deployed_at_head()
    c.touch_state("apps-import-service.sha256")
    c.m.import_container = True
    c.run()


def test_deployed_the_import_service_deployed_before(case: Case) -> None:
    c = case
    import_deployed_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("import-firewall.py"), "applies the import service's firewall"
    assert c.only_deployed("import-firewall.py"), "and deploys nothing"


def test_deployed_the_import_service_deployed_before_its_firewall_fails_with_the_table_loaded(
    case: Case,
) -> None:
    c = case
    import_deployed_case(c)
    c.m.fail.add("import-firewall.py")
    c.m.firewall_loaded = True
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("import-firewall.py"), "tried the firewall"
    assert c.said("WARNING: the import service's firewall"), "warns"
    assert c.said("the loaded table stays in force as it is"), "says the loaded table stays"
    assert c.not_stopped(), "leaves the service running"
    assert not c.retry_marker(), "asks for no retry"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def firewall_gone_case(c: Case) -> None:
    c.deployed_at_head()
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    c.m.import_container = True
    c.run()


def test_deployed_the_import_service_deployed_before_its_firewall_fails_with_no_table(
    case: Case,
) -> None:
    c = case
    firewall_gone_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("import-firewall.py loaded"), "asks whether the table is loaded"
    assert c.said("stopping the import service so its port is not open to every address"), "warns"
    assert c.stopped("filone-import-service"), "stops the service"
    assert c.retry_marker(), "leaves a retry for the next pass"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_deployed_the_import_services_firewall_fails_with_no_table_the_next_pass(
    case: Case,
) -> None:
    c = case
    firewall_gone_case(c)
    c.m.fail.discard("import-firewall.py")
    c.m.calls.clear()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("deploy-import.py"), (
        "runs the service's deploy, which loads the table and starts it"
    )
    assert c.not_stopped(), "stops nothing"


# A deploy that rendered a changed file forgot the hash, then failed before it
# recreated the service, so the old container still runs with no hash.
def old_container_case(c: Case) -> None:
    c.deployed_at_head()
    c.m.import_container = True
    c.run()


def test_deployed_an_old_import_service_container_left_without_the_recorded_hash(
    case: Case,
) -> None:
    c = case
    old_container_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("import-firewall.py"), "applies the import service's firewall"
    assert c.only_deployed("import-firewall.py"), "and deploys nothing"


def test_deployed_an_old_import_service_container_left_without_the_recorded_hash_its_firewall_fails_with_no_table(  # noqa: E501
    case: Case,
) -> None:
    c = case
    old_container_case(c)
    c.m.fail.add("import-firewall.py")
    c.m.calls.clear()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("stopping the import service so its port is not open to every address"), "warns"
    assert c.stopped("filone-import-service"), "stops the service"
    assert c.retry_marker(), "leaves a retry for the next pass"


# With IMPORT_SERVICE_REPLICAS set, the load balancer publishes the port, and
# the replicas, which Compose names itself, publish nothing.
def test_deployed_with_replicas_the_import_services_firewall_fails_with_no_table(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    c.m.import_lb_container = True
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.stopped("filone-import-lb"), "stops the load balancer"
    assert c.said("filone-import-service does not exist"), "says there is no single process to stop"
    assert c.retry_marker(), "leaves a retry for the next pass"


def lb_without_hash_case(c: Case) -> None:
    c.deployed_at_head()
    c.m.import_lb_container = True
    c.run()


def test_deployed_with_replicas_a_load_balancer_left_without_the_recorded_hash(
    case: Case,
) -> None:
    c = case
    lb_without_hash_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("import-firewall.py"), "applies the import service's firewall"
    assert c.only_deployed("import-firewall.py"), "and deploys nothing"


def test_deployed_with_replicas_a_load_balancer_left_without_the_recorded_hash_its_firewall_fails_with_no_table(  # noqa: E501
    case: Case,
) -> None:
    c = case
    lb_without_hash_case(c)
    c.m.fail.add("import-firewall.py")
    c.m.calls.clear()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.stopped("filone-import-lb"), "stops the load balancer"


def test_deployed_no_import_service_container_no_recorded_hash_and_docker_does_not_answer(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.m.docker_not_answering = True
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert not c.deployed("import-firewall.py"), "leaves the import service's firewall alone"


def test_deployed_the_import_services_firewall_fails_with_no_table_and_it_cannot_be_stopped(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.m.import_container = True
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    c.m.docker_stop_fails = True
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.said("could not stop filone-import-service"), "says why"
    assert not c.stamped("reconcile"), "does not stamp the reconcile pass"


# What a node set back to placeholders leaves: deploy-import.py removed the
# container and kept the configuration hash.
def test_deployed_the_import_services_firewall_fails_with_no_table_and_no_container(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    c.m.docker_no_container = True
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("filone-import-service does not exist"), "says there is nothing to stop"
    assert c.not_stopped(), "stops nothing"
    assert c.retry_marker(), "leaves a retry for the next pass"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_deployed_the_import_services_firewall_fails_with_no_table_and_docker_does_not_answer(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    c.m.docker_not_answering = True
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.said("could not ask Docker whether filone-import-service exists"), "says why"
    assert not c.stamped("reconcile"), "does not stamp the reconcile pass"


# The marker is a link into a directory that does not exist, so it cannot be
# written.
def test_deployed_the_import_services_firewall_fails_with_no_table_and_the_retry_cannot_be_written(
    case: Case,
) -> None:
    c = case
    c.deployed_at_head()
    c.m.import_container = True
    c.touch_state("apps-import-service.sha256")
    c.m.fail.add("import-firewall.py")
    os.symlink(f"{c.root}/nowhere/import-retry", c.files.path(f"{STATE}/import-retry"))
    c.run()
    assert c.stopped("filone-import-service"), "stops the service first" + show(c)
    assert c.failed(), "exits non-zero"
    assert c.said(f"could not write {STATE}/import-retry"), "says why"
    assert not c.stamped("reconcile"), "does not stamp the reconcile pass"


# A replica whose healthcheck fails keeps running, and Docker's restart policy
# acts only on one that exits, so each pass restarts it, alone.
def unhealthy_replica_case(c: Case) -> None:
    c.deployed_at_head()
    c.m.import_replicas = ["id-1", "id-2"]
    c.m.unhealthy = {"id-2"}
    c.run()


def test_deployed_with_replicas_one_replica_unhealthy(replicas_case: Case) -> None:
    c = replicas_case
    unhealthy_replica_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.restarted("id-2"), "restarts the unhealthy replica"
    assert not c.restarted("id-1"), "leaves the healthy one"
    assert c.said("import-service: container id-2 is unhealthy; restarting it alone"), "says so"
    assert c.m.deploys == [], "deploys nothing"


def test_deployed_with_replicas_one_replica_unhealthy_the_restart_fails(
    replicas_case: Case,
) -> None:
    c = replicas_case
    unhealthy_replica_case(c)
    c.m.docker_restart_fails = True
    c.m.calls.clear()
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("WARNING: could not restart the import service's unhealthy replicas"), "warns"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_deployed_with_replicas_every_replica_healthy(replicas_case: Case) -> None:
    c = replicas_case
    c.deployed_at_head()
    c.m.import_replicas = ["id-1", "id-2"]
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.restarted_none(), "restarts nothing"


# One process carries the same compose label. Its deploy recreates it when it
# is unhealthy; a pass leaves it alone.
def test_deployed_as_one_process_unhealthy(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.m.import_replicas = ["id-1"]
    c.m.unhealthy = {"id-1"}
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.restarted_none(), "restarts nothing"
    assert c.m.deploys == [], "deploys nothing"


def test_deployed_both_retries(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.touch_state("import-retry", "rag-retry")
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.deployed("deploy-rag.py"), "retries Bucket Intelligence"
    assert c.deployed("deploy-import.py"), "retries the import service"
    assert not c.deployed("deploy-apps.py"), "deploys no app"


def test_an_apps_deploy_with_an_import_retry_pending(case: Case) -> None:
    c = case
    c.onboarded()
    c.touch_state("import-retry")
    c.run()
    assert c.deployed("deploy-apps.py"), "deploys the apps" + show(c)
    assert not c.deployed("deploy-import.py"), "leaves the import service to the apps deploy"


# --- The Postgres WAL report ----------------------------------------------------


def postgres_case(c: Case) -> None:
    """Deployed at HEAD, Postgres running, and a pass that reports on it."""
    c.deployed_at_head()
    c.postgres_running("123456789 987654")
    c.run()


def test_postgres_running(case: Case) -> None:
    c = case
    postgres_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.reports("postgres_wal_position_bytes 123456789"), "reports the WAL position"
    assert c.reports("# TYPE postgres_wal_position_bytes counter"), "as a counter"
    assert c.reports("postgres_databases_size_bytes 987654"), "and the databases' size"
    assert c.reports("# TYPE postgres_databases_size_bytes gauge"), "as a gauge"
    assert (c.files.mode(POSTGRES_REPORT) or 0) & 0o644 == 0o644, "readable by Alloy"
    assert c.no_temp_report(), "leaves no file half-written"
    assert any(" pg-container timeout 10 psql " in line for line in c.m.lines), (
        "gives psql a time limit"
    )
    assert any(
        "docker exec -e PGOPTIONS=-c statement_timeout=8s pg-container " in line
        for line in c.m.lines
    ), "and its query one on the server"
    assert "WARNING" not in c.output, "warns of nothing"


def test_postgres_running_then_stopped(case: Case) -> None:
    c = case
    postgres_case(c)
    c.m.postgres_running = False
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("WARNING: Postgres is not running"), "warns"
    assert not c.reported(), "removes the last report"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_postgres_not_answering(case: Case) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.psql_error = "psql: error: the database system is starting up\n"
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("the database system is starting up"), "warns with psql's answer"
    assert not c.reported(), "removes the last report"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


# timeout stops psql without a word, with status 124 from GNU's on Debian and
# 143 from BusyBox's on Alpine.
def debian_timeout_case(c: Case) -> None:
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.psql_error = ""
    c.m.psql_status = 124
    c.run()


def test_postgres_not_answering_in_time_on_debian(case: Case) -> None:
    c = case
    debian_timeout_case(c)
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("no WAL position (status 124): no answer in time (psql has 10s, Docker 20s)"), (
        "warns that it timed out"
    )
    assert not c.reported(), "removes the last report"


def test_postgres_not_answering_in_time_on_alpine(case: Case) -> None:
    c = case
    debian_timeout_case(c)
    c.m.psql_error = None
    c.run()
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.psql_error = ""
    c.m.psql_status = 143
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("no WAL position (status 143): no answer in time (psql has 10s, Docker 20s)"), (
        "warns that it timed out"
    )
    assert not c.reported(), "removes the last report"


def test_docker_not_listing_the_postgres_container(case: Case) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.docker_ps_fails = True
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("WARNING: Docker did not list the Postgres container"), "warns"
    assert not c.reported(), "removes the last report"


# A Docker call that runs past its deadline is killed, so the pass goes on with
# the deploy lock rather than waiting out the unit's start timeout. Each case
# shortens the deadline to a second; the fake Docker returns what a runner
# returns for a command it killed at its deadline.
def killed_at(c: Case, wait: float) -> bool:
    return any(
        call.timeout == wait and " label=com.docker.compose.service=postgres " in f" {call.line} "
        for call in c.m.calls
    )


def test_docker_not_listing_the_postgres_container_in_time(
    case: Case, monkeypatch: pytest.MonkeyPatch
) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.docker_ps_hangs = True
    monkeypatch.setattr(lib, "POSTGRES_WAL_DOCKER_WAIT", 1)
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert killed_at(c, 1), "goes on at the deadline"
    assert c.said("WARNING: Docker did not list the Postgres container within 1s"), "warns"
    assert not c.reported(), "removes the last report"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_docker_not_answering_the_exec_in_time(case: Case, monkeypatch: pytest.MonkeyPatch) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.m.docker_exec_hangs = True
    monkeypatch.setattr(lib, "POSTGRES_WAL_DOCKER_WAIT", 1)
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert any(call.timeout == 1 and " pg-container " in f" {call.line} " for call in c.m.calls), (
        "goes on at the deadline"
    )
    assert c.said("no answer in time (psql has 10s, Docker 1s)"), "warns"
    assert not c.reported(), "removes the last report"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_postgres_answering_with_one_number(case: Case) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    c.postgres_running("123456789")
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("Postgres gave no WAL position (status 0): 123456789"), "warns"
    assert not c.reported(), "removes the last report"


def failing_for_report(real: Callable, matches: Callable[..., bool], error: OSError) -> Callable:
    def wrapper(*args, **kwargs):
        if matches(*args, **kwargs):
            raise error
        return real(*args, **kwargs)

    return wrapper


def test_postgres_running_the_report_cannot_be_written(
    case: Case, monkeypatch: pytest.MonkeyPatch
) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    # mkstemp fails for the report alone, as on a full or read-only metrics
    # directory.
    monkeypatch.setattr(
        tempfile,
        "mkstemp",
        failing_for_report(
            tempfile.mkstemp,
            lambda *a, **k: k.get("prefix") == ".postgres.prom.",
            OSError(errno.ENOSPC, "No space left on device"),
        ),
    )
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    # The bash said "could not create a file in <metrics dir>" when its mktemp
    # failed; Files.write makes the temporary file and the rename one step, and
    # filone.lib says "could not write <report>" for either.
    assert c.said(f"could not write {POSTGRES_REPORT}"), "warns"
    assert not c.reported(), "removes the last report"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_postgres_running_the_report_cannot_be_put_in_place(
    case: Case, monkeypatch: pytest.MonkeyPatch
) -> None:
    c = case
    postgres_case(c)
    assert c.reported(), "reports on the pass before" + show(c)
    monkeypatch.setattr(
        os,
        "replace",
        failing_for_report(
            os.replace,
            lambda src, dst, *a, **k: str(dst).endswith("/postgres.prom"),
            OSError(errno.EIO, "Input/output error"),
        ),
    )
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said(f"could not write {POSTGRES_REPORT}"), "warns"
    assert not c.reported(), "removes the last report"
    assert c.no_temp_report(), "leaves no file half-written"
    assert c.stamped("reconcile"), "stamps the reconcile pass"


def test_postgres_running_the_fetch_fails(case: Case) -> None:
    c = case
    c.postgres_running("123456789 987654")
    c.m.fetch_fails = True
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.m.deploys == [], "deploys nothing"
    assert c.reports("postgres_wal_position_bytes 123456789"), "still reports the WAL position"


def test_postgres_running_the_apps_deploy_fails(case: Case) -> None:
    c = case
    c.postgres_running("123456789 987654")
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.reports("postgres_wal_position_bytes 123456789"), "still reports the WAL position"


def test_postgres_running_openbao_sealed_or_unreachable(case: Case) -> None:
    c = case
    c.m.bao_down = True
    c.postgres_running("123456789 987654")
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.reports("postgres_wal_position_bytes 123456789"), "still reports the WAL position"


# --- Not in the bash test -------------------------------------------------------

NEW = "fedcba9876543210fedcba9876543210fedcba98"


def test_a_new_commit_deploys_the_project_it_touches(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.m.origin["main"] = NEW
    c.m.commits.add(NEW)
    c.m.changes[(HEAD, NEW)] = [f"nodes/{NODE}/apps/compose.yml"]
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said(f"  {HEAD[:8]} -> {NEW[:8]}"), "says where the checkout moved"
    assert c.said(f"  apps changed since {HEAD[:8]}"), "says the apps changed"
    assert c.m.deploys == ["deploy-apps.py"], "deploys the apps alone"
    assert c.m.head == NEW, "resets the checkout to origin"


def test_a_recorded_revision_the_repository_no_longer_has(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.files.write(f"{STATE}/revisions/platform", f"{NEW}\n")
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.said("  platform has no deployed revision to compare against"), "says so"
    assert c.m.deploys == ["deploy-platform.py"], "deploys the platform"


def test_uncommitted_changes_to_tracked_files(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.m.dirty = True
    c.run()
    assert c.failed(), "exits non-zero" + show(c)
    assert c.said(" M nodes/testnode/node.env"), "shows what changed"
    assert c.said(f"ERROR: {CHECKOUT} has uncommitted changes to tracked files; not reconciling"), (
        "refuses"
    )
    assert not any(call.has("fetch") for call in c.m.named("git")), "fetches nothing"


def test_the_staging_host_caddy_snippet_changed(case: Case) -> None:
    c = case
    c.deployed_at_head()
    c.files.append("/etc/fil-one/node.conf", "FILONE_HOST_CADDY=true\n")
    c.m.origin["main"] = NEW
    c.m.commits.add(NEW)
    c.m.changes[(HEAD, NEW)] = [f"nodes/{NODE}/platform/config/caddy/host-caddy.caddy"]
    c.run()
    assert c.succeeded(), "exits zero" + show(c)
    assert c.m.named("reload-staging-host-caddy.py"), "reloads the host's Caddy"
    assert c.m.deploys == ["deploy-platform.py"], "and deploys the platform"
