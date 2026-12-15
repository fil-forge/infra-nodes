"""provision-apps.py, provision-platform.py and provision-backups.py.

None had a bash test of its own. lib.test.sh read two of them, and
proof-set-guard.test.sh read provision-apps.sh; those checks are ported at the
end of this file, against the Python sources. The rest run each script in
process against ProvisionRunner, which plays Docker (OpenBao's CLI, compose's
view of the apps project, the containers), curl, systemctl and the host
scripts they start, and cover each script's main path and every refusal it
makes.
"""

from __future__ import annotations

import json
import re
import threading
from pathlib import Path

import pytest
from fakes import Call, FakeClock, FakeRunner, MountedFiles, make_host, write_node

from filone import openbao
from filone.scripts import provision_apps, provision_backups, provision_platform
from filone.system import Die, Result

HOST = Path(__file__).resolve().parents[1]
CHECKOUT = "/opt/fil-one"
SCRIPTS = f"{CHECKOUT}/scripts/host"
NODE_DIR = f"{CHECKOUT}/nodes/testnode"
BAO_HCL = """listener "tcp" {
  address = "127.0.0.1:8200"
}
seal "transit" {
  address    = "https://central.example:8200"
  key_name   = "x"
}
"""
NODE_ENV = (
    "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=true\n"
    "INGOT_LOCAL_BLOB_MAX_BYTES=1000\nPIRI_HOSTNAME_SUFFIX=piri.test\n"
    "INGOT_DID=did:web:s3.test\nINGOT_HOSTNAME=s3.test\n"
)
TELEMETRY = "".join(
    f"GRAFANA_{kind}_URL=https://{kind.lower()}.example\nGRAFANA_{kind}_USER=1\n"
    for kind in ("LOGS", "METRICS", "TRACES")
)
PIRIS = ("piri-0", "piri-1")
BACKUP = {
    "access_key_id": "AKIATEST",
    "secret_access_key": "secret/KEY+1",
    "bucket": "filone-backups",
    "key_prefix": "test-1/",
    "aws_region": "us-east-2",
}


class ProvisionRunner(FakeRunner):
    """Docker, curl, systemctl and the host scripts, on a fake OpenBao store.

    store: the KV mount, path to fields. sealed: bao status exits 2.
    sealed_after_restart: how many status calls after `docker restart` answer
    sealed. failing: commands, as their first words joined, that exit 1.
    scripts: entry points run, by file name. logs: what `docker logs` prints
    next for a container, once.
    """

    def __init__(self) -> None:
        super().__init__()
        self.store: dict[str, dict[str, str]] = {
            "piri-0": {"did": "did:key:piri0"},
            "piri-1": {"did": "did:key:piri1"},
            "ingot": {"did": "did:key:ingot", "hilt_proof": "proof"},
        }
        self.sealed = False
        self.initialised = True
        self.sealed_after_restart = 0
        self.restarts_left = 0
        self.failing: set[str] = set()
        self.scripts: list[str] = []
        self.containers = {f"filone-{s}" for s in PIRIS}
        self.logs: dict[str, str] = {}
        self.curl_unwrap = Result(0, '{"auth":{"client_token":"s.seal"}}\n200')
        # Run by the fake deploy-apps.py, on the thread the deploy runs on.
        self.on_deploy = None

    # --- Docker --------------------------------------------------------------

    def cmd_docker(self, call: Call) -> Result | str | int | None:
        argv = call.argv
        if argv[1] == "compose":
            if "--services" in argv:
                return "".join(f"{s}\n" for s in (*PIRIS, "ingot", "postgres"))
            if "--format" in argv:
                services = {
                    s: {"volumes": [{"source": f"/volumes/{s}/data", "target": "/data/piri"}]}
                    for s in PIRIS
                }
                return json.dumps({"services": services})
            return 0
        if argv[1] == "exec" and "bao" in argv:
            return self.bao(call, list(argv[argv.index("bao") + 1 :]))
        if argv[1] == "exec":
            return 1 if f"exec {argv[2]}" in self.failing else 0
        if argv[1] == "inspect":
            if argv[-1] in self.containers:
                return 0
            return Result(1, "", f"Error: No such container: {argv[-1]}\n")
        if argv[1] == "logs":
            return self.logs.pop(argv[-1], "")
        if argv[1] == "restart":
            self.restarts_left = self.sealed_after_restart
            return 1 if "restart" in self.failing else 0
        raise AssertionError(f"unexpected {call.line}")

    def bao(self, call: Call, args: list[str]) -> Result | str | int:
        if args[0] == "status":
            if self.restarts_left:
                self.restarts_left -= 1
                return 2
            if "-format=json" in args:
                document = json.dumps({"initialized": self.initialised})
                return Result(2 if self.sealed else 0, document + "\n")
            return 2 if self.sealed else 0
        if args[:2] == ["operator", "init"]:
            if "init" in self.failing:
                return Result(2, "", "Error initializing\n")
            self.initialised = True
            return "Recovery Key 1: rk\nInitial Root Token: s.root\n"
        assert args[0] == "kv", args
        verb = args[1]
        rest = [a for a in args[2:] if not a.startswith("-mount=")]
        if verb == "get":
            field = next((a[len("-field=") :] for a in rest if a.startswith("-field=")), None)
            path = rest[-1]
            if path not in self.store:
                return Result(2, "", f"No value found at filone/data/{path}\n")
            if field is None:
                return "data\n"
            if field not in self.store[path]:
                return Result(1, "", f'Field "{field}" not present in secret\n')
            return self.store[path][field] + "\n"
        path = rest[0]
        fields = json.loads(call.input or "{}")
        if verb == "put":
            self.store[path] = dict(fields)
        else:
            self.store.setdefault(path, {}).update(fields)
        return 0

    # --- Everything else -----------------------------------------------------

    def cmd_curl(self, call: Call) -> Result | int:
        if call.has("@-"):
            return self.curl_unwrap
        return 1 if any(f"curl {url}" in self.failing for url in call.argv) else 0

    def cmd_systemctl(self, call: Call) -> int:
        return 1 if f"systemctl {call.argv[1]}" in self.failing else 0

    def script(self, call: Call) -> int:
        self.scripts.append(call.name)
        return 3 if call.name in self.failing else 0

    def cmd_deploy_apps_py(self, call: Call) -> int:
        if self.on_deploy is not None:
            self.on_deploy()
        return self.script(call)

    cmd_deploy_platform_py = script
    cmd_provision_backups_py = script
    cmd_install_tools_py = script
    cmd_keygen_py = script
    cmd_check_backup_target_py = script
    cmd_snapshot_openbao_py = script


class Answers:
    """A reader answering each prompt from a table, recording the prompts it was given."""

    def __init__(self, **answers: str) -> None:
        self.answers = {
            "root token: ": answers.get("root", "s.root"),
            "unseal-token wrapping token: ": answers.get("seal", "wrap.seal"),
            "backup-key wrapping token: ": answers.get("backup", "wrap.backup"),
            "  chain.love access token: ": answers.get("chain", "chain-token"),
            "  Piri object storage access key id: ": "s3-id",
            "  Piri object storage secret access key: ": "s3-secret",
            "  Grafana Cloud push token: ": answers.get("grafana", "glc_push"),
        }
        self.prompts: list[str] = []

    def __call__(self, h, prompt: str) -> str:
        self.prompts.append(prompt)
        return self.answers[prompt]


class Case:
    def __init__(self, root: str, node_env: str = NODE_ENV, clock: FakeClock | None = None):
        self.runner = ProvisionRunner()
        self.files = MountedFiles(root)
        self.h, self.output = make_host(root, runner=self.runner, files=self.files, clock=clock)
        write_node(self.files, node_env=node_env)
        self.files.write("/etc/fil-one/bao-token", "s.host\n", 0o400)
        self.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
        self.files.make_dirs(f"{NODE_DIR}/platform/config/openbao")
        self.files.write(f"{NODE_DIR}/platform/config/openbao/bao.hcl", BAO_HCL)
        self.files.make_dirs(SCRIPTS)
        self.files.write(f"{SCRIPTS}/keygen.py", "#!/usr/bin/env python3\n", 0o755)
        self.files.write(f"{CHECKOUT}/systemd/filone-reconcile.timer", "[Timer]\n")
        for service in PIRIS:
            self.files.make_dirs(f"/volumes/{service}/data")

    def run(self, module, *argv: str, reader=None) -> tuple[int | None, str | None]:
        """main's status and the message of the Die it raised, if any."""
        try:
            return module.main(self.h, list(argv), reader=reader), None
        except Die as error:
            return None, error.message

    @property
    def out(self) -> str:
        return self.output.getvalue()

    @property
    def stdout(self) -> str:
        return self.output.stdout.getvalue()


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


def no_reader(h, prompt: str) -> str:
    raise AssertionError(f"asked {prompt!r}")


# --- provision-apps -----------------------------------------------------------------


def configure(case: Case, *services: str) -> None:
    """Give each named Piri a config that names its proof set."""
    for service in services:
        case.files.write(f"/volumes/{service}/data/piri-config.toml", "proof_set = 7\n")


def test_provision_apps_first_start(tmp_path):
    case = Case(str(tmp_path))
    files = case.files
    # piri-1's volume is new: mounted, empty but for lost+found, no data directory.
    files.remove_tree("/volumes/piri-1/data")
    files.make_dirs("/volumes/piri-1/lost+found")
    files.mount_roots.add("/volumes/piri-1")
    files.make_dirs("/proc/spl/kstat/zfs")
    case.runner.logs = {"filone-piri-0": "starting piri\nproof set 7 created", "filone-piri-1": ""}
    seen: dict[str, bool] = {}
    released = threading.Event()

    def deploy() -> None:
        seen["markers"] = all(
            files.is_file(f"/volumes/{s}/data/allow-new-proof-set") for s in PIRIS
        )
        # Held until the log has been read once, so a pass runs while it deploys.
        released.wait(5)

    original = case.runner.cmd_docker

    def docker(call: Call):
        answer = original(call)
        if call.argv[1] == "logs":
            released.set()
        return answer

    case.runner.cmd_docker = docker  # type: ignore[method-assign]
    case.runner.on_deploy = deploy
    reader = Answers()

    status, error = case.run(provision_apps, reader=reader)

    assert error is None and status == 0, f"succeeds: {error}"
    assert reader.prompts == ["  chain.love access token: "], "asks for the chain.love token alone"
    assert case.runner.store["external"] == {"chain_rpc_token": "chain-token"}, "stores it"
    assert files.is_dir("/volumes/piri-1/data"), "creates the data directory on a new volume"
    assert files.mode("/volumes/piri-1/data") == 0o755, "mode 0755"
    assert seen["markers"], "writes both markers before the deploy"
    assert case.runner.scripts == ["deploy-apps.py"], "deploys the apps once"
    deploy_call = case.runner.named("deploy-apps.py")[0]
    assert deploy_call.argv == (f"{SCRIPTS}/deploy-apps.py",), "by its entry point"
    assert "  piri-0 | starting piri\n  piri-0 | proof set 7 created" in case.stdout, (
        "streams the Piri log, each line prefixed"
    )
    logs = [c for c in case.runner.named("docker") if c.argv[1] == "logs"]
    assert logs[0].argv[2:4] == ("--since", "1700000000"), "from when the deploy started"
    assert case.runner.ran("docker restart filone-openbao"), "restarts OpenBao"
    assert files.is_file("/etc/systemd/system/filone-reconcile.timer"), "installs the units"
    assert case.stdout.startswith(
        "=== provision apps (testnode) ===\n"
        "[1/4] Checking onboarding completed\n"
        "  piri-0: did:web:piri-0.piri.test (key: did:key:piri0)\n"
        "  piri-1: did:web:piri-1.piri.test (key: did:key:piri1)\n"
        "  Ingot: did:web:s3.test (key: did:key:ingot)\n"
        "  created /volumes/piri-1/data\n"
        "[2/4] Operator-supplied secrets\n"
        "\n"
        "  external#chain_rpc_token written\n"
        "  node.env names no object storage, so no object storage credentials are needed\n"
        "[3/4] Starting\n"
        "  piri-0: allowed to create a proof set on its first init\n"
        "  piri-1: allowed to create a proof set on its first init\n"
        "  first Piri start; the Piri logs follow, each prefixed with its service name\n"
    )
    assert case.stdout.endswith(
        "[4/4] Acceptance checks\n"
        "  ok    OpenBao restarts and unseals against central\n"
        "  ok    piri-0 answers /readyz\n"
        "  ok    piri-1 answers /readyz\n"
        "  ok    Ingot answers /health\n"
        "  ok    Caddy serves https://piri-0.piri.test with an issued certificate\n"
        "  ok    Caddy serves the node status document at https://piri-0.piri.test\n"
        "  ok    Caddy serves https://piri-1.piri.test with an issued certificate\n"
        "  ok    Caddy serves the node status document at https://piri-1.piri.test\n"
        "  ok    Caddy serves s3.test with an issued certificate\n"
        "\n"
        "Installing the systemd units\n"
        "  installed filone-reconcile.timer\n"
        "\n"
        "=== node provisioned ===\n"
        "Last step, the timers:\n"
        "  systemctl enable --now filone-reconcile.timer\n"
        "  systemctl enable --now filone-seal-token-renew.timer\n"
        "  systemctl enable --now filone-pool-health.timer\n"
    )


def test_provision_apps_rerun(case):
    """Every Piri configured and the token stored: a plain deploy, nothing asked."""
    configure(case, *PIRIS)
    case.runner.store["external"] = {"chain_rpc_token": "t"}
    status, error = case.run(provision_apps, reader=no_reader)
    assert error is None and status == 0
    assert "  chain.love access token already stored\n" in case.stdout, "keeps the stored token"
    assert "first Piri start" not in case.stdout, "does not stream"
    assert not any(c.argv[1] == "logs" for c in case.runner.named("docker")), "reads no log"
    assert not case.files.exists("/volumes/piri-0/data/allow-new-proof-set"), (
        "allows no configured Piri a proof set"
    )
    assert case.runner.scripts == ["deploy-apps.py"]
    assert "filone-pool-health.timer" not in case.stdout, "no pool, no pool-health timer"


def test_provision_apps_object_storage(tmp_path):
    env = NODE_ENV + "PIRI_S3_ENDPOINT=https://objects.example\nPIRI_S3_PATH=bucket/piri/\n"
    case = Case(str(tmp_path), node_env=env)
    configure(case, *PIRIS)
    reader = Answers()
    status, error = case.run(provision_apps, reader=reader)
    assert error is None and status == 0
    assert reader.prompts == [
        "  chain.love access token: ",
        "  Piri object storage access key id: ",
        "  Piri object storage secret access key: ",
    ], "asks for the object storage key pair too"
    assert case.runner.store["external"]["piri_s3_secret_access_key"] == "s3-secret"


@pytest.mark.parametrize(
    ("node_env", "refused"),
    [
        (NODE_ENV.replace("=1000", "=0"), "INGOT_LOCAL_BLOB_MAX_BYTES in"),
        (NODE_ENV + "PIRI_S3_ENDPOINT=\nPIRI_S3_PATH=x\n", "PIRI_S3_ENDPOINT in"),
    ],
    ids=["no budget", "empty endpoint"],
)
def test_provision_apps_checks_inputs_first(tmp_path, node_env, refused):
    case = Case(str(tmp_path), node_env=node_env)
    _, error = case.run(provision_apps, reader=no_reader)
    assert error is not None and error.startswith(refused), "refuses on node.env's inputs"
    assert not case.runner.calls, "before it runs anything"
    assert case.stdout == "=== provision apps (testnode) ===\n"


def test_provision_apps_sealed(case):
    case.runner.sealed = True
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == "OpenBao is sealed; run provision-platform.py first"


def test_provision_apps_no_piri_did(case):
    del case.runner.store["piri-1"]
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == "no piri-1 DID in OpenBao; run keygen.py"


def test_provision_apps_not_onboarded(case):
    del case.runner.store["ingot"]["hilt_proof"]
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == (
        "OpenBao has no hilt-to-ingot delegation, so onboarding has not finished.\n"
        "       onboarding-request.py prints what Forge Central needs; store-hilt-proof.py\n"
        "       installs the delegation they send back."
    )


def test_provision_apps_volume_holds_data(case):
    case.files.remove_tree("/volumes/piri-1/data")
    case.files.write("/volumes/piri-1/piri-config.toml", "proof_set = 3\n")
    case.files.mount_roots.add("/volumes/piri-1")
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == (
        "/volumes/piri-1 holds data outside /volumes/piri-1/data; "
        "move it into /volumes/piri-1/data first"
    )
    assert not case.files.exists("/volumes/piri-1/data"), "creates nothing"


def test_provision_apps_leaves_unmounted_volume(case):
    """A volume that is not a mount point gets no data directory."""
    case.files.remove_tree("/volumes/piri-1/data")
    configure(case, "piri-0")
    case.runner.store["external"] = {"chain_rpc_token": "t"}
    status, error = case.run(provision_apps, reader=no_reader)
    assert error is None and status == 0
    assert not case.files.exists("/volumes/piri-1/data"), "creates nothing"
    assert "piri-1: /volumes/piri-1/data does not exist" in case.out, "and allows it nothing"


def test_provision_apps_no_value(case):
    _, error = case.run(provision_apps, reader=Answers(chain=""))
    assert error == "no value given for chain.love access token"
    assert not case.runner.scripts, "deploys nothing"


def test_provision_apps_deploy_fails(case):
    configure(case, *PIRIS)
    case.runner.store["external"] = {"chain_rpc_token": "t"}
    case.runner.failing.add("deploy-apps.py")
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == "deploy-apps.py failed (exit 3)", "stops on a failed deploy"
    assert "[4/4]" not in case.stdout, "before the checks"


def test_provision_apps_streamed_deploy_fails(case):
    case.runner.failing.add("deploy-apps.py")
    _, error = case.run(provision_apps, reader=Answers())
    assert error == "deploy-apps.py failed"
    assert "[4/4]" not in case.stdout, "before the checks"


class InterruptingClock(FakeClock):
    """Raises KeyboardInterrupt from the first sleep, as Ctrl+C would, and lets the deploy end."""

    def __init__(self) -> None:
        super().__init__()
        self.release = threading.Event()

    def sleep(self, seconds: float) -> None:
        self.release.set()
        raise KeyboardInterrupt


def test_provision_apps_interrupted(tmp_path):
    clock = InterruptingClock()
    case = Case(str(tmp_path), clock=clock)
    finished: list[bool] = []

    def deploy() -> None:
        clock.release.wait(5)
        finished.append(True)

    case.runner.on_deploy = deploy
    _, error = case.run(provision_apps, reader=Answers())
    assert error == "interrupted while deploying. Piri may be mid-restart; rerun this script."
    assert finished, "waits for the deploy to end before it stops"
    assert "\n\n  interrupted; stopping the deploy\n" in case.stdout, "says so"
    assert "[4/4]" not in case.stdout


def test_provision_apps_acceptance_failures(case):
    configure(case, *PIRIS)
    case.runner.store["external"] = {"chain_rpc_token": "t"}
    case.runner.failing |= {"exec filone-piri-1", "curl https://s3.test/health"}
    case.runner.sealed_after_restart = 31
    _, error = case.run(provision_apps, reader=no_reader)
    assert error == (
        "3 acceptance check(s) failed. The node is running but not finished;\n"
        "       docs/RUNBOOK.md has what each check means when it fails."
    )
    assert "  FAIL  OpenBao restarts and unseals against central\n" in case.stdout
    assert "  FAIL  piri-1 answers /readyz\n" in case.stdout
    assert "  ok    piri-0 answers /readyz\n" in case.stdout
    assert "  FAIL  Caddy serves s3.test with an issued certificate\n" in case.stdout
    assert case.h.clock() == 1_700_000_000 + 60, "waits a minute for the unseal"
    assert "Installing the systemd units" not in case.stdout, "installs no units"


def test_provision_apps_seal_roundtrip_waits(case):
    configure(case, *PIRIS)
    case.runner.store["external"] = {"chain_rpc_token": "t"}
    case.runner.sealed_after_restart = 3
    case.runner.failing.add("restart")
    status, error = case.run(provision_apps, reader=no_reader)
    assert error is None and status == 0, "a failed restart still waits for the unseal"
    assert "  ok    OpenBao restarts and unseals against central\n" in case.stdout
    assert case.h.clock() == 1_700_000_000 + 6, "polls every 2 seconds"


# --- provision-platform -----------------------------------------------------------


def platform_case(root: str, node_env: str = NODE_ENV) -> Case:
    case = Case(root, node_env=node_env)
    case.files.remove("/etc/fil-one/seal-token")
    case.files.remove("/etc/fil-one/bao-token")
    case.runner.initialised = False
    case.runner.store = {}
    return case


@pytest.fixture
def tokens(monkeypatch) -> list[tuple[str, str | None]]:
    """provision_host_token and provision_regionkey, recorded with the BAO_TOKEN they ran as.

    Their own tests are in test_openbao.py and test_openbao_scripts.py.
    """
    ran: list[tuple[str, str | None]] = []

    def host_token(n) -> None:
        ran.append(("host", n.h.env.get("BAO_TOKEN")))
        n.h.files.write("/etc/fil-one/bao-token", "s.host\n", 0o400)

    def regionkey(n) -> None:
        ran.append(("region", n.h.env.get("BAO_TOKEN")))

    monkeypatch.setattr(openbao, "provision_host_token", host_token)
    monkeypatch.setattr(openbao, "provision_regionkey", regionkey)
    return ran


def test_provision_platform_new_node(tmp_path, tokens):
    case = platform_case(str(tmp_path), NODE_ENV + TELEMETRY)
    reader = Answers()
    status, error = case.run(provision_platform, reader=reader)
    assert error is None and status == 0, f"succeeds: {error}"
    assert reader.prompts == [
        "unseal-token wrapping token: ",
        "root token: ",
        "root token: ",
        "  Grafana Cloud push token: ",
    ], "asks for the seal token, the root token twice and the push token"
    assert case.files.read_text("/etc/fil-one/seal-token") == "s.seal\n", "claims the seal token"
    assert case.runner.ran_matching("bao operator init -recovery-shares=1 -recovery-threshold=1")
    assert tokens == [("host", "s.root"), ("region", "s.root")], "both under the root token"
    assert "BAO_TOKEN" not in case.h.env, "unset afterwards"
    assert case.runner.scripts == [
        "provision-backups.py",
        "install-tools.py",
        "keygen.py",
        "deploy-platform.py",
    ], "runs the scripts in order"
    assert case.runner.named("keygen.py")[0].argv == (f"{SCRIPTS}/keygen.py",)
    assert case.runner.store["external"] == {"grafana_push_token": "glc_push"}
    assert "Recovery Key 1: rk\n" in case.stdout, "prints the recovery key once"
    assert case.stdout.startswith(
        "=== provision platform (testnode) ===\n"
        "[1/9] Claiming the seal token from https://central.example:8200\n"
        "\n"
        "  Central runs 'make mint-appliance-credentials' in infra-central and hands back an\n"
    )
    assert "  paste the root token printed above (not echoed):\n" in case.stdout
    assert "  Store the root token in 1Password and at central" in case.stdout
    assert "[9/9] Starting Postgres, Caddy and Alloy\n" in case.stdout
    assert case.stdout.endswith(
        "\n=== platform provisioned ===\n"
        "Next: onboarding-request.py, send what it prints to Forge Central, and\n"
        "store-hilt-proof.py with the delegation they return. Then provision-apps.py.\n"
    )


def test_provision_platform_rerun(case, tokens):
    """Seal token, host token and identities in place: onboarded, so straight to deploy-apps."""
    reader = Answers()
    status, error = case.run(provision_platform, "ignored", reader=reader)
    assert error is None and status == 0
    assert reader.prompts == ["root token: "], "asks only for the region key's root token"
    assert tokens == [("region", "s.root")]
    assert "[1/9] Seal token already present\n" in case.stdout
    assert "  already initialised\n" in case.stdout
    assert "[3/9] Host token already present\n" in case.stdout
    assert not case.runner.ran_matching("operator init"), "initialises nothing"
    assert "  node.env names no Grafana endpoints, so no push token is needed\n" in case.stdout
    assert "[9/9] Starting Postgres, Caddy\n" in case.stdout
    assert case.stdout.endswith(
        "Next: deploy-apps.py. This node holds hilt's delegation already, so it needs\n"
        "no onboarding.\n"
    )


def test_provision_platform_restored_store(tmp_path, tokens):
    """A lost host token on an initialised store; a new Piri makes it onboard again."""
    case = Case(str(tmp_path), node_env=NODE_ENV + "FILONE_HOST_CADDY=true\n")
    case.files.remove("/etc/fil-one/bao-token")
    del case.runner.store["piri-1"]
    status, error = case.run(provision_platform, reader=Answers())
    assert error is None and status == 0
    assert "  paste the root token from 1Password (not echoed):\n" in case.stdout
    assert "Store the root token in 1Password" not in case.stdout
    assert "[9/9] Starting Postgres\n" in case.stdout, "the host's Caddy"
    assert "Next: onboarding-request.py" in case.stdout, "a new identity needs onboarding"


def test_provision_platform_sealed(tmp_path, tokens):
    case = platform_case(str(tmp_path))
    case.runner.sealed = True
    _, error = case.run(provision_platform, reader=Answers())
    assert error == (
        "OpenBao is sealed. The transit key named in platform/config/openbao/bao.hcl\n"
        "       has to exist on the central OpenBao, and this node's token has to be allowed to\n"
        "       encrypt and decrypt with it. 'docker logs filone-openbao' says which of the two"
        " failed."
    )
    assert not tokens


def test_provision_platform_init_fails(tmp_path, tokens):
    case = platform_case(str(tmp_path))
    case.runner.failing.add("init")
    _, error = case.run(provision_platform, reader=Answers())
    assert error == "bao operator init failed (exit 2)"


@pytest.mark.parametrize("step", ["host", "region"])
def test_provision_platform_no_root_token(tmp_path, tokens, step):
    case = Case(str(tmp_path))
    if step == "host":
        case.files.remove("/etc/fil-one/bao-token")
    _, error = case.run(provision_platform, reader=Answers(root=""))
    assert error == "no root token given"
    assert not tokens, "provisions nothing"


def test_provision_platform_keygen_missing(case, tokens):
    case.files.chmod(f"{SCRIPTS}/keygen.py", 0o644)
    _, error = case.run(provision_platform, reader=Answers())
    assert error == "scripts/host/keygen.py is missing or not executable in /opt/fil-one"
    assert case.runner.scripts == ["provision-backups.py", "install-tools.py"]


def test_provision_platform_script_fails(case, tokens):
    case.runner.failing.add("provision-backups.py")
    _, error = case.run(provision_platform, reader=Answers())
    assert error == "provision-backups.py failed (exit 3)"
    assert not tokens, "stops before the region key"


# --- provision-backups ------------------------------------------------------------


def unwrapped(**data: object) -> Result:
    return Result(0, json.dumps({"data": {**BACKUP, **data}}) + "\n200")


def test_provision_backups_help_and_unknown_option(case):
    status, error = case.run(provision_backups, "--help")
    assert status == 0 and error is None
    assert case.stdout == provision_backups.__doc__, "--help prints the header"
    assert not case.runner.calls, "and runs nothing"
    _, error = case.run(provision_backups, "--replace", "--bogus")
    assert error == "unknown option: --bogus"


def test_provision_backups_no_backups(tmp_path):
    case = Case(str(tmp_path), node_env=NODE_ENV.replace("BACKUPS=true", "BACKUPS=false"))
    status, error = case.run(provision_backups, reader=no_reader)
    assert error is None and status == 0
    assert case.stdout == (
        f"  {NODE_DIR}/node.env sets FILONE_TAKES_BACKUPS=false,\n"
        "  so this node takes no backups and needs no backup key\n"
    )
    assert not case.runner.calls


def test_provision_backups_sealed(case):
    case.runner.sealed = True
    _, error = case.run(provision_backups, reader=no_reader)
    assert error == "OpenBao is sealed; run provision-platform.py first"


def test_provision_backups_stores_the_key(case):
    case.runner.curl_unwrap = unwrapped()
    reader = Answers()
    status, error = case.run(provision_backups, reader=reader)
    assert error is None and status == 0
    assert reader.prompts == ["backup-key wrapping token: "]
    curl = next(c for c in case.runner.named("curl") if c.has("@-"))
    assert curl.input == "X-Vault-Token: wrap.backup\n", "sends the token on stdin"
    assert case.runner.store["backup-target"] == BACKUP, "stores all five fields"
    assert "secret/KEY+1" not in case.out, "never prints the secret"
    assert case.runner.scripts == ["check-backup-target.py", "snapshot-openbao.py"]
    assert case.runner.ran("systemctl enable --now filone-openbao-snapshot.timer")
    assert case.stdout.endswith(
        "  backup-target#access_key_id,secret_access_key,bucket,key_prefix,aws_region written\n"
        "  stored access key AKIATEST for s3://filone-backups/test-1/ in us-east-2\n"
        "  installed filone-reconcile.timer\n"
        "  filone-openbao-snapshot.timer enabled\n"
    )


def test_provision_backups_already_stored(case):
    case.runner.store["backup-target"] = dict(BACKUP)
    status, error = case.run(provision_backups, reader=no_reader)
    assert error is None and status == 0
    assert case.stdout.startswith(
        "  backup key already stored: access key AKIATEST\n"
        "  run with --replace after central reissues it\n"
    )
    assert case.runner.scripts == ["check-backup-target.py", "snapshot-openbao.py"]


def test_provision_backups_replace(case):
    case.runner.store["backup-target"] = dict(BACKUP)
    case.runner.curl_unwrap = unwrapped(access_key_id="AKIANEW")
    status, error = case.run(provision_backups, "--replace", reader=Answers())
    assert error is None and status == 0
    assert case.runner.store["backup-target"]["access_key_id"] == "AKIANEW", "overwrites the key"
    assert "  stored access key AKIANEW for" in case.stdout


def test_provision_backups_no_token(case):
    _, error = case.run(provision_backups, reader=Answers(backup=""))
    assert error == "no wrapping token given"
    assert not case.runner.named("curl")


NOTHING_STORED = (
    "nothing was stored, for the reason above. The wrapping token is spent and\n"
    "       the key it carried is live in IAM, so ask central to re-mint the region it\n"
    "       was minted for with MINT_ARGS=--reissue-backup-key, which deletes it."
)


@pytest.mark.parametrize(
    ("response", "reason"),
    [
        (unwrapped(bucket="", aws_region=None), "the unwrapped response lacks bucket, aws_region"),
        (
            unwrapped(key_prefix="other-2/"),
            "central minted the key for key prefix other-2/, but this node is test-1 and writes"
            " only under test-1/",
        ),
        (
            unwrapped(bucket="Bad_Bucket"),
            "central sent a bucket name S3 does not accept: Bad_Bucket",
        ),
        (unwrapped(aws_region="useast2"), "central sent an AWS region that is not one: useast2"),
        (Result(0, "not json\n200"), "JSONDecodeError: "),
        (Result(0, "[1]\n200"), "AttributeError: "),
    ],
    ids=["missing fields", "key prefix", "bucket", "aws region", "not json", "not an object"],
)
def test_provision_backups_refuses_response(case, response, reason):
    case.runner.curl_unwrap = response
    _, error = case.run(provision_backups, reader=Answers())
    assert error == NOTHING_STORED
    assert reason in case.output.stderr.getvalue(), "says why"
    assert "backup-target" not in case.runner.store, "stores nothing"
    assert not case.runner.scripts


def test_provision_backups_check_fails(case):
    case.runner.store["backup-target"] = dict(BACKUP)
    case.runner.failing.add("check-backup-target.py")
    _, error = case.run(provision_backups, reader=no_reader)
    assert error == "check-backup-target.py failed (exit 3)"
    assert case.runner.scripts == ["check-backup-target.py"], "takes no snapshot"
    assert not case.runner.ran_matching("systemctl enable")


def test_provision_backups_timer_fails(case):
    case.runner.store["backup-target"] = dict(BACKUP)
    case.runner.failing.add("systemctl enable")
    _, error = case.run(provision_backups, reader=no_reader)
    assert error == "could not enable filone-openbao-snapshot.timer"


# --- From lib.test.sh and proof-set-guard.test.sh -----------------------------------

SOURCES = HOST / "filone"


def line_of(path: Path, pattern: str) -> int | None:
    for number, line in enumerate(path.read_text().split("\n"), 1):
        if re.search(pattern, line):
            return number
    return None


def test_provision_apps_checks_inputs_before_asking():
    """lib.test.sh: provision-apps.sh checks the apps' inputs before it asks for anything."""
    source = SOURCES / "scripts/provision_apps.py"
    check = line_of(source, r"^    node\.require_apps_inputs\(n\)$")
    first = line_of(source, r"^    # --- 1\. ")
    assert check is not None and first is not None and check < first, (
        "checks the apps' inputs before it asks for anything"
    )


def test_provision_platform_leaves_apps_inputs_alone():
    """lib.test.sh: provision-platform.sh leaves the apps' inputs and secrets to provision-apps."""
    source = (SOURCES / "scripts/provision_platform.py").read_text()
    assert not re.search(r"require_apps_inputs|piri_s3_|chain_rpc_token", source), (
        "leaves the apps' inputs and secrets to provision-apps.py"
    )


def test_provision_apps_writes_markers_before_deploy():
    """proof-set-guard.test.sh: provision-apps.sh writes the markers before its deploy."""
    source = SOURCES / "scripts/provision_apps.py"
    markers = line_of(source, r"^    lib\.write_new_proof_set_markers\(")
    deploy = line_of(source, r"^    if piri_needs_init\(n, piris\):$")
    assert markers is not None and deploy is not None and markers < deploy, (
        "writes the markers before its deploy"
    )


def test_provision_apps_only_writer_of_markers():
    """proof-set-guard.test.sh: provision-apps.sh is the only host script that writes them."""
    sources = [*SOURCES.rglob("*.py"), *HOST.glob("*.py")]
    writers = sorted(
        str(path.relative_to(HOST))
        for path in sources
        if re.search(r"write_new_proof_set_markers|allow-new-proof-set", path.read_text())
    )
    assert writers == ["filone/lib.py", "filone/scripts/provision_apps.py"], (
        "is the only host script that writes them"
    )
