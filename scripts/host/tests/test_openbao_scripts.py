"""The thin OpenBao scripts: provision-host-token.py, provision-regionkey.py,
renew-seal-token.py, regenerate-root-token.py, store-hilt-proof.py and
openbao-restore-cleanup.py.

None had a bash test of its own, and no bash test ran or read them. These run
each in process against BaoRunner, which plays docker exec ... bao, systemctl
and curl, and cover each script's main path and every refusal it makes.
"""

from __future__ import annotations

import io

import pytest
from fakes import Call, FakeRunner, make_host, write_node

from filone.scripts import (
    openbao_restore_cleanup,
    provision_host_token,
    provision_regionkey,
    regenerate_root_token,
    renew_seal_token,
    store_hilt_proof,
)
from filone.system import Die, Files, Result

HOST_TOKEN = "s.hosttoken"
ROOT_TOKEN = "s.roottoken"
CONTROL = "/mnt/fil-one/control"
PENDING = f"{CONTROL}/state/openbao-snapshot-pending"
NODE_ENV = (
    "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=true\n"
    "INGOT_DID=did:web:s3.test\n"
)
BAO_HCL = """listener "tcp" {
  address = "127.0.0.1:8200"
}
seal "transit" {
  address    = "https://central.example:8200"
  key_name   = "x"
}
"""


class BaoRunner(FakeRunner):
    """docker exec ... bao, systemctl and curl.

    sealed: bao status exits 2. store: the KV mount, path to fields.
    generate: the answers to `operator generate-root <first argument>`.
    """

    def __init__(self) -> None:
        super().__init__()
        self.sealed = False
        self.store: dict[str, dict[str, str]] = {"ingot": {"did": "did:key:z6Mk"}}
        self.kv_write_fails = False
        self.generate: dict[str, Result | str | int] = {
            "-status": '{"started": false, "progress": 0}\n',
            "-generate-otp": "otp123\n",
            "-init": '{"nonce": "nonce-1", "started": true}\n',
            "-nonce": '{"complete": true, "encoded_token": "ENCODED"}\n',
            "-decode": "s.newroot\n",
            "-cancel": 0,
        }
        self.curl = Result(0, '{"auth":{"lease_duration":259200}}\n200')

    def bao_calls(self, *words: str) -> list[Call]:
        return [c for c in self.named("docker") if c.has("bao", *words)]

    def cmd_docker(self, call: Call) -> Result | str | int | None:
        argv = call.argv
        assert argv[1] == "exec", argv
        args = list(argv[argv.index("bao") + 1 :])
        if args[0] == "status":
            return 2 if self.sealed else 0
        if args[:2] == ["token", "create"]:
            return "s.newtoken\n" if "-policy=filone-host" in args else "s.region\n"
        if args[:2] == ["operator", "generate-root"]:
            flag = args[2].split("=")[0]
            return self.generate[flag]
        if args[0] == "kv":
            return self.kv(call, args[1], [a for a in args[2:] if not a.startswith("-mount=")])
        if args[0] == "read":
            return 2
        if args[:2] == ["policy", "read"]:
            return 2
        return None

    def kv(self, call: Call, verb: str, args: list[str]) -> Result | str | int:
        if verb == "get":
            field = next((a[len("-field=") :] for a in args if a.startswith("-field=")), None)
            path = args[-1]
            if path not in self.store:
                return Result(2, "", f"No value found at filone/data/{path}\n")
            if field is None:
                return "data\n"
            if field not in self.store[path]:
                return Result(1, "", f'Field "{field}" not present in secret\n')
            return self.store[path][field] + "\n"
        if self.kv_write_fails:
            return Result(2, "", "Error writing data\n")
        path, data = args[0], args[1]
        name = data.split("=", 1)[0]
        self.store.setdefault(path, {})[name] = (call.input or "").removesuffix("\n")
        return 0

    def cmd_systemctl(self, call: Call) -> int:
        return 0

    def cmd_curl(self, call: Call) -> Result:
        return self.curl


class Case:
    def __init__(self, root: str, node_env: str = NODE_ENV) -> None:
        self.runner = BaoRunner()
        self.h, self.output = make_host(root, runner=self.runner)
        self.files: Files = self.h.files
        write_node(self.files, node_env=node_env)
        self.files.write("/etc/fil-one/bao-token", f"{HOST_TOKEN}\n", 0o400)
        self.files.make_dirs(f"{CONTROL}/openbao/raft")
        self.files.write(f"{CONTROL}/openbao/raft/raft.db", "log\n")
        directory = "/opt/fil-one/nodes/testnode/platform/config/openbao"
        self.files.make_dirs(directory)
        self.files.write(f"{directory}/bao.hcl", BAO_HCL)
        self.files.make_dirs("/root")
        self.files.make_dirs(f"{CONTROL}/state")

    def run(self, module, *argv: str, **kwargs) -> tuple[int | None, str | None]:
        """main's status and the message of the Die it raised, if any."""
        try:
            return module.main(self.h, list(argv), **kwargs), None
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


class Answer:
    """A reader that answers text, recording the prompts it was given."""

    def __init__(self, text: str) -> None:
        self.text = text
        self.prompts: list[str] = []

    def __call__(self, h, prompt: str) -> str:
        self.prompts.append(prompt)
        return self.text


def no_reader(h, prompt: str) -> str:
    raise AssertionError(f"asked {prompt!r}")


# --- Options shared by four scripts ----------------------------------------------


@pytest.mark.parametrize(
    "module",
    [provision_host_token, regenerate_root_token, openbao_restore_cleanup],
    ids=["provision-host-token", "regenerate-root-token", "openbao-restore-cleanup"],
)
def test_help_and_unknown_option(case, module):
    status, error = case.run(module, "--help")
    assert status == 0 and error is None, "--help succeeds"
    assert case.stdout == module.__doc__, "--help prints the header"
    assert case.stdout.endswith(".py\n"), "and its usage names the .py"
    assert not case.runner.calls, "--help runs nothing"
    status, error = case.run(module, "--bogus")
    assert error == "unknown option: --bogus"


# --- provision-host-token ----------------------------------------------------------


def test_provision_host_token(case):
    case.files.write(PENDING, "")
    reader = Answer(ROOT_TOKEN)
    status, error = case.run(provision_host_token, reader=reader)
    assert error is None and status == 0
    assert reader.prompts == ["root token: "], "asks for the root token"
    create = case.runner.bao_calls("create")[0]
    assert create.env["BAO_TOKEN"] == ROOT_TOKEN, "mints under the root token"
    assert all(ROOT_TOKEN not in c.line for c in case.runner.calls), "never in an argv"
    assert "BAO_TOKEN" not in case.h.env, "the root token is unset afterwards"
    renew = case.runner.bao_calls("renew")[0]
    assert renew.env["BAO_TOKEN"] == "s.newtoken", "renews under the new host token"
    assert case.files.read_text("/etc/fil-one/bao-token") == "s.newtoken\n"
    assert case.h.env.get("FILONE_DEPLOY_LOCK_HELD") == "1", "takes the deploy lock"
    assert case.runner.ran("systemctl start --no-block filone-openbao-snapshot.service")
    assert case.stdout == (
        "=== provision host token (testnode) ===\n"
        "\n"
        "  Paste this node's root token from 1Password. It is not echoed here.\n"
        "\n"
        "  filone-host token stored in /etc/fil-one/bao-token\n"
        "  previous host token revoked\n"
        "  OpenBao changed since its last snapshot; starting one\n"
        "\n"
        "=== host token provisioned ===\n"
    )


def test_provision_host_token_sealed(case):
    case.runner.sealed = True
    _, error = case.run(provision_host_token, reader=no_reader)
    assert error == "OpenBao is sealed; run provision-platform.py first"


def test_provision_host_token_no_token(case):
    _, error = case.run(provision_host_token, reader=Answer(""))
    assert error == "no root token given"
    assert not case.runner.bao_calls("create"), "mints nothing"


# --- provision-regionkey -----------------------------------------------------------


def test_provision_regionkey(case):
    reader = Answer(ROOT_TOKEN)
    status, error = case.run(provision_regionkey, reader=reader)
    assert error is None and status == 0
    create = case.runner.bao_calls("create")[0]
    assert create.env["BAO_TOKEN"] == ROOT_TOKEN, "runs under the root token"
    assert all(ROOT_TOKEN not in c.line for c in case.runner.calls), "never in an argv"
    assert "BAO_TOKEN" not in case.h.env, "the root token is unset afterwards"
    assert case.runner.store["ingot"]["regionkey_token"] == "s.region"
    assert case.runner.ran_matching("systemctl start --no-block filone-openbao-snapshot")
    assert case.stdout == (
        "=== provision region key (testnode) ===\n"
        "  key: region-test-1 in the transit engine of this node's OpenBao\n"
        "\n"
        "  Paste this node's root token from 1Password. It is not echoed here.\n"
        "\n"
        "  transit key region-test-1 created\n"
        "  ingot#regionkey_token written\n"
        "  OpenBao changed since its last snapshot; starting one\n"
        "\n"
        "=== region key provisioned ===\n"
        "Next: deploy-platform.py, which starts OpenBao's unix listener, then\n"
        "deploy-apps.py, which renders the token into Ingot's config.\n"
    )


def test_provision_regionkey_sealed(case):
    case.runner.sealed = True
    _, error = case.run(provision_regionkey, reader=no_reader)
    assert error == "OpenBao is sealed; run provision-platform.py first"


def test_provision_regionkey_no_token(case):
    _, error = case.run(provision_regionkey, reader=Answer(""))
    assert error == "no root token given"
    assert not case.runner.bao_calls("create"), "mints nothing"


# --- renew-seal-token --------------------------------------------------------------


def test_renew_seal_token(case):
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    status, error = case.run(renew_seal_token)
    assert error is None and status == 0
    curl = case.runner.named("curl")[0]
    assert "s.seal" not in curl.line, "the token is not in curl's argv"
    assert curl.input == "X-Vault-Token: s.seal\n", "the header goes in on stdin"
    assert curl.argv[-1] == "https://central.example:8200/v1/auth/token/renew-self"
    assert case.out == "seal token renewed at https://central.example:8200, 259200s remaining\n"


def test_renew_seal_token_unreadable_body(case):
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    case.runner.curl = Result(0, "not json\n200")
    case.run(renew_seal_token)
    assert case.out == "seal token renewed at https://central.example:8200, unknowns remaining\n"


def test_renew_seal_token_missing(case):
    _, error = case.run(renew_seal_token)
    assert error == "no seal token at /etc/fil-one/seal-token"
    assert not case.runner.named("curl")


def test_renew_seal_token_revoked(case):
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    case.runner.curl = Result(0, '{"errors":["permission denied"]}\n403')
    _, error = case.run(renew_seal_token)
    assert error == (
        "central refused to renew the seal token (403). It has been revoked or has expired.\n"
        "       This node cannot unseal after its next restart until an operator mints a new"
        " token."
    )


def test_renew_seal_token_other_status(case):
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    case.runner.curl = Result(0, '{"errors":["oops"]}\n500')
    _, error = case.run(renew_seal_token)
    assert error == 'renewing the seal token failed with HTTP 500: {"errors":["oops"]}'


def test_renew_seal_token_curl_fails(case):
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    case.runner.curl = Result(7, "\n000", "curl: (7) Failed to connect\n")
    status, error = case.run(renew_seal_token)
    assert (status, error) == (7, None), "exits with curl's status and no message of its own"
    assert case.out == "curl: (7) Failed to connect\n", "curl's own message shows"


# --- regenerate-root-token ---------------------------------------------------------


def generate_calls(case: Case) -> list[str]:
    calls = case.runner.bao_calls("generate-root")
    return [c.argv[c.argv.index("generate-root") + 1].split("=")[0] for c in calls]


def test_regenerate_root_token(case):
    reader = Answer("recovery-key")
    status, error = case.run(regenerate_root_token, reader=reader)
    assert error is None and status == 0
    assert reader.prompts == ["recovery key: "]
    calls = case.runner.bao_calls("generate-root")
    assert all(c.env["BAO_TOKEN"] == HOST_TOKEN for c in calls), "runs as the host token"
    assert all("recovery-key" not in c.line for c in case.runner.calls), "key never in argv"
    submit = next(c for c in calls if c.has("-nonce=nonce-1"))
    assert submit.input == "recovery-key", "the key goes in on stdin, without a newline"
    decode = next(c for c in calls if c.has("-decode=-"))
    assert decode.input == "ENCODED" and decode.has("-otp=otp123")
    assert not case.runner.bao_calls("-cancel"), "a completed attempt is not cancelled"
    assert case.files.exists(PENDING), "marks OpenBao written"
    assert case.stdout == (
        "=== regenerate root token (testnode) ===\n"
        "\n"
        "  Paste this node's recovery key. It is not echoed here.\n"
        "\n"
        "\n"
        "  New root token, shown once:\n"
        "\n"
        "s.newroot\n"
        "\n"
        "\n"
        "  Store it in 1Password, replacing the lost one, and at central with the\n"
        "  unchanged recovery key: 'make store-appliance-root-credentials' in\n"
        "  infra-central. Then clear this terminal's scrollback.\n"
        "\n"
        "  OpenBao changed since its last snapshot; starting one\n"
    )


def test_regenerate_root_token_sealed(case):
    case.runner.sealed = True
    _, error = case.run(regenerate_root_token, reader=no_reader)
    assert error == "OpenBao is sealed; root generation needs it unsealed"


def test_regenerate_root_token_no_host_token(case):
    case.files.remove("/etc/fil-one/bao-token")
    _, error = case.run(regenerate_root_token, reader=no_reader)
    assert error == "no host token at /etc/fil-one/bao-token"


def test_regenerate_root_token_status_refused(case):
    case.runner.generate["-status"] = Result(2, "", "Code: 403. permission denied\n")
    _, error = case.run(regenerate_root_token, reader=no_reader)
    assert error == regenerate_root_token.STATUS_REFUSED
    assert error.startswith("could not read the root generation status. A host\n     token")
    assert "provision-host-token.py, which takes" in error
    assert not case.runner.bao_calls("-cancel"), "started nothing, so cancels nothing"


@pytest.mark.parametrize("status", ['{"started": true}\n', "not json\n"])
def test_regenerate_root_token_attempt_in_progress(case, status):
    case.runner.generate["-status"] = status
    _, error = case.run(regenerate_root_token, reader=no_reader)
    assert error == regenerate_root_token.ALREADY_STARTED
    assert error.startswith("a root generation attempt is already in\n     progress")
    assert generate_calls(case) == ["-status"], "neither starts nor cancels an attempt"


def test_regenerate_root_token_no_nonce(case):
    case.runner.generate["-init"] = '{"nonce": ""}\n'
    _, error = case.run(regenerate_root_token, reader=no_reader)
    assert error == "OpenBao started no attempt"
    assert generate_calls(case)[-1] == "-cancel", "cancels the attempt"


def test_regenerate_root_token_init_fails(case):
    case.runner.generate["-init"] = Result(2, "", "Error\n")
    status, error = case.run(regenerate_root_token, reader=no_reader)
    assert (status, error) == (2, None), "exits with -init's status, as set -e did"
    assert generate_calls(case)[-1] == "-cancel", "cancels the attempt -init may have started"


def test_regenerate_root_token_no_key(case):
    _, error = case.run(regenerate_root_token, reader=Answer(""))
    assert error == "no recovery key given"
    assert generate_calls(case) == ["-status", "-generate-otp", "-init", "-cancel"]


def test_regenerate_root_token_wrong_key(case):
    case.runner.generate["-nonce"] = '{"complete": false, "progress": 1}\n'
    _, error = case.run(regenerate_root_token, reader=Answer("wrong"))
    assert error == "OpenBao returned no token; check that the key is this node's recovery key"
    assert generate_calls(case)[-1] == "-cancel", "cancels the attempt"
    assert not case.files.exists(PENDING), "wrote nothing"


def test_regenerate_root_token_interrupted(case):
    def interrupt(h, prompt):
        raise KeyboardInterrupt

    with pytest.raises(KeyboardInterrupt):
        case.run(regenerate_root_token, reader=interrupt)
    assert generate_calls(case)[-1] == "-cancel", "an interrupted run cancels its attempt"


def test_jq_raw(case):
    jq = regenerate_root_token.jq_raw
    assert jq(case.h, '{"started": false}', "started") == (0, "false")
    assert jq(case.h, "{}", "started") == (0, "null")
    assert jq(case.h, "{}", "x", or_empty=True) == (0, "")
    assert jq(case.h, "", "x") == (0, "")
    assert jq(case.h, "[1]", "x")[0] == 5
    assert jq(case.h, "nope", "x")[0] == 2


# --- store-hilt-proof --------------------------------------------------------------


def test_store_hilt_proof_from_a_file(case):
    case.files.write("/root/proof", " mAYIEAb\n  Cde==\n\n")
    case.files.write(PENDING, "")
    status, error = case.run(store_hilt_proof, "/root/proof")
    assert error is None and status == 0
    patch = case.runner.bao_calls("patch")[0]
    assert patch.argv[-1] == "hilt_proof=-", "the proof is not in the argv"
    assert patch.input == "mAYIEAbCde==\n", "whitespace stripped, sent with <<<'s newline"
    assert patch.env["BAO_TOKEN"] == HOST_TOKEN
    assert case.runner.store["ingot"]["did"] == "did:key:z6Mk", "patch keeps the other fields"
    assert case.files.exists(PENDING), "marks OpenBao written"
    assert case.stdout == (
        "=== store hilt proof (testnode) ===\n"
        "  Ingot: did:web:s3.test (key: did:key:z6Mk)\n"
        "  OpenBao changed since its last snapshot; starting one\n"
        "  stored. Next: scripts/host/provision-apps.py\n"
    )


def test_store_hilt_proof_from_stdin(case):
    status, error = case.run(store_hilt_proof, "-", stdin=io.StringIO("abc\ndef\n"))
    assert error is None and status == 0
    assert case.runner.store["ingot"]["hilt_proof"] == "abcdef"
    assert "Paste the delegation" not in case.out, "no prompt where stdin is not a terminal"


def test_store_hilt_proof_usage(case):
    _, error = case.run(store_hilt_proof)
    assert error == "usage: store-hilt-proof.py <file>   (- for stdin)"
    _, error = case.run(store_hilt_proof, "")
    assert error == "usage: store-hilt-proof.py <file>   (- for stdin)", "an empty one too"


def test_store_hilt_proof_sealed(case):
    case.runner.sealed = True
    _, error = case.run(store_hilt_proof, "/root/proof")
    assert error == "OpenBao is sealed; run provision-platform.py first"


def test_store_hilt_proof_unreadable(case):
    _, error = case.run(store_hilt_proof, "/root/missing")
    assert error == "cannot read /root/missing"


def test_store_hilt_proof_empty(case):
    _, error = case.run(store_hilt_proof, "-", stdin=io.StringIO(" \n\t\n"))
    assert error == "- holds no delegation"
    assert not case.runner.bao_calls("patch")


def test_store_hilt_proof_write_fails(case):
    case.files.write("/root/proof", "abc\n")
    case.runner.kv_write_fails = True
    _, error = case.run(store_hilt_proof, "/root/proof")
    assert error == "could not write filone/ingot#hilt_proof"
    assert not case.files.exists(PENDING)


def test_store_hilt_proof_no_ingot_key(case):
    """bao_get died inside $(...): its error shows and the line goes on with no key."""
    case.files.write("/root/proof", "abc\n")
    del case.runner.store["ingot"]["did"]
    status, error = case.run(store_hilt_proof, "/root/proof")
    assert error is None and status == 0
    assert "ERROR: OpenBao has no filone/ingot#did\n  Ingot: did:web:s3.test (key: )\n" in case.out


def test_store_hilt_proof_no_ingot_did(tmp_path):
    case = Case(str(tmp_path), node_env=NODE_ENV.replace("INGOT_DID=did:web:s3.test\n", ""))
    case.files.write("/root/proof", "abc\n")
    _, error = case.run(store_hilt_proof, "/root/proof")
    assert error == "INGOT_DID: unbound variable", "set -u"
    assert not case.runner.bao_calls("patch")


# --- openbao-restore-cleanup -------------------------------------------------------


def leave_leftovers(case: Case) -> list[str]:
    paths = [
        f"{CONTROL}/openbao-drill-20260101T000000Z",
        f"{CONTROL}/openbao.damaged-20260101T000000Z",
        "/etc/fil-one/seal-token.expired-20260101T000000Z",
        "/etc/fil-one/bao-token.rejected-20260101T000000Z",
    ]
    case.files.make_dirs(f"{paths[0]}/store")
    case.files.write(f"{paths[0]}/rollback.sh", "#!/bin/sh\n", 0o755)
    case.files.make_dirs(paths[1])
    case.files.write(paths[2], "s.old\n", 0o400)
    case.files.write(paths[3], "s.old\n", 0o400)
    # Not leftovers: a file named like a damaged store, and the live files.
    case.files.write(f"{CONTROL}/openbao.damaged-file", "")
    case.files.write("/etc/fil-one/seal-token", "s.seal\n", 0o400)
    return paths


def test_restore_cleanup_deletes_after_confirmation(case):
    paths = leave_leftovers(case)
    reader = Answer("testnode")
    status, error = case.run(openbao_restore_cleanup, reader=reader)
    assert error is None and status == 0
    assert reader.prompts == ["Type the node name to continue: "]
    assert not any(case.files.exists(p) for p in paths), "every leftover is gone"
    assert case.files.exists(f"{CONTROL}/openbao.damaged-file"), "only directories of the store"
    assert case.files.exists("/etc/fil-one/seal-token"), "the live seal token stays"
    assert case.files.exists(f"{CONTROL}/openbao/raft/raft.db"), "the live store stays"
    listing = "".join(f"  {p}\n" for p in paths)
    deleted = "".join(f"  deleted {p}\n" for p in paths)
    assert case.stdout == f"This deletes, on testnode:\n{listing}{deleted}"


def test_restore_cleanup_wrong_name(case):
    paths = leave_leftovers(case)
    _, error = case.run(openbao_restore_cleanup, reader=Answer("othernode"))
    assert error == "'othernode' is not testnode; nothing was deleted"
    assert all(case.files.exists(p) for p in paths), "nothing was deleted"


def test_restore_cleanup_nothing_to_do(case):
    status, error = case.run(openbao_restore_cleanup, reader=no_reader)
    assert error is None and status == 0
    assert case.stdout == "No restore leftovers on testnode.\n"


@pytest.mark.parametrize("raft", ["missing", "empty"])
def test_restore_cleanup_refuses_without_a_store(case, raft):
    paths = leave_leftovers(case)
    case.files.remove_tree(f"{CONTROL}/openbao")
    if raft == "empty":
        case.files.make_dirs(f"{CONTROL}/openbao")
    _, error = case.run(openbao_restore_cleanup, reader=no_reader)
    assert error == (
        f"{CONTROL}/openbao is empty or missing, so a directory this script deletes may hold the"
        " only copy of the store. Finish the restore, or run the drill's rollback.sh, first."
    )
    assert all(case.files.exists(p) for p in paths)


def test_restore_cleanup_refuses_while_sealed(case):
    leave_leftovers(case)
    case.runner.sealed = True
    _, error = case.run(openbao_restore_cleanup, reader=no_reader)
    assert error == (
        "filone-openbao is not running unsealed, so a directory this script deletes may hold the"
        " only working store. Finish the restore, or run the drill's rollback.sh, first."
    )
