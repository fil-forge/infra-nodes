"""deploy-apps.py: the Piri rollout, the render and the refusals.

The cases of deploy-apps.test.sh first, one test each, with each check an
assert carrying its description. The bash test stubbed lib.sh out; here the
real lib runs against AppsRunner, a fake Docker that keeps one container per
service. Each case says which Piris are running, which run an image other than
the one pinned (the bash stub's "changed"), which never turn healthy and whose
gate never opens. A run on a fresh node first deploys everything once, so the
case starts from rendered files and recorded hashes, as a node that deployed
before does.

Then what the bash test left out: the rendered files and their modes, the
refusals, an unmounted Piri, a Piri gone from compose.yml, and the checks of
lib.test.sh that read deploy-apps.sh.
"""

from __future__ import annotations

import os
from dataclasses import dataclass

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import envfile, lib
from filone import node as node_mod
from filone.scripts import deploy_apps
from filone.system import Die, Host, Result

CHECKOUT = "/opt/fil-one"
NODE_DIR = f"{CHECKOUT}/nodes/testnode"
SECRETS = "/run/fil-one/secrets"
STATE = "/mnt/fil-one/control/state"
PIRIS = ("piri-0", "piri-1", "piri-2")

NODE_ENV = """FILONE_NODE=testnode
STAGE=test
REGION_LABEL=test-1
FILONE_TAKES_BACKUPS=false
PAYER_ADDRESS=0x1
PDP_VERIFIER_ADDRESS=0x2
FWSS_VIEW_ADDRESS=0x3
LOTUS_RPC_URL=wss://lotus.example/rpc/v1
OPERATOR_EMAIL=ops@example.com
INGOT_LOCAL_BLOB_MAX_BYTES=1000
"""

TEMPLATES = {
    f"{NODE_DIR}/apps/config/piri/piri-base-config.toml.tpl": (
        '[pdp]\nlotus = "${LOTUS_RPC_URL}"\npayer = "${PAYER_ADDRESS}"\n'
    ),
    f"{NODE_DIR}/apps/templates/apps.env.tpl": (
        "PIRI_POSTGRES_PASSWORD=${PIRI_POSTGRES_PASSWORD}\nCHAIN_RPC_TOKEN=${CHAIN_RPC_TOKEN}\n"
    ),
    f"{NODE_DIR}/apps/config/ingot/config.yaml.tpl": (
        "dsn: postgres://ingot:${INGOT_POSTGRES_PASSWORD}@postgres/ingot\n"
        "regionkey: ${FILONE_REGIONKEY_NAME} ${INGOT_REGIONKEY_TOKEN}\n"
    ),
    f"{NODE_DIR}/apps/templates/rag-engine.env.tpl": (
        "RAG_ENGINE_TOKEN=${RAG_ENGINE_TOKEN}\nANTHROPIC_API_KEY=${RAG_ANTHROPIC_API_KEY}\n"
    ),
}

# What OpenBao answers, by path and field. A secret's value names itself, so a
# test can look for it in every argv.
OWNER_WALLET_KEY = "00ff10"


def secret(path: str, field: str) -> str:
    if field == "owner_wallet_key":
        return OWNER_WALLET_KEY
    return f"secret-{path}-{field}"


@dataclass
class Container:
    image: str
    running: bool
    health: str = "healthy"


class AppsRunner(FakeRunner):
    """Docker with one container per compose service, OpenBao, Postgres and the child scripts.

    running: the services whose container runs; every service has a container.
    changed: the services whose container runs an image other than the pinned one.
    broken:  the services that never turn healthy once started.
    gate_fails: the Piris whose pdp-gate.py never opens.
    log: what the bash stubs appended to $STUB_STATE/calls: each compose up as
    "up <args>", each gate as "gate <service>", each child script by name.
    """

    def __init__(self, services: tuple[str, ...] = ("ingot", *PIRIS)) -> None:
        super().__init__()
        self.services = list(services)
        self.images = {s: f"registry.example/{s}:v1@sha256:{s}" for s in self.services}
        self.containers: dict[str, Container] = {
            s: Container(self.desired(s), True) for s in self.services
        }
        self.broken: set[str] = set()
        self.gate_fails: set[str] = set()
        self.missing_secrets: set[tuple[str, str]] = set()
        self.sealed = False
        self.child_status: dict[str, int] = {}
        self.log: list[str] = []

    def desired(self, service: str) -> str:
        return f"sha256:id-{service}-v1"

    def set_case(self, running=(), changed=(), broken=(), gate_fails=()) -> None:
        for service, container in self.containers.items():
            container.running = service in running
            container.image = (
                f"sha256:id-{service}-v0" if service in changed else self.desired(service)
            )
        self.broken = set(broken)
        self.gate_fails = set(gate_fails)

    # --- compose ---------------------------------------------------------------

    def definition(self) -> dict:
        services: dict[str, dict] = {}
        for s in self.services:
            service: dict = {"image": self.images[s]}
            if s.startswith("piri"):
                service["volumes"] = [
                    {"type": "bind", "source": f"/mnt/fil-one/data/{s}", "target": "/data/piri"}
                ]
            services[s] = service
        return {"name": "filone-apps", "services": services}

    def compose(self, args: tuple[str, ...]) -> Result | str | int | None:
        import json

        while args and args[0] in ("--project-directory", "-p", "--env-file"):
            args = args[2:]
        command, rest = args[0], args[1:]
        if command == "config":
            if "--services" in rest:
                return "".join(f"{s}\n" for s in self.services)
            return json.dumps(self.definition())
        if command == "ps":
            names = [a for a in rest if not a.startswith("-")] or list(self.containers)
            return "".join(f"id-{s}\n" for s in names if s in self.containers)
        if command == "up":
            self.log.append(" ".join(args))
            named = [a for a in rest if not a.startswith("-")]
            for service in named:
                container = self.containers.get(service)
                if container is None or "--force-recreate" in rest:
                    container = Container(self.desired(service), True)
                    self.containers[service] = container
                container.running = True
                container.health = "unhealthy" if service in self.broken else "healthy"
            if "--remove-orphans" in rest:
                for service in [s for s in self.containers if s not in self.services]:
                    del self.containers[service]
            return None
        return None

    # --- docker ----------------------------------------------------------------

    def container(self, name: str) -> Container | None:
        return self.containers.get(name.removeprefix("id-").removeprefix("filone-"))

    def cmd_docker(self, call: Call) -> Result | str | int | None:
        args = call.argv[1:]
        if args[0] == "compose":
            return self.compose(args[1:])
        if args[0] == "exec":
            return self.exec(call, args)
        if args[0] == "ps" and "-a" in args:
            return "filone-openbao\n" + "".join(f"filone-{s}\n" for s in self.containers)
        if args[0] == "ps":
            return "pg\n"
        if args[0] == "stop":
            self.log.append(f"stop {args[1]}")
            container = self.container(args[1])
            if container:
                container.running = False
            return None
        if args[0] == "image":
            if args[-2].startswith("{{if .RepoDigests"):
                return f"registry.example@{args[-1]}\n"
            service = args[-1].split("/", 1)[1].split(":", 1)[0]
            return f"{self.desired(service)}\n"
        if args[0] in ("inspect", "container"):
            return self.inspect(args)
        raise AssertionError(f"unexpected docker call: {call.line}")

    def inspect(self, args: tuple[str, ...]) -> Result | str:
        fmt = args[args.index("-f") + 1] if "-f" in args else args[args.index("--format") + 1]
        names = args[args.index(fmt) + 1 :]
        rows = []
        for name in names:
            container = self.container(name)
            if container is None:
                return Result(1, "", f"Error: No such container: {name}\n")
            if fmt == "{{.State.Running}}":
                rows.append("true" if container.running else "false")
            elif fmt == "{{.Image}}":
                rows.append(container.image)
            elif fmt.startswith("{{.State.Status}} "):
                status = "running" if container.running else "exited"
                rows.append(f"{status} {container.health}")
            else:
                assert fmt == lib._INSPECT_HEALTH, fmt
                service = name.removeprefix("id-")
                if container.running:
                    rows.append(f"/filone-{service}|running|{container.health}|0|0|")
                else:
                    rows.append(f"/filone-{service}|exited|none|0|1|")
        return "".join(f"{row}\n" for row in rows)

    def exec(self, call: Call, args: tuple[str, ...]) -> Result | str | int | None:
        if "bao" in args:
            command = args[args.index("bao") + 1 :]
            if command[0] == "status":
                return 2 if self.sealed else 0
            assert command[:2] == ("kv", "get"), call.line
            field = command[-2].removeprefix("-field=")
            path = command[-1]
            if (path, field) in self.missing_secrets:
                return 2
            return f"{secret(path, field)}\n"
        assert "psql" in args, call.line
        return None

    # --- the rest --------------------------------------------------------------

    def cmd_git(self, call: Call) -> str:
        return "0123abcd\n"

    def cmd_systemctl(self, call: Call) -> int:
        return 1

    def cmd_pdp_gate_py(self, call: Call) -> int:
        self.log.append("gate " + " ".join(call.argv[1:]))
        return 1 if call.argv[1] in self.gate_fails else 0

    def cmd_deploy_rag_py(self, call: Call) -> int:
        self.log.append("deploy-rag.py")
        return self.child_status.get("deploy-rag.py", 0)

    def cmd_deploy_import_py(self, call: Call) -> int:
        self.log.append("deploy-import.py")
        return self.child_status.get("deploy-import.py", 0)


class LoggingFiles(MountedFiles):
    """MountedFiles that note every file written, for the bash stubs' record and stamp lines."""

    def __init__(self, root: str, unmounted: set[str] | None = None) -> None:
        super().__init__(root, unmounted)
        self.written: list[str] = []

    def write(self, path: str, data: str | bytes, mode: int = 0o644) -> None:
        super().write(path, data, mode)
        self.written.append(path)


@dataclass
class Run:
    h: Host
    runner: AppsRunner
    files: LoggingFiles
    status: int = 0
    error: str | None = None
    output: str = ""

    def called(self, pattern: str) -> bool:
        """grep -qxE <pattern> calls: a whole line of the log."""
        import re

        lines = self.runner.log + [
            f"record {os.path.basename(p).removesuffix('.sha256')}"
            for p in self.files.written
            if p.endswith(".sha256")
        ]
        lines += [f"stamp {os.path.basename(p)}" for p in self.files.written if "/deploys/" in p]
        return any(re.fullmatch(pattern, line) for line in lines)

    def said(self, text: str) -> bool:
        return text in self.output


def new_node(root: str, runner: AppsRunner, node_env: str = NODE_ENV, unmounted=None):
    files = LoggingFiles(root, unmounted)
    write_node(files, node_env=node_env, checkout=CHECKOUT)
    for path, text in TEMPLATES.items():
        files.make_dirs(os.path.dirname(path))
        files.write(path, text)
    files.write("/etc/fil-one/bao-token", "host-token\n", 0o400)
    for service in runner.services:
        if service.startswith("piri"):
            files.make_dirs(f"/mnt/fil-one/data/{service}")
    h, output = make_host(root, runner=runner, files=files)
    return h, output, files


def run_main(h: Host, output, main=deploy_apps.main) -> tuple[int, str | None, str]:
    output.seek(0)
    output.truncate()
    try:
        status, error = main(h, []), None
    except Die as e:
        status, error = e.status, e.message
    text = output.getvalue() + (f"ERROR: {error}\n" if error else "")
    return status, error, text


def deploy(root, running=(), changed=(), broken=(), gate_fails=(), runner=None) -> Run:
    """deploy <running> <changed> <broken> <gate fails>, after a first deploy that succeeded."""
    runner = runner or AppsRunner()
    h, output, files = new_node(root, runner)
    status, error, _ = run_main(h, output)
    assert (status, error) == (0, None), "the first deploy succeeds"
    runner.set_case(running, changed, broken, gate_fails)
    runner.log.clear()
    runner.calls.clear()
    files.written.clear()
    h.env.pop(node_mod.DEPLOY_LOCK_HELD, None)
    h.locks.release_all()
    status, error, text = run_main(h, output)
    return Run(h, runner, files, status, error, text)


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


# --- deploy-apps.test.sh: a Piri that never comes up healthy -----------------------


def test_nothing_changed_everything_stopped_piri_0_broken(root):
    r = deploy(root, broken=["piri-0"])
    assert r.called("up -d --no-recreate --no-deps piri-0"), "tries piri-0"
    assert r.called("up -d --no-recreate --no-deps piri-1"), "starts piri-1"
    assert r.called("up -d --no-recreate --no-deps piri-2"), "starts piri-2"
    assert r.called("up -d --no-recreate ingot"), "starts Ingot"
    assert r.status != 0, "fails"
    assert r.said("deployed every app but piri-0, which did not come up healthy"), (
        "names piri-0 in the failure"
    )
    assert r.called("record apps-piri-1") and r.called("record apps-piri-2"), (
        "records the Piris that came up"
    )
    assert not r.called("record apps-piri-0"), "does not record piri-0"
    assert not r.called("stamp apps"), "does not stamp a success"


def test_nothing_changed_everything_stopped_ingot_broken(root):
    r = deploy(root, broken=["ingot"])
    assert r.called("up .* piri-0") and r.called("up .* piri-1") and r.called("up .* piri-2"), (
        "starts every Piri"
    )
    assert r.status != 0, "fails"
    assert not r.called("stamp apps"), "does not stamp a success"


# --- deploy-apps.test.sh: a rollout ------------------------------------------------


def test_every_piri_changed_piri_0_broken_piri_1_running_piri_2_stopped(root):
    r = deploy(root, running=["piri-1"], changed=PIRIS, broken=["piri-0"])
    assert r.called("up -d --force-recreate --no-deps piri-0"), "recreates piri-0"
    assert not r.called("up .*piri-1"), "leaves the running piri-1 alone"
    assert r.said(
        "piri-1: something changed; left running as it is because the rollout halted at piri-0"
    ), "says why piri-1 was left"
    assert r.called("up -d --force-recreate --no-deps piri-2"), "recreates the stopped piri-2"
    assert r.called("up -d --no-recreate ingot"), "starts Ingot"
    assert r.said("deployed every app but piri-0 piri-1,"), "fails naming piri-0 and piri-1"
    assert r.called("record apps-piri-2") and not r.called("record apps-piri-[01]"), (
        "records only piri-2"
    )


def test_piri_0_changed_its_gate_never_opens(root):
    r = deploy(root, running=PIRIS, changed=["piri-0"], gate_fails=["piri-0"])
    assert not r.called("up .*piri-0"), "does not recreate piri-0"
    assert r.called("up -d --no-recreate --no-deps piri-1"), "starts piri-1"
    assert r.called("up -d --no-recreate ingot"), "starts Ingot"
    assert r.said("deployed every app but piri-0,"), "fails naming piri-0"


def test_every_piri_changed_piri_0s_gate_never_opens_piri_1_running_piri_2_stopped(root):
    r = deploy(root, running=["piri-0", "piri-1"], changed=PIRIS, gate_fails=["piri-0"])
    assert not r.called("gate piri-1"), "does not wait on piri-1's gate"
    assert not r.called("up .*piri-1"), "leaves the running piri-1 alone"
    assert r.called("up -d --force-recreate --no-deps piri-2"), "recreates the stopped piri-2"
    assert r.called("up -d --no-recreate ingot"), "starts Ingot"


def test_every_piri_changed_all_healthy(root):
    r = deploy(root, running=PIRIS, changed=PIRIS)
    for service in PIRIS:
        assert r.called(f"gate {service}") and r.called(
            f"up -d --force-recreate --no-deps {service}"
        ), f"gates and recreates {service}"
    assert r.status == 0, "succeeds"
    assert r.called("stamp apps"), "stamps a success"


# --- What a run renders, records and prints ----------------------------------------


def test_nothing_changed_renders_the_same_and_restarts_nothing(root):
    r = deploy(root, running=("ingot", *PIRIS))
    assert (r.status, r.error) == (0, None), "succeeds"
    assert r.output == (
        "=== deploy apps (testnode) ===\n"
        "[1/5] Rendering configuration and keys\n"
        "[2/5] Pulling images\n"
        "[3/5] Piri\n"
        + "".join(
            f"  {s}: nothing changed\n"
            "==> waiting for health (timeout 420s)\n"
            "  all services healthy\n"
            for s in PIRIS
        )
        + "[4/5] Ingot\n"
        "  nothing changed\n"
        "[5/5] Health\n"
        "==> waiting for health (timeout 420s)\n"
        "  all services healthy\n"
        "=== apps deploy complete ===\n"
    ), "prints the bash script's lines"
    assert not r.called("gate .*"), "never touches the gate"
    assert not r.called("up .*--force-recreate.*"), "recreates nothing"
    assert not [p for p in r.files.written if p.startswith(SECRETS)], "rewrites no secret"
    assert r.called("deploy-rag.py") and r.called("deploy-import.py"), (
        "hands over to deploy-rag.py and deploy-import.py"
    )
    assert r.runner.log[-2:] == ["deploy-rag.py", "deploy-import.py"], "last, in that order"


def test_first_deploy_renders_every_file(root):
    runner = AppsRunner()
    h, output, files = new_node(root, runner)
    status, error, _ = run_main(h, output)
    assert (status, error) == (0, None), "succeeds"
    expected = {
        "piri-0.pem": "secret-piri-0-identity_pem\n",
        "piri-0-owner-wallet.hex": lib.piri_wallet_hex(OWNER_WALLET_KEY),
        "piri-base-config.toml": '[pdp]\nlotus = "wss://lotus.example/rpc/v1"\npayer = "0x1"\n',
        "apps.env": (
            "PIRI_POSTGRES_PASSWORD=secret-postgres-piri_password\n"
            "CHAIN_RPC_TOKEN=secret-external-chain_rpc_token\n"
        ),
        "ingot.pem": "secret-ingot-identity_pem\n",
        "ingot-config.yaml": (
            "dsn: postgres://ingot:secret-postgres-ingot_password@postgres/ingot\n"
            "regionkey: region-test-1 secret-ingot-regionkey_token\n"
        ),
        "hilt-ingot-proof.txt": "secret-ingot-hilt_proof\n",
    }
    for name, content in expected.items():
        assert files.read_text(f"{SECRETS}/{name}") == content, f"renders {name}"
        assert files.mode(f"{SECRETS}/{name}") == 0o400, f"writes {name} at 0400"
    assert files.read_text(f"{SECRETS}/piri-0-owner-wallet.hex") == (
        "7b2254797065223a2264656c656761746564222c22507269766174654b6579223a2241503851227d"
    ), "wraps the wallet key as bash's piri_wallet_hex did"
    n = node_mod.Node.load(h)
    for service in ("ingot", *PIRIS):
        assert files.read_text(f"{STATE}/apps-{service}.sha256") == (
            lib.compose_config_hash(n, lib.compose_apps, service) + "\n"
        ), f"records {service}'s hash"
    assert files.is_file(node_mod.APPS_DEPLOYED_MARKER), "leaves the apps-deployed marker"
    assert files.read_text(f"{STATE}/revisions/apps") == "0123abcd\n", "stamps the revision"
    assert "POSTGRES_ADMIN_PASSWORD" not in h.env, "unsets the admin password"
    psql = [c for c in runner.calls if "psql" in c.argv]
    assert [c.argv[c.argv.index("psql") - 1] for c in psql] == ["pg"] * 4, (
        "ensures every app's database"
    )
    assert all(c.env["PGPASSWORD"] == "secret-postgres-admin_password" for c in psql), (
        "hands psql the admin password in its environment"
    )
    for call in runner.calls:
        assert not any("secret-" in arg or OWNER_WALLET_KEY in arg for arg in call.argv), (
            f"no secret in an argv: {call.line}"
        )
    assert not any(name.startswith(".") for name in os.listdir(f"{root}{SECRETS}")), (
        "leaves no temporary file"
    )


def test_a_rotated_secret_recreates_every_piri_behind_its_gate(root):
    runner = AppsRunner()
    h, output, files = new_node(root, runner)
    assert run_main(h, output)[:2] == (0, None), "the first deploy succeeds"
    runner.log.clear()
    h.env.pop(node_mod.DEPLOY_LOCK_HELD, None)
    h.locks.release_all()
    files.write(f"{SECRETS}/apps.env", "stale\n", 0o400)
    status, _, _ = run_main(h, output)
    assert status == 0, "succeeds"
    assert [line for line in runner.log if line.startswith(("gate", "up"))][:6] == [
        "gate piri-0",
        "up -d --force-recreate --no-deps piri-0",
        "gate piri-1",
        "up -d --force-recreate --no-deps piri-1",
        "gate piri-2",
        "up -d --force-recreate --no-deps piri-2",
    ], "gates and recreates each Piri in turn"
    assert runner.ran_matching("compose .* up -d --no-recreate ingot$"), "leaves Ingot running"


# --- Refusals ------------------------------------------------------------------------


def refused(root, runner=None, node_env=NODE_ENV) -> tuple[int, str | None, AppsRunner]:
    runner = runner or AppsRunner()
    h, output, _ = new_node(root, runner, node_env=node_env)
    status, error, _ = run_main(h, output)
    return status, error, runner


def test_refuses_a_sealed_openbao(root):
    runner = AppsRunner()
    runner.sealed = True
    status, error, _ = refused(root, runner)
    assert (status, error) == (1, "OpenBao is sealed; run deploy-platform.py first")


def test_refuses_the_placeholder_payer_address(root):
    env = NODE_ENV.replace("PAYER_ADDRESS=0x1", f"PAYER_ADDRESS={deploy_apps.ZERO_ADDRESS}")
    _, error, _ = refused(root, node_env=env)
    assert error == (
        "PAYER_ADDRESS in nodes/testnode/node.env is still the placeholder.\n"
        "       Read the real address from central's test stage (docs/RUNBOOK.md says how)"
        " and commit it."
    )


@pytest.mark.parametrize(("name", "placeholder"), deploy_apps.REQUIRED_CONFIGURED)
def test_refuses_a_value_left_at_its_placeholder(root, name, placeholder):
    # lib.test.sh: "a value left at its placeholder", <name> <placeholder>: refuse.
    env = "".join(
        f"{name}={placeholder}\n" if line.startswith(f"{name}=") else f"{line}\n"
        for line in NODE_ENV.splitlines()
    )
    _, error, runner = refused(root, node_env=env)
    assert error == (
        f"{name} is still the placeholder {placeholder}; set it in {NODE_DIR}/node.env"
    ), f"{name} {placeholder}: refuse"
    assert not runner.log, "before it touches a container"


@pytest.mark.parametrize("node_dir", ["staging/eu-central-3", "prod/us-east-2"])
def test_committed_nodes_pass_every_placeholder_check(node_dir):
    # lib.test.sh: check_placeholders <node> pass, for deploy-apps's lines.
    path = os.path.join(os.path.dirname(__file__), "../../../nodes", node_dir, "node.env")
    with open(path) as handle:
        values = envfile.parse(handle.read(), path)
    for name, placeholder in deploy_apps.REQUIRED_CONFIGURED:
        assert values.get(name, "") != placeholder, f"{name} {placeholder}: pass"


def test_checks_the_apps_inputs(root):
    # lib.test.sh, deploy-apps.sh: "checks the apps' inputs".
    env = NODE_ENV.replace("INGOT_LOCAL_BLOB_MAX_BYTES=1000", "INGOT_LOCAL_BLOB_MAX_BYTES=0")
    _, error, _ = refused(root, node_env=env)
    assert error is not None and error.startswith(
        f"INGOT_LOCAL_BLOB_MAX_BYTES in {NODE_DIR}/node.env is '0'"
    ), "checks the apps' inputs"


def test_refuses_a_deploy_without_the_apps_secrets(root):
    # lib.test.sh, deploy-apps.sh: "refuses a deploy without the apps' secrets".
    runner = AppsRunner()
    runner.missing_secrets.add(("external", "chain_rpc_token"))
    _, error, runner = refused(root, runner)
    assert error == (
        "OpenBao has no filone/external#chain_rpc_token. Run provision-apps.py,\n"
        "       which asks for it."
    ), "refuses a deploy without the apps' secrets"
    assert not runner.log, "before it touches a container"


def test_refuses_without_the_hilt_proof(root):
    runner = AppsRunner()
    runner.missing_secrets.add(("ingot", "hilt_proof"))
    _, error, runner = refused(root, runner)
    assert error == (
        "OpenBao has no hilt-to-ingot delegation. Run store-hilt-proof.py with the\n"
        "       delegation central returned; without it every S3 request Ingot makes to\n"
        "       hilt is refused."
    )
    assert not runner.log, "before it starts anything"


def test_refuses_an_image_not_pinned_by_digest(root):
    runner = AppsRunner()
    runner.images["piri-1"] = "registry.example/piri:latest"
    runner.images["ingot"] = ""
    _, error, runner = refused(root, runner)
    assert error == (
        "these images are not pinned by digest:\n"
        "       ingot: (no image)\n"
        "       piri-1: registry.example/piri:latest\n"
        "       Pin each one as name:tag@sha256:<digest> in nodes/testnode/apps/versions.env."
    )
    assert not runner.ran_matching(" pull "), "pulls nothing"


def test_a_missing_secret_stops_before_it_writes(root):
    runner = AppsRunner()
    runner.missing_secrets.add(("piri-1", "owner_wallet_key"))
    _, error, _ = refused(root, runner)
    assert error == "OpenBao has no filone/piri-1#owner_wallet_key"
    assert not os.path.exists(f"{root}{SECRETS}/piri-1-owner-wallet.hex"), "writes no empty key"


# --- Piris left out ----------------------------------------------------------------


def test_an_unmounted_piri_is_left_stopped(root):
    runner = AppsRunner()
    h, output, files = new_node(root, runner, unmounted={"/mnt/fil-one/data/piri-1"})
    status, error, text = run_main(h, output)
    assert status == 1, "fails"
    assert "WARNING: piri-1's volume is not mounted; leaving it stopped\n" in text, "says so"
    assert not runner.ran_matching(r"\bpiri-1\b.*(up|pull)|(up|pull).*\bpiri-1\b"), (
        "neither pulls nor starts it"
    )
    assert not files.exists(f"{SECRETS}/piri-1.pem"), "renders nothing for it"
    assert error == (
        "deployed every app but piri-1, whose volume is not mounted.\n"
        "       Mount it and the next reconcile pass starts it."
    ), "names it"
    assert not files.exists(f"{STATE}/apps-piri-1.sha256"), "does not record it"
    assert not files.exists(node_mod.APPS_DEPLOYED_MARKER), "leaves no marker"
    assert runner.log[-2:] == ["deploy-rag.py", "deploy-import.py"], "still hands over"


def test_a_piri_gone_from_compose_is_stopped_behind_its_gate(root):
    runner = AppsRunner()
    runner.containers["piri-3"] = Container("sha256:old", True)
    h, output, _ = new_node(root, runner)
    status, _, text = run_main(h, output)
    assert status == 0, "succeeds"
    assert "  piri-3: gone from compose.yml; waiting for a safe window to stop it\n" in text
    assert runner.log[:2] == ["gate piri-3", "stop filone-piri-3"], (
        "gates and stops it before any other Piri"
    )


def test_a_gone_piri_whose_gate_never_opens_ends_the_deploy(root):
    runner = AppsRunner()
    runner.containers["piri-3"] = Container("sha256:old", True)
    runner.gate_fails = {"piri-3"}
    h, output, _ = new_node(root, runner)
    status, error, _ = run_main(h, output)
    assert (status, error) == (1, None), "exits with the gate's status and message"
    assert runner.log == ["gate piri-3"], "stops nothing and starts nothing"


# --- lib.test.sh -----------------------------------------------------------------------


def test_hands_the_import_service_to_deploy_import_outside_its_own_success(root):
    runner = AppsRunner()
    runner.child_status = {"deploy-rag.py": 1, "deploy-import.py": 1}
    h, output, _ = new_node(root, runner)
    status, error, _ = run_main(h, output)
    assert runner.ran(f"{CHECKOUT}/scripts/host/deploy-import.py"), (
        "hands the import service to deploy-import.py"
    )
    assert (status, error) == (0, None), "outside its own success"


def test_the_apps_deploys_services(root):
    runner = AppsRunner(
        ("import-lb", "import-pgbouncer", "import-service", "ingot", "piri-0", "rag-embed")
    )
    runner.services.append("rag-engine")
    runner.images["rag-engine"] = "registry.example/rag-engine:v1@sha256:e"
    h, output, _ = new_node(root, runner)
    assert run_main(h, output)[:2] == (0, None), "succeeds"
    up = next(line for line in runner.log if "--remove-orphans" in line)
    core = up.split()[5:]
    assert "import-service" not in core, "leave the import service out"
    assert "import-lb" not in core, "leave its load balancer out"
    assert "import-pgbouncer" not in core, "leave its PgBouncer out"
    assert "ingot" in core, "keep Ingot"
    assert "piri-0" in core, "keep the Piri"
    assert "rag-embed" not in core and "rag-engine" not in core, "leave Bucket Intelligence out"
