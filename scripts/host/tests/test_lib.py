"""filone.lib and filone.node: the cases of lib.test.sh no other test file ports.

lib.test.sh's other sections live with the code they read: test_openbao.py (the
raft directory moves and a drill's rollback), test_import_service.py (the import
service's helpers), test_reset_apps.py (reset-apps and is_app_data_dir),
test_deploy_platform.py, test_deploy_apps.py, test_deploy_import.py and
test_provision_scripts.py (the checks that read those scripts, and the node.env
placeholders). This file has the rest: the containers that should be running,
the node.env values the apps need, the state directory's mount, piri_did, and
staging's move to PostgreSQL 18.

Each bash case is a test named for it, and each check an assert whose message
is the check's description. Where lib.test.sh grepped a script for a line, the
test reads the Python module that replaced it for the line that replaced it, as
test_provision_scripts.py does.
"""

from __future__ import annotations

import itertools
import re
import shutil
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import lib, node, openbao
from filone.node import Node
from filone.system import Die, Result

HOST = Path(__file__).resolve().parents[1]
NODES = HOST.parents[1] / "nodes"
SOURCES = HOST / "filone"


class LibRunner(FakeRunner):
    """docker as lib.test.sh's stub answered it.

    compose: compose_json, or a failure when it is None, as `cat` of a missing
    file failed. ps: ps. inspect of filone-platform-postgres-1: the bind
    sources in postgres_mounts, no such container while that is None, and no
    answer while docker_down is set.
    """

    def __init__(self) -> None:
        super().__init__()
        self.compose_json: str | None = None
        self.ps = ""
        self.postgres_mounts: str | None = None
        self.docker_down = False

    def cmd_docker(self, call: Call) -> Result:
        args = call.argv[1:]
        if args[0] == "inspect" and args[-1] == "filone-platform-postgres-1":
            if self.docker_down:
                return Result(
                    1, "", "Cannot connect to the Docker daemon at unix:///var/run/docker.sock\n"
                )
            if self.postgres_mounts is None:
                return Result(1, "", "Error: No such container: filone-platform-postgres-1\n")
            return Result(0, self.postgres_mounts if args[1] == "-f" else "")
        if args[0] == "compose":
            if self.compose_json is None:
                return Result(1, "", "cat: compose.json: No such file or directory\n")
            return Result(0, self.compose_json)
        if args[0] == "ps":
            return Result(0, self.ps)
        return Result(2)


def new_node(
    tmp_path: Path,
    name: str = "testnode",
    node_env: str | None = None,
    runner: FakeRunner | None = None,
    conf_extra: str = "",
) -> tuple[Node, MountedFiles]:
    files = MountedFiles(str(tmp_path))
    if node_env is None:
        node_env = f"FILONE_NODE={name}\nREGION_LABEL=test-1\n"
    write_node(files, node=name, node_env=node_env, conf_extra=conf_extra)
    h, _ = make_host(str(tmp_path), runner=runner, files=files)
    return Node.load(h), files


def committed_node(tmp_path: Path, name: str) -> Node:
    """A node loaded with its committed node.env."""
    files = MountedFiles(str(tmp_path))
    write_node(files, node=name, node_env=(NODES / name / "node.env").read_text())
    files.make_dirs("/mnt/data/fil-one/control/state")
    files.mount_roots.add("/mnt/data/fil-one/control/state")
    h, _ = make_host(str(tmp_path), files=files)
    return Node.load(h)


# --- containers that should be running --------------------------------------------

# A project with two long-running services and a one-shot, as the platform
# project's postgres and postgres-init are.
COMPOSE_JSON = """{"services": {
  "caddy": {"restart": "unless-stopped"},
  "postgres": {"restart": "unless-stopped"},
  "postgres-init": {"restart": "no"},
  "unset-restart": {}
}}
"""


def stopped_node(tmp_path: Path, containers: str = "") -> tuple[Node, LibRunner]:
    runner = LibRunner()
    runner.compose_json = COMPOSE_JSON
    runner.ps = "".join(f"{line}\n" for line in containers.split(",") if line)
    n, _ = new_node(tmp_path, runner=runner)
    return n, runner


# description | the containers Docker lists | the services passed | what it prints
@pytest.mark.parametrize(
    ("description", "containers", "services", "expected"),
    [
        ("all running", "caddy running,postgres running,postgres-init exited", "", ""),
        (
            "one stopped by hand",
            "caddy exited,postgres running,postgres-init exited",
            "",
            "caddy exited",
        ),
        ("one removed", "postgres running", "", "caddy missing"),
        ("no container at all", "", "", "caddy missing,postgres missing"),
        ("one restarting", "caddy restarting,postgres running", "", ""),
        ("one created and never started", "caddy created,postgres running", "", "caddy created"),
        (
            "a stopped copy next to a running one",
            "caddy exited,caddy running,postgres running",
            "",
            "",
        ),
        (
            "only the services asked about",
            "caddy exited,postgres exited",
            "postgres",
            "postgres exited",
        ),
    ],
)
def test_stopped_services(tmp_path, description, containers, services, expected):
    n, _ = stopped_node(tmp_path, containers)
    output = ",".join(lib.stopped_services(n, "platform", *services.split()))
    assert output == expected, f"stopped_services, {description}: prints '{expected}'"


def test_stopped_services_a_service_the_project_does_not_define(tmp_path):
    n, _ = stopped_node(tmp_path)
    with pytest.raises(Die):
        lib.stopped_services(n, "platform", "ingot")


def test_stopped_services_the_containers_it_lists(tmp_path):
    n, runner = stopped_node(tmp_path)
    lib.stopped_services(n, "apps")
    assert runner.ran_matching(
        r"^docker ps -a --filter label=com\.docker\.compose\.project=filone-apps "
    ), "are the project's, by its compose label"
    assert runner.ran_matching(r" --filter label=com\.docker\.compose\.oneoff=False "), (
        "leave out one-off containers"
    )


def test_reconcile_checks_the_containers():
    # lib.test.sh, current="reconcile.sh": the lines of reconcile.sh it grepped
    # for, as reconcile.py has them.
    source = (SOURCES / "scripts/reconcile.py").read_text()
    lines = source.split("\n")
    assert '        stopped = lib.stopped_services(n, "platform")' in lines, (
        "checks the platform's containers"
    )
    assert '        stopped = lib.stopped_services(n, "apps", *core_services)' in lines, (
        "checks the Piris' and Ingot's containers"
    )
    assert "    if lib.container_running(h, BAO_CONTAINER):" in lines, (
        "leaves token renewal to the platform deploy while OpenBao is down"
    )
    assert '        if not _run_script(n, "deploy-platform.py").ok:' in lines, (
        "deploys the apps after a failed platform deploy"
    )


# --- node.env values the apps need ------------------------------------------------


def set_inputs(n: Node, budget: str, endpoint: str | None, path: str = "") -> None:
    """An endpoint of None leaves both object storage settings unset."""
    env = n.h.env
    env["INGOT_LOCAL_BLOB_MAX_BYTES"] = budget
    if endpoint is None:
        env.pop("PIRI_S3_ENDPOINT", None)
        env.pop("PIRI_S3_PATH", None)
    else:
        env["PIRI_S3_ENDPOINT"] = endpoint
        env["PIRI_S3_PATH"] = path


# description | budget | endpoint | path | the name the refusal gives, or None
@pytest.mark.parametrize(
    ("description", "budget", "endpoint", "path", "refused"),
    [
        ("budget 0", "0", None, "", "INGOT_LOCAL_BLOB_MAX_BYTES"),
        ("budget empty", "", None, "", "INGOT_LOCAL_BLOB_MAX_BYTES"),
        ("budget with a unit", "5GiB", None, "", "INGOT_LOCAL_BLOB_MAX_BYTES"),
        ("budget negative", "-1", None, "", "INGOT_LOCAL_BLOB_MAX_BYTES"),
        ("budget set, no object storage", "1000", None, "", None),
        ("endpoint empty", "1000", "", "bucket/piri-0/", "PIRI_S3_ENDPOINT"),
        ("path empty", "1000", "https://objects.example", "", "PIRI_S3_PATH"),
        ("object storage configured", "1000", "https://objects.example", "bucket/piri-0/", None),
    ],
)
def test_require_apps_inputs(tmp_path, description, budget, endpoint, path, refused):
    n, _ = new_node(tmp_path)
    set_inputs(n, budget, endpoint, path)
    if refused is None:
        node.require_apps_inputs(n)
        return
    with pytest.raises(Die) as error:
        node.require_apps_inputs(n)
    assert refused in error.value.message, (
        f"require_apps_inputs, {description}: refuses, naming {refused}"
    )


def test_node_env_without_object_storage(tmp_path):
    n, _ = new_node(tmp_path)
    set_inputs(n, "1000", None)
    assert not node.piri_uses_s3(n), "is not a node whose Piris use it"


def test_object_storage_settings_present_but_empty(tmp_path):
    n, _ = new_node(tmp_path)
    set_inputs(n, "1000", "", "")
    assert node.piri_uses_s3(n), "is a node whose Piris use it"


# description | object storage | the external fields OpenBao holds | the field refused
@pytest.mark.parametrize(
    ("description", "object_storage", "stored", "refused"),
    [
        ("no object storage, nothing stored", False, "", "chain_rpc_token"),
        ("no object storage, chain.love token stored", False, "chain_rpc_token", None),
        (
            "object storage, access key id missing",
            True,
            "chain_rpc_token piri_s3_secret_access_key",
            "piri_s3_access_key_id",
        ),
        (
            "object storage, secret key missing",
            True,
            "chain_rpc_token piri_s3_access_key_id",
            "piri_s3_secret_access_key",
        ),
        (
            "object storage, chain.love token missing",
            True,
            "piri_s3_access_key_id piri_s3_secret_access_key",
            "chain_rpc_token",
        ),
        (
            "object storage, all three stored",
            True,
            "chain_rpc_token piri_s3_access_key_id piri_s3_secret_access_key",
            None,
        ),
    ],
)
def test_require_apps_secrets(tmp_path, monkeypatch, description, object_storage, stored, refused):
    n, _ = new_node(tmp_path)
    if object_storage:
        set_inputs(n, "1000", "https://objects.example", "bucket/piri-0/")
    else:
        set_inputs(n, "1000", None)
    held = {("external", field) for field in stored.split()}
    # As lib.test.sh redefined bao_has.
    monkeypatch.setattr(openbao, "bao_has", lambda _n, path, field: (path, field) in held)
    if refused is None:
        lib.require_apps_secrets(n)
        return
    with pytest.raises(Die) as error:
        lib.require_apps_secrets(n)
    assert f"external#{refused}" in error.value.message, (
        f"require_apps_secrets, {description}: refuses, naming {refused}"
    )


@pytest.mark.parametrize("name", ["staging/eu-central-3", "prod/us-east-2"])
def test_committed_node_passes_require_apps_inputs(tmp_path, name):
    n = committed_node(tmp_path, name)
    try:
        node.require_apps_inputs(n)
        passed = True
    except Die:
        passed = False
    assert passed, f"{name}: passes require_apps_inputs"


def test_prod_us_east_2_uses_object_storage(tmp_path):
    n = committed_node(tmp_path, "prod/us-east-2")
    assert node.piri_uses_s3(n), "is a node whose Piris use object storage"
    template = (NODES / "prod/us-east-2/apps/config/piri/piri-base-config.toml.tpl").read_text()
    for name in (
        "PIRI_S3_ENDPOINT",
        "PIRI_S3_PATH",
        "PIRI_S3_ACCESS_KEY_ID",
        "PIRI_S3_SECRET_ACCESS_KEY",
    ):
        assert f"${{{name}}}" in template, f"its Piri base config renders {name}"


# --- the state directory's mount --------------------------------------------------


# description | FILONE_STATE_DIR_IS_MOUNT, or None for unset | the state
# directory | what the refusal says, or None for a pass
@pytest.mark.parametrize(
    ("description", "setting", "state_dir", "refused"),
    [
        ("required, state directory a mount point", "true", "mount", None),
        (
            "required, state directory on the control directory's filesystem",
            "true",
            "plain",
            "is not a mount point",
        ),
        ("required, state directory missing", "true", "absent", "is not a mount point"),
        (
            "not required, state directory on the control directory's filesystem",
            "false",
            "plain",
            None,
        ),
        ("left out, state directory missing", None, "absent", None),
        ("empty", "", "absent", "must be true or false"),
        ("not true or false", "yes", "mount", "must be true or false"),
    ],
)
def test_require_state_mount(tmp_path, description, setting, state_dir, refused):
    n, files = new_node(tmp_path)
    if setting is None:
        n.h.env.pop("FILONE_STATE_DIR_IS_MOUNT", None)
    else:
        n.h.env["FILONE_STATE_DIR_IS_MOUNT"] = setting
    if state_dir == "mount":
        files.mount_roots.add(n.state_dir)
    elif state_dir == "absent":
        shutil.rmtree(files.path(n.state_dir))
    if refused is None:
        node.require_state_mount(n)
        return
    with pytest.raises(Die) as error:
        node.require_state_mount(n)
    assert refused in error.value.message, (
        f"require_state_mount, {description}: refuses, saying '{refused}'"
    )


def test_filone_init_checks_the_state_mount_before_it_creates_the_directory(tmp_path):
    files = MountedFiles(str(tmp_path))
    write_node(
        files, node_env="FILONE_NODE=testnode\nREGION_LABEL=r\nFILONE_STATE_DIR_IS_MOUNT=true\n"
    )
    h, _ = make_host(str(tmp_path), files=files)
    with pytest.raises(Die, match="is not a mount point"):
        Node.load(h)
    assert not files.exists("/mnt/fil-one/control/state"), (
        "checks the state directory's mount before it creates the directory"
    )


def test_filone_init_exports_filone_machine(tmp_path):
    # Compose interpolates FILONE_MACHINE into Alloy's environment, and compose
    # sees only exported variables and its env files, not node.conf.
    n, _ = new_node(tmp_path, conf_extra="FILONE_MACHINE=a\n")
    assert n.h.env.get("FILONE_MACHINE") == "a", "exports FILONE_MACHINE after it reads node.conf"


# --- piri_did ---------------------------------------------------------------------


def piri_did_of(tmp_path: Path, suffix: str, url: str, service: str) -> str | None:
    """The DID of a service, or None when piri_did refuses."""
    n, _ = new_node(tmp_path)
    n.h.env["PIRI_HOSTNAME_SUFFIX"] = suffix
    n.h.env["PIRI_PUBLIC_URL"] = url
    try:
        return lib.piri_did(n, service)
    except Die:
        return None


@pytest.mark.parametrize(
    ("description", "suffix", "url", "service", "did"),
    [
        (
            "a Piri named by the hostname suffix",
            "eu-central-3.staging.example.com",
            "",
            "piri-1",
            "did:web:piri-1.eu-central-3.staging.example.com",
        ),
        (
            "a single Piri with its own public URL",
            "",
            "https://piri.example.com",
            "piri",
            "did:web:piri.example.com",
        ),
        (
            "a trailing slash is not part of the DID",
            "",
            "https://piri.example.com/",
            "piri",
            "did:web:piri.example.com",
        ),
        (
            "the host is lower case",
            "",
            "https://Piri.Example.com",
            "piri",
            "did:web:piri.example.com",
        ),
        (
            "a port is percent-encoded",
            "",
            "https://piri.example.com:8443",
            "piri",
            "did:web:piri.example.com%3A8443",
        ),
        (
            "the default port is left out",
            "",
            "https://piri.example.com:443",
            "piri",
            "did:web:piri.example.com",
        ),
    ],
)
def test_piri_did(tmp_path, description, suffix, url, service, did):
    assert piri_did_of(tmp_path, suffix, url, service) == did, description


@pytest.mark.parametrize(
    "url",
    [
        "http://piri.example.com",
        "https://piri.example.com/piri",
        "https://piri.example.com?x=1",
        "https://user@piri.example.com",
        "https://",
    ],
)
def test_piri_did_refuses(tmp_path, url):
    assert piri_did_of(tmp_path, "", url, "piri") is None, f"{url}: refuse"


# --- staging's move to PostgreSQL 18 ----------------------------------------------


def test_staging_compose_binds_postgres_from_the_watched_directory():
    lines = (NODES / "staging/eu-central-3/platform/compose.yml").read_text().split("\n")
    source = f"        source: {lib.POSTGRES_18_DIR}"
    assert any(
        line == source and following == "        target: /var/lib/postgresql"
        for line, following in itertools.pairwise(lines)
    ), "binds Postgres from the directory the guard watches"


DATA = "/mnt/fil-one/data"
INGOT = "/var/lib/fil-one/ingot"


class Postgres18:
    """Two Piris, Ingot and rag-embed, bound as staging's apps compose.yml binds them.

    Every app directory starts out empty, as reset-apps leaves it, and
    Postgres 18's has no cluster.
    """

    def __init__(self, tmp_path: Path, name: str = "staging/eu-central-3") -> None:
        self.runner = LibRunner()
        self.n, self.files = new_node(tmp_path, name=name, runner=self.runner)
        for directory in (
            f"{DATA}/piri-0",
            f"{DATA}/piri-1",
            f"{DATA}/rag-embed",
            INGOT,
            lib.POSTGRES_18_DIR,
        ):
            self.files.make_dirs(directory)
        self.runner.compose_json = f"""{{"services": {{
  "piri-0": {{"volumes": [
    {{"type": "bind", "source": "/run/fil-one/secrets/piri-0.pem", "target": "/keys/piri.pem"}},
    {{"type": "bind", "source": "{DATA}/piri-0", "target": "/data/piri"}}]}},
  "piri-1": {{"volumes": [{{"type": "bind", "source": "{DATA}/piri-1", "target": "/data/piri"}}]}},
  "ingot": {{"volumes": [
    {{"type": "bind", "source": "/run/fil-one/secrets/ingot.pem", "target": "/keys/ingot.pem"}},
    {{"type": "bind", "source": "{INGOT}", "target": "/data"}}]}},
  "rag-embed": {{"volumes": [{{"type": "bind", "source": "{DATA}/rag-embed", "target": "/data"}}]}}
}}}}
"""
        self.error: str | None = None

    def touch(self, *paths: str) -> None:
        for path in paths:
            self.files.make_dirs(path.rsplit("/", 1)[0])
            self.files.write(path, "")

    def with_cluster(self) -> None:
        self.files.make_dirs(f"{lib.POSTGRES_18_DIR}/18/docker")
        self.files.write(f"{lib.POSTGRES_18_DIR}/18/docker/PG_VERSION", "18\n")

    def run(self) -> bool:
        """require_reset_for_postgres_18; True when it passed."""
        self.error = None
        try:
            lib.require_reset_for_postgres_18(self.n)
        except Die as error:
            self.error = error.message
            return False
        return True

    def said(self, text: str) -> bool:
        return self.error is not None and text in self.error


def test_postgres_18_staging_apps_reset(tmp_path):
    c = Postgres18(tmp_path)
    c.files.make_dirs(f"{INGOT}/lost+found")
    assert c.run(), "passes"
    apps = c.files.path(f"{c.n.node_dir}/apps")
    assert c.runner.ran_matching(f"^docker compose --project-directory {re.escape(apps)} "), (
        "reads the apps' compose.yml"
    )


def test_postgres_18_staging_a_piri_still_holds_data(tmp_path):
    c = Postgres18(tmp_path)
    c.touch(f"{DATA}/piri-1/piri-config.toml")
    assert not c.run(), "refuses"
    assert c.said(f"{DATA}/piri-1"), "names that Piri's directory"
    assert not c.said(f"{DATA}/piri-0"), "names no empty one"
    assert c.said("Nothing was changed"), "says nothing was changed"
    assert c.said("Move staging's Postgres to PostgreSQL 18"), "points at the runbook"


def test_postgres_18_staging_ingot_still_holds_data(tmp_path):
    c = Postgres18(tmp_path)
    c.files.make_dirs(f"{INGOT}/segments")
    assert not c.run(), "refuses"
    assert c.said(INGOT), "names Ingot's directory"


def test_postgres_18_staging_a_cluster_directory_with_an_empty_pg_version(tmp_path):
    c = Postgres18(tmp_path)
    c.touch(f"{lib.POSTGRES_18_DIR}/18/docker/PG_VERSION", f"{INGOT}/catalog.db")
    assert not c.run(), "refuses, as for no cluster"


def test_postgres_18_staging_only_rag_embed_holds_data(tmp_path):
    c = Postgres18(tmp_path)
    c.touch(f"{DATA}/rag-embed/model.safetensors")
    assert c.run(), "passes, since it is not an app with state in Postgres"


def test_postgres_18_staging_a_piris_directory_is_missing(tmp_path):
    c = Postgres18(tmp_path)
    shutil.rmtree(c.files.path(f"{DATA}/piri-1"))
    assert not c.run(), "refuses, since it cannot tell"
    assert c.said(f"{DATA}/piri-1 (missing)"), "names it as missing"


def test_postgres_18_staging_the_apps_compose_yml_unreadable(tmp_path):
    c = Postgres18(tmp_path)
    c.runner.compose_json = None
    assert not c.run(), "refuses"
    assert c.said("could not read nodes/staging/eu-central-3/apps/compose.yml"), (
        "says it could not read it"
    )


def test_postgres_18_staging_a_compose_yml_with_no_app_data_directory(tmp_path):
    c = Postgres18(tmp_path)
    c.runner.compose_json = '{"services": {"rag-embed": {}}}\n'
    assert not c.run(), "refuses"
    assert c.said("names no app data directory"), "says so"


def test_postgres_18_staging_after_the_move(tmp_path):
    c = Postgres18(tmp_path)
    c.with_cluster()
    c.runner.postgres_mounts = f"{lib.POSTGRES_18_DIR}\n"
    c.touch(f"{DATA}/piri-0/piri-config.toml", f"{INGOT}/catalog.db")
    assert c.run(), "passes"
    assert not c.runner.ran_matching("^docker compose "), "does not read the apps' compose.yml"


def test_postgres_18_staging_after_the_move_postgres_container_removed(tmp_path):
    c = Postgres18(tmp_path)
    c.with_cluster()
    c.touch(f"{DATA}/piri-0/piri-config.toml")
    assert c.run(), "passes"


def test_postgres_18_staging_a_rollback_left_the_new_cluster_behind(tmp_path):
    c = Postgres18(tmp_path)
    c.with_cluster()
    c.runner.postgres_mounts = f"{lib.POSTGRES_ALPINE_DIR}\n"
    c.touch(f"{DATA}/piri-0/piri-config.toml")
    assert not c.run(), "refuses while the Alpine cluster runs"
    assert c.said(f"{DATA}/piri-0"), "names that Piri's directory"


def test_postgres_18_staging_a_rollback_left_the_new_cluster_behind_apps_reset(tmp_path):
    c = Postgres18(tmp_path)
    c.with_cluster()
    c.runner.postgres_mounts = f"{lib.POSTGRES_ALPINE_DIR}\n"
    assert c.run(), "passes"


def test_postgres_18_staging_after_the_move_docker_not_answering(tmp_path):
    c = Postgres18(tmp_path)
    c.with_cluster()
    c.runner.docker_down = True
    assert not c.run(), "refuses"
    assert c.said("could not ask Docker whether filone-platform-postgres-1 exists"), (
        "says Docker did not answer"
    )


def test_postgres_18_prod_us_east_2(tmp_path):
    c = Postgres18(tmp_path, name="prod/us-east-2")
    c.touch(f"{DATA}/piri-0/piri-config.toml", f"{INGOT}/catalog.db")
    assert c.run(), "passes"
    assert not c.runner.named("docker"), "reads nothing"


def test_require_configured_unset(tmp_path: Path) -> None:
    """An unset name stops the deploy, as bash's ${!name} did under set -u."""
    n, _ = new_node(tmp_path)
    with pytest.raises(Die) as stopped:
        node.require_configured(n, "GRAFANA_CLOUD_METRICS_USER", "000000")
    assert stopped.value.message == "GRAFANA_CLOUD_METRICS_USER: unbound variable", "says which"
