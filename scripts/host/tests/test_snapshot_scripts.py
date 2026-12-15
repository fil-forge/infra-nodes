"""snapshot-openbao.py, check-backup-target.py and verify-openbao-snapshot.py.

None of the three had a bash test of their own, and no other bash test ran
them. These run each in process against a FakeRunner that plays the node's
OpenBao, the throwaway verify container, and S3 behind curl: the main path of
each, and every message it stops with.
"""

from __future__ import annotations

import fcntl
import json
import os

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone import openbao
from filone.scripts import check_backup_target, snapshot_openbao, verify_openbao_snapshot
from filone.system import Die, Result

CHECKOUT = "/opt/fil-one"
NODE_DIR = f"{CHECKOUT}/nodes/testnode"
STATE = "/mnt/fil-one/control/state"
PENDING = f"{STATE}/openbao-snapshot-pending"
CLAIMED = f"{STATE}/openbao-snapshot-claimed"
PROM = f"{STATE}/metrics/openbao-snapshot.prom"
LOCK = "/run/fil-one/openbao-snapshot.lock"
# FakeClock's start, 1_700_000_000.
STAMP = "20231114T221320Z"
SNAP = f"/run/fil-one/bao/raft-{STAMP}.snap"
KEY_ID = "AKIATESTKEY"
SECRET = "s3cr3t/Key+="
ROOT = "s.snapshot-root"
VERIFY = "filone-openbao-verify"

NODE_ENV = "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=true\n"


def s3_answer(status: str, code: str = "", message: str = "") -> Result:
    body = f"<Error><Code>{code}</Code><Message>{message}</Message></Error>" if code else ""
    return Result(0, f"{body}\n{status}")


class Runner(FakeRunner):
    """The node's OpenBao, the verify container, compose and S3.

    store is the node's OpenBao and snapshot_store the restored snapshot's,
    path -> field -> value; the latter answers only ROOT. snapshot_save is ok,
    refused or empty. s3 is curl's answer. on_put runs during the upload.
    """

    def __init__(self, files: MountedFiles) -> None:
        super().__init__()
        self.files = files
        self.unsealed = True
        self.store: dict[str, dict[str, str]] = {
            "backup-target": {
                "bucket": "backups-bucket",
                "key_prefix": "test-1/",
                "aws_region": "eu-central-1",
                "access_key_id": KEY_ID,
                "secret_access_key": SECRET,
            },
            "piri-0": {"did": "did:key:piri0"},
            "piri-1": {"did": "did:key:piri1"},
            "ingot": {"did": "did:key:ingot"},
        }
        self.snapshot_store: dict[str, dict[str, str]] = {
            "piri-0": {"did": "did:key:piri0"},
            "piri-1": {"did": "did:key:piri1"},
            "ingot": {"did": "did:key:ingot"},
        }
        self.snapshot_save = "ok"
        self.s3 = s3_answer("200")
        self.on_put = None
        self.uploaded: bytes | None = None
        self.verify_exists = False
        self.run_fails = False
        self.verify_initialised = False
        self.lookup_broken = False
        self.seal_env: tuple[bytes, int | None] | None = None

    def cmd_curl(self, call: Call) -> Result:
        upload = call.argv[call.argv.index("--upload-file") + 1]
        with open(upload, "rb") as handle:
            self.uploaded = handle.read()
        if self.on_put is not None:
            self.on_put()
        return self.s3

    def cmd_docker(self, call: Call) -> Result | int | str:
        args = call.argv[1:]
        if args[0] == "compose":
            return "ipfs\npiri-1\npiri-0\ningot\n"
        if args[0] == "inspect":
            if self.verify_exists:
                return 0
            return Result(1, "", f"Error: No such container: {args[-1]}\n")
        if args[0] == "run":
            env_file = args[args.index("--env-file") + 1]
            with open(env_file, "rb") as handle:
                self.seal_env = (handle.read(), os.stat(env_file).st_mode & 0o777)
            return 1 if self.run_fails else 0
        if args[0] in ("rm", "restart"):
            return 0
        assert args[0] == "exec", args
        at = args.index("bao")
        container, bao = args[at - 1], args[at + 1 :]
        token = call.env.get("BAO_TOKEN") if "BAO_TOKEN" in args else None
        if container == "filone-openbao":
            return self.node_bao(bao)
        return self.verify_bao(bao, token)

    def node_bao(self, bao: tuple[str, ...]) -> Result | int:
        if bao[0] == "status":
            return 0 if self.unsealed else 2
        if bao[:2] == ("kv", "get"):
            return kv_get(self.store, bao)
        assert bao[:4] == ("operator", "raft", "snapshot", "save"), bao
        if self.snapshot_save == "refused":
            return Result(2, "", "Code: 403. permission denied\n")
        name = os.path.basename(bao[4])
        self.files.write(
            f"/run/fil-one/bao/{name}", "" if self.snapshot_save == "empty" else "RAFT"
        )
        return 0

    def verify_bao(self, bao: tuple[str, ...], token: str | None) -> Result | int:
        if bao[0] == "status":
            if "-format=json" in bao:
                return Result(2, json.dumps({"initialized": self.verify_initialised}))
            return 0
        if bao[:2] == ("operator", "init"):
            return Result(0, json.dumps({"root_token": "s.throwaway"}))
        if bao[:4] == ("operator", "raft", "snapshot", "restore"):
            return 0
        if bao[:2] == ("token", "lookup"):
            if token == ROOT:
                return Result(2, "Error: connection refused\n") if self.lookup_broken else 0
            return Result(2, "Error looking up token: Code: 403. Errors:\n* permission denied\n")
        assert bao[:2] == ("kv", "get"), bao
        return kv_get(self.snapshot_store if token == ROOT else {}, bao)


def kv_get(store: dict[str, dict[str, str]], bao: tuple[str, ...]) -> Result:
    field = next(a for a in bao if a.startswith("-field="))[len("-field=") :]
    value = store.get(bao[-1], {}).get(field)
    if value is None:
        return Result(2, "", "No value found\n")
    return Result(0, f"{value}\n")


class Case:
    def __init__(self, root: str, node_env: str = NODE_ENV) -> None:
        self.files = MountedFiles(root)
        write_node(self.files, node_env=node_env)
        self.files.make_dirs("/run/fil-one/bao")
        self.files.make_dirs("/tmp")
        self.files.make_dirs(f"{STATE}/metrics")
        self.files.make_dirs(f"{NODE_DIR}/platform/config/openbao")
        self.files.write("/etc/fil-one/bao-token", "s.hosttoken\n", 0o400)
        self.files.write("/etc/fil-one/seal-token", "s.sealtoken\n", 0o400)
        self.files.write(f"{NODE_DIR}/platform/versions.env", "OPENBAO_IMAGE=openbao:2.4\n")
        self.runner = Runner(self.files)
        self.h, self.output = make_host(
            root, runner=self.runner, files=self.files, env={"PATH": "/usr/bin:/bin"}
        )
        self.status: int | None = None
        self.error: str | None = None

    def run(self, main, *argv: str) -> None:
        try:
            self.status = main(self.h, list(argv))
        except Die as error:
            self.error = error.message

    @property
    def out(self) -> str:
        return self.output.getvalue()

    def exists(self, path: str) -> bool:
        return self.files.exists(path)

    def no_secret_in_argv(self) -> bool:
        return not any(SECRET in a or ROOT in a for c in self.runner.calls for a in c.argv)


@pytest.fixture
def case(tmp_path):
    return Case(str(tmp_path))


# --- snapshot-openbao --------------------------------------------------------------


def test_snapshot_help_and_unknown_option(case):
    case.run(snapshot_openbao.main, "--help")
    assert case.status == 0, "--help exits 0"
    assert "Usage:\n  scripts/host/snapshot-openbao.py\n" in case.out, "--help prints the usage"
    case.run(snapshot_openbao.main, "--now")
    assert case.error == "unknown option: --now", "refuses an unknown option"


def test_snapshot_uploads_and_stamps(case):
    case.files.touch(PENDING)
    case.run(snapshot_openbao.main)
    assert (case.status, case.error) == (0, None), "succeeds"
    assert case.out == (
        "=== OpenBao snapshot (testnode) ===\n"
        f"  uploading 4 bytes to s3://backups-bucket/test-1/openbao/{STAMP}.snap\n"
        "=== snapshot uploaded ===\n"
    ), "says what it uploads"
    assert case.files.read_text(PROM) == (
        "# HELP openbao_snapshot_last_success_timestamp Unix time of the last OpenBao raft"
        " snapshot uploaded to the backup target.\n"
        "# TYPE openbao_snapshot_last_success_timestamp gauge\n"
        "openbao_snapshot_last_success_timestamp 1700000000\n"
    ), "stamps the success metric"
    assert case.files.mode(PROM) == 0o644, "the metric is world-readable"
    assert not case.exists(PENDING) and not case.exists(CLAIMED), "clears the marker"
    assert not case.exists(SNAP), "removes the snapshot from the socket directory"
    assert case.runner.uploaded == b"RAFT", "uploads the snapshot"
    assert case.runner.ran(
        f"docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao bao"
        f" operator raft snapshot save /openbao/logs/raft-{STAMP}.snap"
    ), "saves the snapshot into the container's logs directory"
    curl = case.runner.named("curl")[0]
    assert curl.input == f'user = "{KEY_ID}:{SECRET}"\n', "the key pair goes in on stdin"
    assert curl.argv[-1] == (
        f"https://backups-bucket.s3.eu-central-1.amazonaws.com/test-1/openbao/{STAMP}.snap"
    ), "puts to the target's key"
    assert curl.has("Content-Type: application/octet-stream"), "as a binary"
    assert case.no_secret_in_argv(), "the secret key is in no argv"
    assert case.h.locks.held == {}, "releases the lock"


def test_snapshot_keeps_a_marker_set_during_the_upload(case):
    case.files.touch(PENDING)
    case.runner.on_put = lambda: case.files.touch(PENDING)
    case.run(snapshot_openbao.main)
    assert case.status == 0, "succeeds"
    assert case.exists(PENDING), "a write during the upload leaves its marker for the next run"
    assert not case.exists(CLAIMED), "removes only the claim it took"


def test_snapshot_on_a_node_that_takes_no_backups(tmp_path):
    case = Case(str(tmp_path), NODE_ENV.replace("BACKUPS=true", "BACKUPS=false"))
    case.run(snapshot_openbao.main)
    assert (case.status, case.error) == (0, None), "exits 0"
    assert case.out == (
        f"  {NODE_DIR}/node.env sets FILONE_TAKES_BACKUPS=false; no snapshot taken\n"
    ), "says why"
    assert not case.exists(PENDING), "sets no marker"
    assert case.runner.calls == [], "runs nothing"


def test_snapshot_waits_for_the_lock_and_gives_up(case, monkeypatch):
    monkeypatch.setattr(snapshot_openbao, "SNAPSHOT_LOCK_WAIT", 1)
    case.files.make_dirs("/run/fil-one")
    fd = os.open(case.files.path(LOCK), os.O_WRONLY | os.O_CREAT, 0o644)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        case.run(snapshot_openbao.main)
    finally:
        os.close(fd)
    assert case.error == (
        "another OpenBao snapshot has run for over 1s.\n"
        f"       'fuser -v {LOCK}' names the process holding it."
    ), "names the lock and how long it waited"
    assert case.exists(PENDING), "sets the marker for a retry"
    assert case.runner.calls == [], "reads nothing from OpenBao"


def test_snapshot_of_a_sealed_openbao(case):
    case.runner.unsealed = False
    case.run(snapshot_openbao.main)
    assert case.error == (
        "OpenBao is sealed, so there is nothing to snapshot.\n"
        "       'docker logs filone-openbao' says why."
    ), "refuses a sealed OpenBao"
    assert case.exists(PENDING), "sets the marker for a retry"
    assert case.h.locks.held == {}, "releases the lock"


def test_snapshot_refused_by_openbao(case):
    case.files.touch(PENDING)
    case.runner.snapshot_save = "refused"
    case.run(snapshot_openbao.main)
    assert case.error == (
        "OpenBao refused the snapshot. A host token minted before snapshots existed\n"
        "       holds the filone-deploy policy, which does not allow it: run\n"
        "       scripts/host/provision-host-token.py with the root token from 1Password."
    ), "points at the host token"
    assert case.exists(PENDING), "puts the marker back"
    assert case.exists(CLAIMED), "leaves the claim for the next run to take over"
    assert not case.runner.named("curl"), "uploads nothing"


def test_snapshot_that_comes_out_empty(case):
    case.runner.snapshot_save = "empty"
    case.run(snapshot_openbao.main)
    assert case.error == f"OpenBao reported a snapshot, but {SNAP} is empty or missing", (
        "refuses an empty snapshot"
    )
    assert not case.exists(SNAP), "removes it"
    assert case.exists(PENDING), "sets the marker"


def test_snapshot_with_a_deleted_key(case):
    case.runner.s3 = s3_answer("403", "InvalidAccessKeyId", "The key does not exist.")
    case.run(snapshot_openbao.main)
    assert case.error == (
        f"S3 does not know access key {KEY_ID}: InvalidAccessKeyId: The key does not exist.\n"
        "       Central deleted it, most likely by reissuing the backup key: claim the new\n"
        "       one with scripts/host/provision-backups.py --replace."
    ), "says to claim the reissued key"
    assert not case.exists(SNAP), "removes the snapshot"
    assert case.exists(PENDING), "sets the marker"
    assert not case.exists(PROM), "stamps no success"


def test_snapshot_put_answered_with_an_error(case):
    case.runner.s3 = s3_answer("500")
    case.run(snapshot_openbao.main)
    assert case.error == (
        "S3 answered HTTP 500 (no error code) to the put to\n"
        f"       s3://backups-bucket/test-1/openbao/{STAMP}.snap."
        " scripts/host/check-backup-target.py tests\n"
        "       the key and the target on their own."
    ), "names the status and the check script"
    assert case.exists(PENDING), "sets the marker"


# --- check-backup-target -----------------------------------------------------------


def test_check_help_and_unknown_option(case):
    case.run(check_backup_target.main, "-h")
    assert case.status == 0, "-h exits 0"
    assert "scripts/host/check-backup-target.py\n" in case.out, "-h prints the usage"
    case.run(check_backup_target.main, "x")
    assert case.error == "unknown option: x", "refuses an unknown option"


def test_check_puts_a_small_object(case):
    case.run(check_backup_target.main)
    assert (case.status, case.error) == (0, None), "succeeds"
    assert case.out == (
        f"  putting s3://backups-bucket/test-1/provisioning-check/{STAMP} in eu-central-1"
        f" with access key {KEY_ID}\n"
        "  the backup key can write to its target\n"
    ), "says what it puts and that it worked"
    assert case.runner.uploaded == f"provisioning check from testnode at {STAMP}".encode(), (
        "the body names the node and the time"
    )
    curl = case.runner.named("curl")[0]
    assert curl.has("Content-Type: text/plain"), "as text"
    assert curl.input == f'user = "{KEY_ID}:{SECRET}"\n', "the key pair goes in on stdin"
    assert case.no_secret_in_argv(), "the secret key is in no argv"
    assert case.files.listdir("/tmp") == [], "removes the body file"


def test_check_on_a_node_that_takes_no_backups(tmp_path):
    case = Case(str(tmp_path), NODE_ENV.replace("BACKUPS=true", "BACKUPS=false"))
    case.run(check_backup_target.main)
    assert case.error == (
        f"{NODE_DIR}/node.env sets FILONE_TAKES_BACKUPS=false, so this node has\n"
        "       no backup target to check"
    ), "refuses"


def test_check_with_a_sealed_openbao(case):
    case.runner.unsealed = False
    case.run(check_backup_target.main)
    assert case.error == "OpenBao is sealed; run provision-platform.py first", "refuses"


@pytest.mark.parametrize(
    ("answer", "message"),
    [
        (
            s3_answer("403", "InvalidAccessKeyId", "No such key."),
            f"S3 does not know access key {KEY_ID}: InvalidAccessKeyId: No such key.\n"
            "       Central deleted it, most likely by reissuing the backup key: claim the new\n"
            "       one with scripts/host/provision-backups.py --replace.",
        ),
        (
            s3_answer("403", "AccessDenied", "Access Denied"),
            "S3 refused the put (HTTP 403, AccessDenied: Access Denied).\n"
            "       Central's writer for test-1 cannot write"
            f" s3://backups-bucket/test-1/provisioning-check/{STAMP}.\n"
            "       Check the writer's policy with scripts/check-appliance-backup-access.sh in\n"
            "       infra-central.",
        ),
        (
            s3_answer("403"),
            "S3 refused the put (HTTP 403, no error code).\n"
            "       Central's writer for test-1 cannot write"
            f" s3://backups-bucket/test-1/provisioning-check/{STAMP}.\n"
            "       Check the writer's policy with scripts/check-appliance-backup-access.sh in\n"
            "       infra-central.",
        ),
        (
            s3_answer("400", "BadDigest", "The Content-MD5 you specified did not match."),
            "S3 answered HTTP 400 (BadDigest: The Content-MD5 you specified did not match.)"
            " to the put to\n"
            f"       s3://backups-bucket/test-1/provisioning-check/{STAMP}",
        ),
    ],
    ids=["deleted-key", "access-denied", "403-no-code", "other-status"],
)
def test_check_refused_puts(case, answer, message):
    case.runner.s3 = answer
    case.run(check_backup_target.main)
    assert case.error == message, "says what the answer means"
    assert case.files.listdir("/tmp") == [], "removes the body file"


# --- verify-openbao-snapshot -------------------------------------------------------


SNAPSHOT = "/root/raft.snap"


@pytest.fixture
def vcase(case, monkeypatch):
    case.files.make_dirs("/root")
    case.files.write(SNAPSHOT, "RAFT")
    case.h.env["BAO_TOKEN"] = "s.inherited"
    case.token = ROOT
    monkeypatch.setattr(openbao, "read_secret", lambda h, prompt: case.token)
    return case


def scratch_dirs(case: Case) -> list[str]:
    return [d for d in case.files.listdir("/run/fil-one") if d.startswith("openbao-verify.")]


def cleaned_up(case: Case) -> bool:
    return case.runner.ran(f"docker rm -f {VERIFY}") and scratch_dirs(case) == []


def test_verify_usage_and_help(case):
    case.run(verify_openbao_snapshot.main)
    assert case.error == "usage: verify-openbao-snapshot.py <snapshot file>", "names the .py"
    case.run(verify_openbao_snapshot.main, "--help")
    assert case.status == 0, "--help exits 0"
    assert "scripts/host/verify-openbao-snapshot.py <snapshot file>\n" in case.out, "usage"


def test_verify_a_good_snapshot(vcase):
    case = vcase
    case.run(verify_openbao_snapshot.main, SNAPSHOT)
    assert (case.status, case.error) == (0, None), "passes"
    assert case.out == (
        "=== verify OpenBao snapshot (testnode) ===\n"
        f"[1/3] Starting {VERIFY} from openbao:2.4\n"
        f"[2/3] Restoring {SNAPSHOT}\n"
        "  restored and unsealed\n"
        "[3/3] Comparing identities with the node's OpenBao\n"
        "  paste the root token from 1Password (not echoed):\n"
        "\n"
        "  piri-0: did:key:piri0\n"
        "  piri-1: did:key:piri1\n"
        "  ingot: did:key:ingot\n"
        "=== the snapshot restores, unseals and holds the node's identities ===\n"
    ), "compares every Piri and Ingot"
    run = case.runner.named("docker")
    start = next(c for c in run if c.argv[1] == "run")
    scratch = start.argv[start.argv.index("--env-file") + 1].removesuffix("/seal.env")
    assert start.argv[1:] == (
        "run", "-d", "--name", VERIFY, "--user", "0:0",
        "--env-file", f"{scratch}/seal.env",
        "--volume", case.files.path(f"{NODE_DIR}/platform/config/openbao/bao.hcl")
        + ":/etc/openbao/bao.hcl:ro",
        "--volume", f"{scratch}/file:/openbao/file",
        "--volume", f"{scratch}/logs:/openbao/logs",
        "--memory", "512m", "--cpus", "1",
        "openbao:2.4", "server", "-config=/etc/openbao/bao.hcl",
    ), "starts the throwaway container on a scratch directory"  # fmt: skip
    assert scratch.startswith(case.files.path("/run/fil-one/openbao-verify.")), "under /run"
    assert case.runner.seal_env == (b"VAULT_TRANSIT_SEAL_TOKEN=s.sealtoken\n", 0o400), (
        "hands the seal token over in a 0400 env file"
    )
    assert not any("s.sealtoken" in a for c in run for a in c.argv), "no seal token in argv"
    assert case.no_secret_in_argv(), "no root token in argv"
    assert case.runner.ran(
        "docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN"
        f" {VERIFY} bao operator raft snapshot restore -force /openbao/logs/verify.snap"
    ), "restores the copy in the scratch logs directory"
    node_reads = [c for c in run if c.has("filone-openbao", "kv")]
    assert all(c.env["BAO_TOKEN"] == "s.hosttoken" for c in node_reads), (
        "reads the node's OpenBao with the host token, not an inherited BAO_TOKEN"
    )
    assert cleaned_up(case), "removes the container and the scratch directory"


def test_verify_reports_mismatched_and_missing_identities(vcase):
    case = vcase
    case.runner.snapshot_store["piri-1"]["did"] = "did:key:other"
    del case.runner.snapshot_store["ingot"]
    del case.runner.store["piri-0"]
    case.run(verify_openbao_snapshot.main, SNAPSHOT)
    assert "  piri-0: the node's OpenBao holds no DID for it; skipped\n" in case.out, "skips"
    assert (
        "  piri-1: MISMATCH. The node holds did:key:piri1, the snapshot did:key:other\n" in case.out
    ), "reports the mismatch"
    assert "  ingot: MISSING from the snapshot. A restore would lose this identity.\n" in (
        case.out
    ), "reports the missing identity"
    assert case.error == "1 identities in the snapshot differ from the node's", (
        "a mismatch fails the check first"
    )
    assert cleaned_up(case), "cleans up after a failed check"


def test_verify_reports_missing_identities(vcase):
    case = vcase
    del case.runner.snapshot_store["ingot"]
    case.run(verify_openbao_snapshot.main, SNAPSHOT)
    assert case.error == (
        "the snapshot restores and unseals, but lacks 1 of the node's identities"
    ), "a missing identity fails the check"


@pytest.mark.parametrize(
    ("setup", "message"),
    [
        (
            lambda c: c.files.write(SNAPSHOT, ""),
            f"{SNAPSHOT} is missing or empty",
        ),
        (
            lambda c: c.files.remove("/etc/fil-one/seal-token"),
            "no seal token at /etc/fil-one/seal-token",
        ),
        (
            lambda c: setattr(c.runner, "unsealed", False),
            "the node's OpenBao is sealed, and this check compares the snapshot against it",
        ),
        (
            lambda c: c.files.write(f"{NODE_DIR}/platform/versions.env", "POSTGRES_IMAGE=pg\n"),
            f"no OPENBAO_IMAGE in {NODE_DIR}/platform/versions.env",
        ),
        (
            lambda c: setattr(c.runner, "verify_exists", True),
            f"{VERIFY} already exists. Another check is running, or one was killed\n"
            f"       before it could clean up; 'docker rm -f {VERIFY}' removes it.",
        ),
    ],
    ids=["no-snapshot", "no-seal-token", "sealed", "no-image", "container-exists"],
)
def test_verify_refuses_before_starting(vcase, setup, message):
    case = vcase
    setup(case)
    case.run(verify_openbao_snapshot.main, SNAPSHOT)
    assert case.error == message, "says why"
    assert not any(c.argv[1] == "run" for c in case.runner.named("docker")), "starts nothing"
    assert scratch_dirs(case) == [], "leaves no scratch directory"


@pytest.mark.parametrize(
    ("setup", "message"),
    [
        (
            lambda c: setattr(c.runner, "run_fails", True),
            f"could not start {VERIFY}",
        ),
        (
            lambda c: setattr(c.runner, "verify_initialised", True),
            f"{VERIFY} came up initialised on an empty scratch directory",
        ),
        (
            lambda c: setattr(c, "token", ""),
            "no root token given",
        ),
        (
            lambda c: setattr(c, "token", "s.wrong"),
            "the restored store rejects that root token. It takes the root token that\n"
            "       was valid when the snapshot was taken. A snapshot older than a rotation of\n"
            "       the root token takes the earlier one, which 1Password keeps in an item of\n"
            "       its own; docs/runbook/replace-openbao-root-token.md says which.",
        ),
        (
            lambda c: setattr(c.runner, "lookup_broken", True),
            f"could not ask the restored store about the root token; 'docker logs {VERIFY}'\n"
            "       may say why, until this script exits and removes it.",
        ),
    ],
    ids=["run-fails", "initialised", "no-token", "wrong-token", "lookup-broken"],
)
def test_verify_failures_clean_up(vcase, setup, message):
    case = vcase
    setup(case)
    case.run(verify_openbao_snapshot.main, SNAPSHOT)
    assert case.error == message, "says why"
    assert cleaned_up(case), "removes the container and the scratch directory"
