"""deploy_import: the import service's deploy, case for case with
deploy-import.test.sh, and the checks of lib.test.sh that read deploy-import.sh
or the import service's compose definition.

From deploy-import.test.sh: the order of a replica deploy (PgBouncer, then the
replicas, then the load balancer, each healthy before the next starts), the
load balancer's bind created only after the firewall table, PgBouncer's
rendered pool, files and the replicas' DSN, an image that keeps its state in
memory, a replica count out of range, a changed PgBouncer config, one
unhealthy replica restarted alone, a PgBouncer that never turns healthy, the
switch back to one process, one unhealthy process recreated as before, the
bucket list rendered from OpenBao, refused, and removed, and settings set back
to a placeholder. One case more: the image pulled with a login that lives on
the tmpfs.

From lib.test.sh: "a changed site secret, replacing the file the last deploy
wrote", the three forget_hash_on_change render cases, and the checks under
`current="deploy-import.sh"` and `current="the import service's compose
definition"`. The import service helper cases are in test_import_service.py.

The bash test stubbed lib.sh's helpers; here the real helpers run against a
FakeRunner that answers docker (compose, OpenBao, the network, images,
containers and their health), install, chown, mktemp and import-firewall.py.
What a render reports as changed is chosen per case by a Files subclass, as
STUB_RENDERED chose it, and the real templates of prod/us-east-2 are rendered.
Every firewall load, compose up and pull, health check, hash record, write,
install, chown, restart and removal is logged in order, as $STUB_STATE/calls.
"""

from __future__ import annotations

import base64
import json
import os
import re
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import import_service as imp
from filone import lib
from filone import node as node_mod
from filone.node import Node
from filone.scripts import deploy_import
from filone.system import Die, Host, Result, SubprocessRunner

NODES = Path(__file__).resolve().parents[3] / "nodes"
PROD = NODES / "prod" / "us-east-2" / "apps"
SCRIPT = Path(deploy_import.__file__)

CHECKOUT = "/opt/fil-one"
NODE_DIR = f"{CHECKOUT}/nodes/test"
SECRETS = "/run/fil-one/secrets"
STATE = "/mnt/fil-one/control/state"
DIGEST = "sha256:" + "a" * 64
IMAGE = f"registry.example/import:v1@{DIGEST}"
SITE_SECRET = base64.b64encode(b"s" * 32).decode()
LEDGER_DSN = "host=db.example dbname=ledger user=import sslmode=verify-full"
ALL = ("apps-import-service", "apps-import-lb", "apps-import-pgbouncer")
REPLICAS_FILE = "-f [^ ]*/import-replicas.yml"

# What `compose config --format json` answers, the same with or without the
# replica file, so a recorded hash matches.
DEFINITION = json.dumps(
    {
        "services": {
            "import-service": {"image": IMAGE},
            "import-lb": {"image": f"haproxy:3.2-alpine@{DIGEST}"},
            "import-pgbouncer": {"image": f"registry.example/pgbouncer:1@{DIGEST}"},
        }
    }
)


class Machine(FakeRunner):
    """docker, install, chown, mktemp and import-firewall.py, as the bash stubs answered.

    buckets is OpenBao's import-service#buckets, absent when None. in_memory
    is an image without the stateless label. broken lists services that never
    turn healthy, and unhealthy the containers Docker reports unhealthy.
    image_present False makes the image one to pull.
    """

    def __init__(self, log: list[str]) -> None:
        super().__init__()
        self.log = log
        self.buckets: str | None = None
        self.in_memory = False
        self.broken: set[str] = set()
        self.unhealthy: set[str] = set()
        self.image_present = True
        self.docker_configs: list[str] = []

    def cmd_import_firewall_py(self, call: Call) -> Result:
        self.log.append("firewall")
        return Result(0)

    def cmd_install(self, call: Call) -> Result:
        self.log.append(call.line)
        if call.argv[1] == "-d":
            os.makedirs(call.argv[-1], exist_ok=True)
        return Result(0)

    def cmd_chown(self, call: Call) -> Result:
        self.log.append(call.line)
        return Result(0)

    def cmd_mktemp(self, call: Call) -> Result:
        path = call.argv[-1].replace("XXXXXX", "abc123")
        os.makedirs(path)
        self.docker_configs.append(path)
        return Result(0, path + "\n")

    def cmd_docker(self, call: Call) -> Result:
        args = list(call.argv[1:])
        if args[0] == "compose":
            return self.compose(args[1:])
        if args[0] == "exec":
            return self.bao(args)
        if args[:2] == ["network", "inspect"]:
            self.log.append("network-inspect")
            return Result(0, "172.30.0.0/16\n" if "Subnet" in call.line else "")
        if args[:2] == ["image", "inspect"]:
            if "-f" not in args:
                return Result(0 if self.image_present else 1)
            if "stateless" in args[3]:
                self.log.append(f"image-check {args[-1]}")
                return Result(0, "\n" if self.in_memory else "5\n")
            return Result(0, "sha256:image\n")
        if args[0] == "inspect":
            return self.inspect(args)
        if args[0] == "rm":
            self.log.append(f"remove {args[-1]}")
            return Result(0)
        if args[0] == "ps":
            self.log.append("remove replicas")
            return Result(0)
        if args[0] == "restart":
            self.log.append(f"restart {args[1]}")
            self.unhealthy.discard(args[1])
            return Result(0)
        if args[0] in ("login", "pull"):
            self.log.append(f"docker {args[0]} {args[1]}")
            return Result(0)
        return Result(2, "", f"unexpected docker {call.line}\n")

    def compose(self, args: list[str]) -> Result:
        if "--no-interpolate" in args:
            return Result(0, "ingot\nimport-service\n")
        kept: list[str] = []
        while args and args[0] in ("--project-directory", "-p", "--env-file", "-f"):
            if args[0] == "-f":
                kept += args[:2]
            args = args[2:]
        command = args[0]
        if command in ("up", "pull"):
            self.log.append(" ".join(["compose", *kept, *args]))
            return Result(0)
        if command == "config":
            return Result(0, DEFINITION + "\n")
        if command == "ps":
            service = args[-1]
            if service == "import-service" and any("import-replicas.yml" in a for a in kept):
                return Result(0, "id-import-service-1\nid-import-service-2\n")
            return Result(0, f"id-{service}\n")
        return Result(0)

    def bao(self, args: list[str]) -> Result:
        if "status" in args:
            return Result(0)
        field = next(a for a in args if a.startswith("-field=")).removeprefix("-field=")
        if field == "buckets":
            return Result(0, self.buckets) if self.buckets else Result(2)
        if field == "ledger_dsn":
            return Result(0, LEDGER_DSN + "\n")
        if field == "site_secret":
            return Result(0, SITE_SECRET + "\n")
        return Result(0, "value\n")

    def inspect(self, args: list[str]) -> Result:
        if args[1:3] == ["--type", "container"]:
            if "-f" not in args:
                # import_service_remove asking whether its container exists.
                return Result(0)
            container = args[-1]
            health = "unhealthy" if container in self.unhealthy else "healthy"
            return Result(0, f"running {health}\n")
        if args[2] == "{{.Image}}":
            return Result(0, "sha256:image\n")
        # wait_healthy's inspect of a service's containers.
        ids = args[3:]
        service = re.sub(r"^id-|-[0-9]+$", "", ids[0])
        health = "unhealthy" if service in self.broken else "healthy"
        if health == "healthy":
            self.log.append(f"healthy {service}")
        rows = [f"/{i}|running|{health}|0|0|2023-11-14T00:00:00Z" for i in ids]
        return Result(0, "\n".join(rows) + "\n")


class RenderedFiles(MountedFiles):
    """Files whose renders report a change only for the names in rendered, as STUB_RENDERED.

    Every render and hash record is logged, as the bash stubs logged them.
    """

    def __init__(self, root: str, log: list[str]) -> None:
        super().__init__(root)
        self.log = log
        self.rendered: set[str] = set()

    def write_if_changed(self, path: str, data: str | bytes, mode: int = 0o644) -> bool:
        name = os.path.basename(path)
        self.log.append(f"write {name}")
        super().write_if_changed(path, data, mode)
        return name in self.rendered

    def write(self, path: str, data: str | bytes, mode: int = 0o644) -> None:
        super().write(path, data, mode)
        if path.startswith(f"{STATE}/") and path.endswith(".sha256"):
            self.log.append(f"record {os.path.basename(path).removesuffix('.sha256')}")


class Case:
    def __init__(self, root: str) -> None:
        self.root = root
        self.log: list[str] = []
        self.files = RenderedFiles(root, self.log)
        self.machine = Machine(self.log)
        self.status = 0
        self.output = ""
        self.placeholder = False
        self.old_buckets = False

    def node_env(self, replicas: str) -> str:
        lease = "PLACEHOLDER" if self.placeholder else "site-a"
        return (
            "FILONE_NODE=test\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\n"
            "IMPORT_SERVICE_PORT=8443\nIMPORT_SERVICE_RECOVERY_PUBLIC_KEY=ab\n"
            f"IMPORT_SERVICE_ALLOWED_CLIENTS=box-1\nIMPORT_SERVICE_LEASE_HOLDER={lease}\n"
            f"IMPORT_SERVICE_S3_BUCKET=packs\nIMPORT_SERVICE_REPLICAS={replicas}\n"
        )

    def host(self) -> Host:
        h, output = make_host(self.root, runner=self.machine, files=self.files)
        h.env["BAO_TOKEN"] = "test-token"
        self._output = output
        return h

    def deploy(self, replicas: str, *recorded: str) -> None:
        """Run the script with the named services' current hashes already recorded."""
        files = self.files
        write_node(files, node="test", node_env=self.node_env(replicas))
        files.write(
            f"{NODE_DIR}/apps/versions.env",
            f"IMPORT_SERVICE_IMAGE={IMAGE}\n"
            f"IMPORT_LB_IMAGE=haproxy:3.2-alpine@{DIGEST}\n"
            f"IMPORT_PGBOUNCER_IMAGE=registry.example/pgbouncer:1@{DIGEST}\n",
        )
        files.make_dirs(f"{NODE_DIR}/apps/templates")
        for name in ("import-service.env.tpl", "import-pgbouncer.ini.tpl"):
            files.write(
                f"{NODE_DIR}/apps/templates/{name}", (PROD / "templates" / name).read_text()
            )
        # The load balancer's and PgBouncer's directories, as a replica deploy
        # left them, so a case can see them removed.
        for directory in ("import-service", "import-lb", "import-pgbouncer"):
            files.make_dirs(f"{SECRETS}/{directory}")
        files.write(f"{SECRETS}/apps.env", "")
        files.make_dirs(STATE)
        if self.old_buckets:
            files.write(f"{SECRETS}/import-service/buckets", "")
        h = self.host()
        n = node_mod.load(h)

        def definition(n: Node, *args: str, **kwargs: object) -> Result:
            return Result(0, DEFINITION)

        for name in recorded:
            service = name.removeprefix("apps-")
            files.write(f"{STATE}/{name}.sha256", lib.compose_config_hash(n, definition, service))
        self.log.clear()

        h = self.host()
        try:
            self.status = deploy_import.main(h, [])
        except Die as error:
            h.warn(f"ERROR: {error.message}")
            self.status = error.status
        h.locks.release_all()
        self.output = self._output.getvalue()

    # --- Reading the log, as the bash helpers did --------------------------------

    def line_of(self, pattern: str) -> int | None:
        for number, line in enumerate(self.log):
            if re.search(pattern, line):
                return number
        return None

    def called(self, pattern: str) -> bool:
        return self.line_of(pattern) is not None

    def not_called(self, pattern: str) -> bool:
        return not self.called(pattern)

    def before(self, first: str, second: str) -> bool:
        a, b = self.line_of(first), self.line_of(second)
        return a is not None and b is not None and a < b

    def said(self, text: str) -> bool:
        return text in self.output

    def exists(self, path: str) -> bool:
        return self.files.exists(path)

    def read(self, path: str) -> str:
        return self.files.read_text(path)

    def env_file_has(self, line: str) -> bool:
        return line in self.read(f"{SECRETS}/import-service.env").split("\n")


@pytest.fixture
def case(tmp_path):
    return Case(str(tmp_path))


# --- Replicas ------------------------------------------------------------------


def test_two_replicas_nothing_changed(case):
    case.deploy("2", *ALL)
    assert case.status == 0, "succeeds"
    assert case.before(r"^image-check registry.example/import:v1@", r"^compose .* up "), (
        "asks the image whether it keeps its state in the ledger before starting anything"
    )
    ini = case.read(f"{SECRETS}/import-pgbouncer/pgbouncer.ini").split("\n")
    assert (
        "default_pool_size = 90" in ini
        and "max_client_conn = 180" in ini
        and "ledger = host=db.example port=5432 dbname=ledger " in ini
    ), "sizes PgBouncer's pool by the replica count"
    assert (
        case.called(r"^write userlist.txt$")
        and case.read(f"{SECRETS}/import-pgbouncer/userlist.txt") == '"import" "value"\n'
    ), "writes PgBouncer's auth file"
    assert case.called(
        r"^chown 998:996 [^ ]*/import-pgbouncer/pgbouncer.ini [^ ]*/import-pgbouncer/userlist.txt$"
    ), "gives PgBouncer's config and auth file to its user"
    assert case.before(r"^firewall$", r"^install -d -m 0555 [^ ]*/secrets/import-lb$"), (
        "creates the load balancer's bind only after loading the firewall table"
    )
    assert case.env_file_has(
        "IST1_PACK_LEDGER='host=import-pgbouncer port=6432 dbname=ledger user=import"
        " sslmode=disable connect_timeout=10'"
    ), "points the replicas at PgBouncer, without TLS on the local hop"
    assert case.not_called(r"^network-inspect$"), "derives no fixed address"
    assert case.called(
        rf"^compose .*{REPLICAS_FILE} up -d --no-recreate --no-deps import-pgbouncer$"
    ), "starts PgBouncer with the replica file"
    assert case.before(r"^healthy import-pgbouncer$", r" up .* import-service$"), (
        "waits for PgBouncer before starting the replicas"
    )
    assert case.called(
        rf"^compose .*{REPLICAS_FILE} up -d --no-recreate --no-deps import-service$"
    ), "starts the replicas with the replica file"
    assert case.before(r"^healthy import-service$", r" up .* import-lb$"), (
        "waits for the replicas before starting the load balancer"
    )
    assert case.before(r"^record apps-import-service$", r" up .* import-lb$"), (
        "records the replicas before starting the load balancer"
    )
    assert case.called(rf"^compose .*{REPLICAS_FILE} up -d --no-recreate --no-deps import-lb$"), (
        "starts the load balancer with the replica file"
    )
    assert case.before(r"^healthy import-lb$", r"^record apps-import-lb$"), (
        "records the load balancer once it is healthy"
    )
    assert case.not_called(r"^restart "), "restarts nothing"
    assert case.not_called(r"^remove "), "removes nothing"
    assert not case.exists(f"{STATE}/import-retry"), "leaves no retry"


def test_an_image_that_keeps_its_state_in_memory(case):
    case.machine.in_memory = True
    case.deploy("2", *ALL)
    assert case.status != 0, "fails"
    assert case.said("keeps its imports in process memory"), "says why"
    assert case.not_called(r" up "), "starts nothing"
    assert case.exists(f"{STATE}/import-retry"), "leaves the retry"


def test_a_replica_count_out_of_range(case):
    case.deploy("17", *ALL)
    assert case.status != 0, "fails"
    assert case.said("set a number from 2 to 16"), "says why"
    assert case.not_called(r" up "), "starts nothing"


def test_a_changed_pgbouncer_config(case):
    case.files.rendered = {"pgbouncer.ini"}
    case.deploy("2", *ALL)
    assert case.status == 0, "succeeds"
    assert case.called(r"up -d --force-recreate --no-deps import-pgbouncer$"), "recreates PgBouncer"
    assert case.called(r"up -d --no-recreate --no-deps import-service$"), (
        "leaves the replicas, which connect anew for every request"
    )
    assert case.called(r"up -d --no-recreate --no-deps import-lb$"), "leaves the load balancer"


def test_one_of_two_replicas_unhealthy_nothing_changed(case):
    case.machine.unhealthy = {"id-import-service-2"}
    case.deploy("2", *ALL)
    assert case.status == 0, "succeeds"
    assert case.called(r"^restart id-import-service-2$"), "restarts the unhealthy replica"
    assert case.not_called(r"^restart id-import-service-1$"), "leaves the healthy one"
    assert case.not_called(r"force-recreate --no-deps import-service$"), "recreates no replica"
    assert case.before(
        r"^restart id-import-service-2$", r"up -d --no-recreate --no-deps import-service$"
    ), "then brings the service to its replica count"


def test_a_pgbouncer_that_never_turns_healthy(case):
    case.machine.broken = {"import-pgbouncer"}
    case.deploy("2", *ALL)
    assert case.status != 0, "fails"
    assert case.not_called(r" up .* import-service$"), "starts no replica"
    assert case.not_called(r"^record apps-import-pgbouncer$"), "does not record PgBouncer"
    assert case.exists(f"{STATE}/import-retry"), "leaves the retry"
    assert case.said(
        "WARNING: the import service is not deployed and healthy.\n"
        "         Piri and Ingot are not affected; the next reconcile pass retries it.\n"
    ), "warns after the error"


# --- One process -----------------------------------------------------------------


def test_back_to_one_process(case):
    case.deploy("", *ALL)
    assert case.status == 0, "succeeds"
    assert case.not_called(r"^image-check "), "asks the image nothing"
    assert case.called(r"^network-inspect$"), "derives the fixed address"
    assert case.not_called(r"^write pgbouncer.ini"), "renders no PgBouncer config"
    assert case.env_file_has(
        "IST1_PACK_LEDGER='host=db.example dbname=ledger user=import sslmode=verify-full'"
    ), "gives the service the ledger's own DSN"
    assert case.before(r"^remove filone-import-lb$", r" up .* import-service$"), (
        "removes the load balancer before starting the service"
    )
    assert case.called(r"^remove filone-import-pgbouncer$"), "removes PgBouncer"
    assert not case.exists(f"{STATE}/apps-import-lb.sha256"), "forgets the load balancer's hash"
    assert not case.exists(f"{STATE}/apps-import-pgbouncer.sha256"), "forgets PgBouncer's hash"
    assert not case.exists(f"{SECRETS}/import-pgbouncer"), "removes PgBouncer's files"
    assert not case.exists(f"{SECRETS}/import-lb"), (
        "removes the load balancer's bind, so a reboot cannot start it"
    )
    assert case.called(r"^compose up -d --no-recreate --no-deps import-service$"), (
        "starts the service without the replica file"
    )
    assert case.not_called(r" up .* import-lb$"), "starts no load balancer"


def test_one_process_unhealthy_nothing_changed(case):
    case.machine.unhealthy = {"id-import-service"}
    case.deploy("", "apps-import-service")
    assert case.status == 0, "succeeds"
    assert case.called(r"^compose up -d --force-recreate --no-deps import-service$"), (
        "recreates it, as before replicas"
    )
    assert case.not_called(r"^restart "), "restarts nothing"


# --- The bucket list -------------------------------------------------------------


def test_a_bucket_list_in_openbao(case):
    buckets = "estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo"
    case.machine.buckets = buckets
    case.deploy("", "apps-import-service")
    assert case.status == 0, "succeeds"
    assert case.read(f"{SECRETS}/import-service/buckets") == buckets + "\n", (
        "renders the list for the service, with a final newline"
    )
    assert case.env_file_has("IST1_PACK_S3_BUCKETS_FILE='/run/import/buckets'"), (
        "points the service at it"
    )
    assert case.called(r"^chown 10001:10001 .*/import-service/buckets"), (
        "gives it to the service's user"
    )


def test_a_bucket_list_that_names_a_bucket_twice(case):
    case.machine.buckets = "estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo"
    case.deploy("", "apps-import-service")
    assert case.status != 0, "fails"
    assert case.said("line 2 lists estate-p001 again"), "says why"
    assert case.not_called(r" up "), "starts nothing"


def test_no_bucket_list_after_one_was_rendered(case):
    case.old_buckets = True
    case.deploy("", "apps-import-service")
    assert case.status == 0, "succeeds"
    assert not case.exists(f"{SECRETS}/import-service/buckets"), "removes the rendered list"
    assert case.env_file_has("IST1_PACK_S3_BUCKETS_FILE=''"), "leaves the service's setting empty"
    assert case.called(r"^compose up -d --force-recreate --no-deps import-service$"), (
        "recreates the service, which read the list at start"
    )


# --- Placeholders ----------------------------------------------------------------


def test_a_setting_back_to_a_placeholder_with_replicas(case):
    case.placeholder = True
    case.deploy("2", *ALL)
    assert case.status == 0, "succeeds"
    assert case.said("IMPORT_SERVICE_LEASE_HOLDER"), "says which"
    assert case.called(r"^remove filone-import-lb$"), "removes the load balancer"
    assert case.called(r"^remove filone-import-pgbouncer$"), "removes PgBouncer"
    assert case.called(r"^remove replicas$"), "removes the replicas"
    assert not case.exists(f"{SECRETS}/import-pgbouncer"), "removes PgBouncer's files"
    assert not case.exists(f"{SECRETS}/import-lb"), "removes the load balancer's bind"
    assert case.not_called(r" up "), "starts nothing"


# --- The pull (not in the bash test) ---------------------------------------------


def test_an_image_to_pull(case):
    case.machine.image_present = False
    case.deploy("", "apps-import-service")
    assert case.status == 0, "succeeds"
    login = next(c for c in case.machine.calls if c.argv[1:2] == ("login",))
    assert login.argv[2:] == ("registry.example", "--username", "value", "--password-stdin"), (
        "logs in to the image's registry as OpenBao's user"
    )
    assert login.input == "value\n", "passes the token on stdin"
    config = case.machine.docker_configs[0]
    assert login.env["DOCKER_CONFIG"] == config, "keeps the login in its own config"
    assert config.startswith(case.files.path(f"{SECRETS}/.docker.")), "on the secrets tmpfs"
    assert case.before(r"^docker login ", r"^docker pull "), "pulls after the login"
    assert not os.path.exists(config), "removes the login after the pull"
    assert case.said("  pulled"), "says so"


# --- lib.test.sh: rendering and forget_hash_on_change ------------------------------


def lib_node(root: str, files: MountedFiles | None = None) -> Node:
    files = files or MountedFiles(root)
    write_node(files, node="test")
    h, _ = make_host(root, files=files)
    n = node_mod.load(h)
    h.files.write(f"{n.state_dir}/apps-import-service.sha256", "recorded\n")
    return n


def test_a_changed_site_secret_replacing_the_file_the_last_deploy_wrote(tmp_path):
    n = lib_node(str(tmp_path))
    label = "filone/import-service#site_secret"
    path = f"{SECRETS}/site-secret"
    secret_a = base64.b64encode(b"a" * 32).decode()
    secret_b = base64.b64encode(b"b" * 32).decode()
    imp.import_site_secret_file(n.h, label, path, secret_a)
    changed = lib.forget_hash_on_change(
        n, "apps-import-service", imp.import_site_secret_file(n.h, label, path, secret_b)
    )
    assert changed, "reports the change"
    assert not n.h.files.exists(f"{n.state_dir}/apps-import-service.sha256"), (
        "forgets the recorded hash, so the service is recreated"
    )


def test_a_render_that_changes_a_file(tmp_path):
    n = lib_node(str(tmp_path))
    assert lib.forget_hash_on_change(n, "apps-import-service", True), "reports the change"
    assert not n.h.files.exists(f"{n.state_dir}/apps-import-service.sha256"), (
        "forgets the recorded hash at once"
    )


def test_a_render_that_changes_nothing(tmp_path):
    n = lib_node(str(tmp_path))
    assert not lib.forget_hash_on_change(n, "apps-import-service", False), "reports no change"
    assert n.h.files.exists(f"{n.state_dir}/apps-import-service.sha256"), "keeps the recorded hash"


class UnremovableFiles(MountedFiles):
    """A state directory whose hash cannot be removed, as a read-only one."""

    def remove(self, path: str) -> None:
        if path.endswith(".sha256"):
            raise PermissionError(path)
        super().remove(path)


def test_a_render_that_changes_a_file_with_the_hash_not_removable(tmp_path):
    n = lib_node(str(tmp_path), UnremovableFiles(str(tmp_path)))
    continued = False
    with pytest.raises(Die) as stopped:
        lib.forget_hash_on_change(n, "apps-import-service", True)
        continued = True
    assert stopped.value.status != 0, "stops the run"
    assert not continued, "goes no further"
    assert "could not forget" in stopped.value.message, "says why"


# --- lib.test.sh: current="deploy-import.sh" --------------------------------------

# The bash checks read deploy-import.sh's lines; these read the module that
# replaces it, for the same properties.
SOURCE = SCRIPT.read_text()
_RENDERS = r"lib\.(?:write_secret_file|render_template)\("


def test_deploy_import():
    assert "            imp.import_service_remove(h, CONTAINER)\n" in SOURCE, (
        "removes the service while a setting is a placeholder"
    )
    wrapped = len(re.findall(r"self\.render(?:_pgbouncer)?\(\s*" + _RENDERS, SOURCE))
    assert wrapped == len(re.findall(_RENDERS, SOURCE)), (
        "renders every secret through forget_hash_on_change"
    )
    render = SOURCE[SOURCE.index("    def render(self") : SOURCE.index("    def render_pgbouncer(")]
    assert "if lib.forget_hash_on_change(self.n, HASH_NAME, changed):" in render, (
        "defines render() through forget_hash_on_change"
    )
    assert len(re.findall(r"def render\(", SOURCE)) == 1, "defines render() once"
    # bash counted six at the start of a line, leaving out the bucket list's,
    # which sat inside an if; here it is counted with them.
    assert len(re.findall(r"self\.render\(\s*" + _RENDERS, SOURCE)) == 7, (
        "renders all six files that way"
    )
    assert len(re.findall(r"self\.render\(\s*imp\.import_site_secret_file\(", SOURCE)) == 1, (
        "renders the site secret that way too"
    )
    assert SOURCE.index("imp.import_site_secret_file(") < SOURCE.index(
        'self.chown_all(secrets, f"{SERVICE_UID}'
    ), "renders the site secret before giving the files to the service's user"
    assert not re.search(r"keys_role_id|keys_secret_id|KEYS_ADDR", SOURCE), (
        "reads no key service login"
    )


# --- lib.test.sh: current="the import service's compose definition" ----------------


def test_the_import_services_compose_definition():
    compose = (PROD / "compose.yml").read_text()
    template = (PROD / "templates" / "import-service.env.tpl").read_text()
    lines = compose.split("\n")
    assert "      IST1_PACK_SITE_SECRET: /run/import/site-secret" in lines, (
        "points the service at the rendered site secret"
    )
    assert "IST1_PACK_OPENBAO_" not in compose and "IST1_PACK_OPENBAO_" not in template, (
        "sets no OpenBao key source, since the service takes exactly one"
    )
    # grep -A3 -F 'source: /run/fil-one/secrets/import-service': each match and
    # the three lines after it.
    after = [
        "\n".join(lines[i : i + 4])
        for i, line in enumerate(lines)
        if "source: /run/fil-one/secrets/import-service" in line
    ]
    assert any("read_only: true" in block for block in after), (
        "mounts the secrets directory read-only"
    )
    assert "      PGSSLROOTCERT: /etc/import-service/rds-us-east-2-bundle.pem" in lines, (
        "points libpq at the RDS roots it mounts"
    )
    assert (
        "      - ./config/import-service/rds-us-east-2-bundle.pem"
        ":/etc/import-service/rds-us-east-2-bundle.pem:ro"
    ) in lines, "mounts the RDS roots read-only"
    # A real openssl, as the bash check ran it.
    runner = SubprocessRunner()
    bundle = str(PROD / "config" / "import-service" / "rds-us-east-2-bundle.pem")
    pkcs7 = runner.run("openssl", "crl2pkcs7", "-nocrl", "-certfile", bundle)
    printed = runner.run("openssl", "pkcs7", "-print_certs", "-noout", input=pkcs7.stdout)
    assert "Amazon RDS us-east-2" in printed.stdout, "commits the RDS roots it mounts"
