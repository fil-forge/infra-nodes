"""filone.lib's helpers that let a Piri join a running node without a platform restart.

The Python form of add-piri.test.sh: ensure_app_database,
caddy_only_caddyfile_changed and reload_caddy.

Docker is a FakeRunner that keeps what `docker exec` read on stdin and the
PGPASSWORD it was given. Like Compose, it refuses an --env-file that does not
exist: the platform's live on a tmpfs, so they are gone after a reboot until a
platform deploy.
"""

from __future__ import annotations

import itertools
import json

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import lib
from filone import node as node_mod
from filone.system import Die, Files, Result

_COMPOSE_OPTIONS = {"--project-directory", "-p", "--env-file"}


def compose_command(call: Call) -> list[str]:
    """The compose command and its arguments, after the project options."""
    args = list(call.argv[2:])
    while args and args[0] in _COMPOSE_OPTIONS:
        args = args[2:]
    return args


class Docker(FakeRunner):
    def __init__(self, files: Files) -> None:
        super().__init__()
        self.files = files
        self.running_image = "any-image-id\n"
        self.desired_image = "any-image-id\n"
        self.container = "any-container\n"
        self.running_container = "any-container\n"
        self.config_json = ""
        self.exec_stdin: str | None = None
        self.exec_pgpassword: str | None = None

    def cmd_docker(self, call: Call) -> Result | int | str | None:
        command = call.argv[1]
        if command == "compose":
            argv = call.argv
            for option, value in itertools.pairwise(argv):
                if option == "--env-file" and not self.files.exists(value):
                    return 1
            args = compose_command(call)
            if args[0] == "config":
                return self.config_json
            if args[0] == "ps":
                # `ps -aq` lists a stopped container too; `ps -q` only a running one.
                return self.container if args[1] == "-aq" else self.running_container
            return None
        if command == "ps":
            return self.container
        if command == "inspect":
            return self.running_image
        if command == "image":
            return self.desired_image
        if command == "exec":
            self.exec_pgpassword = call.env.get("PGPASSWORD", "")
            self.exec_stdin = call.input or ""
        return None


class Case:
    def __init__(self, root: str) -> None:
        files = MountedFiles(root)
        write_node(files)
        self.docker = Docker(files)
        self.h, self.output = make_host(root, runner=self.docker, files=files)
        self.n = node_mod.load(self.h)
        self.caddyfile = f"{self.n.node_dir}/platform/config/caddy/Caddyfile"
        files.make_dirs(f"{self.n.node_dir}/platform/config/caddy")
        files.write(self.caddyfile, "https://piri-0.any-suffix {\n}\n")
        # The platform's env files, as after a platform deploy.
        files.write(f"{self.n.node_dir}/platform/versions.env", "")
        files.write(f"{self.n.secrets_dir}/openbao.env", "")
        files.write(f"{self.n.secrets_dir}/platform.env", "")
        self.write_caddy_definition("PIRI_HOSTNAME_SUFFIX=any-suffix")

    def write_caddy_definition(self, environment: str) -> None:
        """One caddy service with the Caddyfile bind-mounted from the node directory."""
        self.docker.config_json = json.dumps(
            {
                "services": {
                    "caddy": {
                        "image": "caddy@sha256:any",
                        "environment": [environment],
                        "volumes": [
                            {
                                "type": "bind",
                                "source": self.caddyfile,
                                "target": "/etc/caddy/Caddyfile",
                            }
                        ],
                    }
                }
            }
        )

    def record_caddy_definition(self) -> None:
        """Record the Caddy definition as the last deploy would have."""
        lib.config_hash_record(
            self.n,
            "platform-caddy-definition",
            lib.compose_config_hash(self.n, lib.compose_platform, "caddy", "definition"),
        )

    def add_site(self) -> None:
        self.h.files.append(self.caddyfile, "https://piri-3.any-suffix {\n}\n")


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


# --- ensure_app_database ---------------------------------------------------------


def test_creates_a_missing_piri_database_named_after_its_service(case):
    case.h.env["POSTGRES_ADMIN_PASSWORD"] = "any-password"
    lib.ensure_app_database(case.n, "piri-3")
    assert (
        'SELECT \'CREATE DATABASE "piri_3" OWNER "piri"\' WHERE NOT EXISTS '
        "(SELECT FROM pg_database WHERE datname = 'piri_3')" in (case.docker.exec_stdin or "")
    ), "sends a guarded CREATE for piri_3 owned by piri"
    assert case.docker.exec_pgpassword == "any-password", (
        "passes the admin password through the environment"
    )
    assert not any("any-password" in line for line in case.docker.lines), (
        "never puts the admin password on the command line"
    )


def test_creates_ingots_database_owned_by_the_ingot_role(case):
    case.h.env["POSTGRES_ADMIN_PASSWORD"] = "any-password"
    lib.ensure_app_database(case.n, "ingot")
    assert (
        'SELECT \'CREATE DATABASE "ingot" OWNER "ingot"\' WHERE NOT EXISTS '
        "(SELECT FROM pg_database WHERE datname = 'ingot')" in (case.docker.exec_stdin or "")
    ), "sends a guarded CREATE for ingot owned by ingot"


def test_creates_the_database_when_the_platforms_env_files_are_gone(case):
    # No platform.env or openbao.env, as on a node after a reboot, where
    # reconcile runs the apps deploy without a platform deploy first.
    case.h.files.remove(f"{case.n.secrets_dir}/openbao.env")
    case.h.files.remove(f"{case.n.secrets_dir}/platform.env")
    case.h.env["POSTGRES_ADMIN_PASSWORD"] = "any-password"
    lib.ensure_app_database(case.n, "piri-0")
    assert case.docker.ran(
        "docker ps -q --filter label=com.docker.compose.project=filone-platform "
        "--filter label=com.docker.compose.service=postgres"
    ), "finds Postgres by its compose labels"
    assert any(
        "docker exec -i -e PGPASSWORD any-container psql" in line for line in case.docker.lines
    ), "sends the CREATE to that container"


def test_refuses_a_service_name_that_is_not_an_app(case):
    case.h.env["POSTGRES_ADMIN_PASSWORD"] = "any-password"
    # A quote and a semicolon would reach the SQL unescaped.
    with pytest.raises(Die):
        lib.ensure_app_database(case.n, "piri-3'; DROP DATABASE ingot; --")
    assert case.docker.exec_stdin is None, "runs nothing in Postgres"


# --- caddy_only_caddyfile_changed ------------------------------------------------


def test_reloads_when_only_the_caddyfile_changed(case):
    case.record_caddy_definition()
    case.add_site()
    assert lib.caddy_only_caddyfile_changed(case.n), "reports a Caddyfile-only change"


def test_recreates_when_caddys_environment_changed(case):
    case.record_caddy_definition()
    case.write_caddy_definition("PIRI_HOSTNAME_SUFFIX=other-suffix")
    assert not lib.caddy_only_caddyfile_changed(case.n), "does not report a Caddyfile-only change"


def test_recreates_when_caddys_image_changed(case):
    case.record_caddy_definition()
    case.docker.desired_image = "other-image-id\n"
    assert not lib.caddy_only_caddyfile_changed(case.n), "does not report a Caddyfile-only change"


def test_recreates_when_caddy_is_stopped(case):
    # The container exists but is stopped, so there is no Caddy to reload into.
    case.record_caddy_definition()
    case.add_site()
    case.docker.running_container = ""
    assert not lib.caddy_only_caddyfile_changed(case.n), "does not report a Caddyfile-only change"


def test_recreates_when_no_caddy_definition_was_recorded(case):
    assert not lib.caddy_only_caddyfile_changed(case.n), "does not report a Caddyfile-only change"


# --- reload_caddy ----------------------------------------------------------------


def test_reloads_the_checkouts_caddyfile_into_the_running_caddy(case):
    case.h.files.write(case.caddyfile, "https://piri-3.any-suffix {\n}\n")
    lib.reload_caddy(case.n)
    assert case.docker.exec_stdin == case.h.files.read_text(case.caddyfile), (
        "sends the checkout's Caddyfile on stdin"
    )
    assert any(
        "docker exec -i any-container sh -c cat >/tmp/Caddyfile && caddy reload "
        "--config /tmp/Caddyfile --adapter caddyfile" in line
        for line in case.docker.lines
    ), "runs caddy reload in the Caddy container"
