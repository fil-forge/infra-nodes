"""filone.lib's helpers that reload the platform Alloy's config without a restart.

The Python form of alloy-reload.test.sh. Covers alloy_only_config_changed,
which tells a config-only change from one that needs the recreate,
reload_alloy's reading of Alloy's answer, and compose_config_hash on Alloy's
bind-mounted config directory.

Docker is a FakeRunner: `docker compose ... config` answers with the
definition the case set, `ps -aq` with the container and `ps -q` with the
running one, `docker exec ... cat` with the config file the container sees and
`docker exec ... timeout` with Alloy's answer to the reload.
"""

from __future__ import annotations

import json

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import lib
from filone import node as node_mod
from filone.system import Result

# The options compose_platform puts before the compose command.
_COMPOSE_OPTIONS = {"--project-directory", "-p", "--env-file"}


def compose_command(call: Call) -> list[str]:
    """The compose command and its arguments, after the project options."""
    args = list(call.argv[2:])
    while args and args[0] in _COMPOSE_OPTIONS:
        args = args[2:]
    return args


class Docker(FakeRunner):
    def __init__(self) -> None:
        super().__init__()
        self.running_image = "any-image-id\n"
        self.desired_image = "any-image-id\n"
        self.container = "any-container\n"
        self.running_container = "any-container\n"
        self.config_json = ""
        self.container_config = ""
        self.reload_response = (
            "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nconfig reloaded\n"
        )
        self.reload_status = 0

    def cmd_docker(self, call: Call) -> Result | str | None:
        command = call.argv[1]
        if command == "compose":
            args = compose_command(call)
            if args[0] == "config":
                return self.config_json
            if args[0] == "ps":
                # `ps -aq` lists a stopped container too; `ps -q` only a running one.
                return self.container if args[1] == "-aq" else self.running_container
            return None
        if command == "inspect":
            return self.running_image
        if command == "image":
            return self.desired_image
        if command == "exec":
            if call.argv[3] == "cat":
                return self.container_config
            if call.argv[3] == "timeout":
                return Result(self.reload_status, self.reload_response)
        return None


class Case:
    def __init__(self, root: str) -> None:
        files = MountedFiles(root)
        write_node(files)
        self.docker = Docker()
        self.h, self.output = make_host(root, runner=self.docker, files=files)
        self.n = node_mod.load(self.h)
        self.config = f"{self.n.node_dir}/{lib.ALLOY_CONFIG_PATH}"
        files.make_dirs(f"{self.n.node_dir}/platform/config/alloy")
        files.write(self.config, 'logging { level = "info" }\n')
        self.docker.container_config = files.read_text(self.config)
        self.write_alloy_definition("FILONE_NODE=any-node")

    def write_alloy_definition(self, environment: str) -> None:
        """One alloy service with its config directory bind-mounted, as compose.yml has it."""
        self.docker.config_json = json.dumps(
            {
                "services": {
                    "alloy": {
                        "image": "grafana/alloy@sha256:any",
                        "environment": [environment],
                        "volumes": [
                            {
                                "type": "bind",
                                "source": f"{self.n.node_dir}/platform/config/alloy",
                                "target": "/etc/alloy",
                            }
                        ],
                    }
                }
            }
        )

    def record_alloy_definition(self) -> None:
        """Record the Alloy definition as the last deploy would have."""
        lib.config_hash_record(
            self.n,
            "platform-alloy-definition",
            lib.compose_config_hash(self.n, lib.compose_platform, "alloy", "definition"),
        )

    def edit_config(self) -> None:
        """Edit the checkout's config, and let the container see it through the directory mount."""
        self.h.files.write(self.config, 'logging { level = "debug" }\n')
        self.docker.container_config = self.h.files.read_text(self.config)

    def hash(self, scope: str = "") -> str:
        return lib.compose_config_hash(self.n, lib.compose_platform, "alloy", scope)


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


# --- alloy_only_config_changed -------------------------------------------------


def test_reloads_when_only_the_config_file_changed(case):
    case.record_alloy_definition()
    case.edit_config()
    assert lib.alloy_only_config_changed(case.n), "reports a config-only change"


def test_recreates_when_alloys_environment_changed(case):
    case.record_alloy_definition()
    case.write_alloy_definition("FILONE_NODE=other-node")
    assert not lib.alloy_only_config_changed(case.n), "does not report a config-only change"


def test_recreates_when_alloys_image_changed(case):
    case.record_alloy_definition()
    case.docker.desired_image = "other-image-id\n"
    assert not lib.alloy_only_config_changed(case.n), "does not report a config-only change"


def test_recreates_when_alloy_is_stopped(case):
    # The container exists but is stopped, so there is no Alloy to reload into.
    case.record_alloy_definition()
    case.edit_config()
    case.docker.running_container = ""
    assert not lib.alloy_only_config_changed(case.n), "does not report a config-only change"


def test_recreates_when_no_alloy_definition_was_recorded(case):
    case.edit_config()
    assert not lib.alloy_only_config_changed(case.n), "does not report a config-only change"


def test_recreates_when_the_container_sees_an_older_config(case):
    # A container started from a single-file mount keeps the file it started
    # with, so a reload would load the old config.
    case.record_alloy_definition()
    case.h.files.write(case.config, 'logging { level = "debug" }\n')
    assert not lib.alloy_only_config_changed(case.n), "does not report a config-only change"


# --- reload_alloy ----------------------------------------------------------------


def test_reload_accepted(case):
    assert lib.reload_alloy(case.n), "succeeds"
    assert any(
        line.startswith("docker exec any-container timeout 60 bash -c")
        for line in case.docker.lines
    ), "posts to /-/reload inside the Alloy container"


def test_reload_refused(case):
    case.docker.reload_response = (
        'HTTP/1.1 400 Bad Request\r\n\r\nloading config: 1:1: unrecognized block name "bogus"\n'
    )
    assert not lib.reload_alloy(case.n), "fails"
    assert 'unrecognized block name "bogus"' in case.output.stderr.getvalue(), (
        "prints Alloy's error"
    )


def test_reload_unanswered(case):
    case.docker.reload_response = "bash: connect: Connection refused\n"
    case.docker.reload_status = 1
    assert not lib.reload_alloy(case.n), "fails"
    assert "Connection refused" in case.output.stderr.getvalue(), "prints why"


def test_reload_of_a_stopped_alloy(case):
    case.docker.running_container = ""
    assert not lib.reload_alloy(case.n), "fails"


# --- compose_config_hash on a mounted directory --------------------------------


def test_a_file_edited_in_a_mounted_directory_changes_the_hash(case):
    before = case.hash()
    case.edit_config()
    assert case.hash() != before, "changes the full hash"


def test_a_file_edited_in_a_mounted_directory_keeps_the_definition_hash(case):
    before = case.hash("definition")
    case.edit_config()
    assert case.hash("definition") == before, "keeps the definition hash"
