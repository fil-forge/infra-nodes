"""import-ca.py: the import service's capture CA, case for case with import-ca.test.sh.

Covers what the script refuses before it reads a token or asks OpenBao
anything (a box name outside IMPORT_SERVICE_ALLOWED_CLIENTS, a server address
that is not one, an unknown subcommand, a name outside capture-*), where
init's secrets go (the root token reaches no argv and no file, and the issuer
token is printed once, on stdout, and written nowhere), that init revokes
every earlier issuer token, and a sign with its token and CSR piped.

A fake docker answers each `docker exec ... bao` as a fresh PKI mount would,
with a CA made by openssl once for this file, and records the bao arguments
as the bash stub's $STUB_STATE/calls did. openssl is the real one: the script
verifies and summarises real certificates, and the fake's sign/client signs
the CSR on its stdin with the stub CA. stdin is a StringIO in place of
sys.stdin. scripts/ci/check-import-ca.sh runs the script against a real
OpenBao.
"""

from __future__ import annotations

import io
import json
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

import pytest
from fakes import Call, FakeRunner, make_host, write_node

from filone.scripts import import_ca
from filone.system import Die, Result, SubprocessRunner

NODE_ENV = (
    "FILONE_NODE=test\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\n"
    "IMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2\n"
)
CLIENT_EXT = (
    "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
    "extendedKeyUsage=clientAuth\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid\n"
)


@dataclass(frozen=True)
class Stub:
    """The stub CA, its key, the client extensions and a box's CSR, made once."""

    ca: str
    ca_key: str
    client_ext: str
    csr: str


@pytest.fixture(scope="module")
def stub(tmp_path_factory: pytest.TempPathFactory) -> Stub:
    work = tmp_path_factory.mktemp("import-ca-stub")
    ca, ca_key, ext = work / "ca.pem", work / "ca-key.pem", work / "client.ext"
    subprocess.run(
        ["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
         "-nodes", "-keyout", str(ca_key), "-subj", "/CN=stub-ca",
         "-addext", "keyUsage=critical,keyCertSign,cRLSign", "-days", "30", "-out", str(ca)],
        check=True, capture_output=True,
    )  # fmt: skip
    ext.write_text(CLIENT_EXT)
    csr = subprocess.run(
        ["openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
         "-nodes", "-keyout", "/dev/null", "-subj", "/CN=ignored"],
        check=True, capture_output=True, text=True,
    ).stdout  # fmt: skip
    return Stub(str(ca), str(ca_key), str(ext), csr)


class Bao(FakeRunner):
    """docker exec ... bao as the bash stub answered it; openssl is the real one.

    The CA exists once root/generate has run. sign/client signs the CSR on its
    stdin for the common name in the request.
    """

    def __init__(self, stub: Stub, ca_exists: bool) -> None:
        super().__init__()
        self.stub = stub
        self.generated = ca_exists
        self.real = SubprocessRunner()
        self.bao_calls: list[str] = []

    def cmd_openssl(self, call: Call) -> Result:
        return self.real.run(*call.argv, env=call.env, input=call.input)

    def cmd_docker(self, call: Call) -> Result:
        argv = call.argv
        args = argv[argv.index("bao") + 1 :]
        if args == ("status",):
            return Result(0)
        line = " ".join(args)
        self.bao_calls.append(line)
        if line.startswith("write -format=json import-pki/sign/client"):
            cn = next(a.removeprefix("common_name=") for a in args if a.startswith("common_name="))
            signed = subprocess.run(
                ["openssl", "x509", "-req", "-CA", self.stub.ca, "-CAkey", self.stub.ca_key,
                 "-days", "1", "-subj", f"/CN={cn}", "-extfile", self.stub.client_ext],
                input=call.input, capture_output=True, text=True, check=True,
            ).stdout  # fmt: skip
            return Result(0, json.dumps({"data": {"certificate": signed}}) + "\n")
        if line == "read sys/mounts/import-pki":
            return Result(2)
        if line == "read -field=certificate import-pki/cert/ca":
            if not self.generated:
                return Result(2, "* no default issuer currently configured\n")
            return Result(0, Path(self.stub.ca).read_text())
        if line.startswith("write import-pki/root/generate/internal"):
            self.generated = True
            return Result(0)
        if line.startswith("token create"):
            return Result(0, '{"auth": {"client_token": "issuer-secret", "accessor": "acc-new"}}\n')
        if line == "list -format=json auth/token/accessors":
            return Result(0, '["acc-old-1", "acc-new", "acc-other", "acc-old-2"]\n')
        if line == "token lookup -accessor -format=json acc-other":
            return Result(0, '{"data": {"policies": ["default"]}}\n')
        if line.startswith("token lookup -accessor -format=json acc-"):
            return Result(0, '{"data": {"policies": ["default", "import-ca-issuer"]}}\n')
        return Result(0)


@dataclass
class Run:
    status: int
    stdout: str
    stderr: str
    bao: Bao
    root: Path

    def no_bao_calls(self) -> bool:
        return not self.bao.named("docker")

    def said(self, pattern: str) -> bool:
        return re.search(pattern, self.stderr) is not None

    def called(self, pattern: str) -> bool:
        return any(re.search(pattern, line) for line in self.bao.bao_calls)


def run(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, stub: Stub, stdin: str, *argv: str,
    ca_exists: bool = False,
) -> Run:  # fmt: skip
    """import-ca.py <argv> with stdin piped, on a fresh root."""
    root = tmp_path / "root"
    bao = Bao(stub, ca_exists)
    h, output = make_host(str(root), runner=bao)
    write_node(h.files, node="test", node_env=NODE_ENV)
    h.files.make_dirs("/tmp")
    # The host token, which sign and trust read the CA under.
    h.files.write("/etc/fil-one/bao-token", "host-secret\n", 0o400)
    monkeypatch.setattr(sys, "stdin", io.StringIO(stdin))
    try:
        status = import_ca.main(h, list(argv))
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        status = error.status
    return Run(status, output.stdout.getvalue(), output.stderr.getvalue(), bao, root)


def files_holding(root: Path, *secrets: str) -> list[str]:
    """Every file under root holding any of secrets: grep -rqE."""
    found = []
    for directory, _, names in os.walk(root):
        for name in names:
            path = os.path.join(directory, name)
            text = Path(path).read_bytes()
            if any(secret.encode() in text for secret in secrets):
                found.append(path)
    return found


# --- refusals ----------------------------------------------------------------------


def test_sign_a_name_outside_the_allow_list(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "issuer-secret\n", "sign", "capture-9")
    assert r.status != 0, "fails"
    assert r.said("IMPORT_SERVICE_ALLOWED_CLIENTS"), "names the allow-list"
    assert r.no_bao_calls(), "asks OpenBao nothing"


def test_sign_a_name_that_only_contains_an_allowed_one(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "issuer-secret\n", "sign", "capture-")
    assert r.status != 0, "fails"


def test_server_not_an_address(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "root-secret\n", "server", "--ip", "10.0.0.300")
    assert r.status != 0, "fails"
    assert r.no_bao_calls(), "asks OpenBao nothing"


def test_an_unknown_subcommand(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "", "rotate")
    assert r.status == 2, "exits 2"


# --- init --------------------------------------------------------------------------


def test_init_on_a_fresh_mount(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "root-secret\n", "init")
    assert r.status == 0, "succeeds"
    assert r.called(
        r"^write import-pki/root/generate/internal .*key_type=ec key_bits=256 ttl=17520h"
    ), "generates the CA"
    assert r.called(r"^patch import-pki/issuer/default leaf_not_after_behavior=err$"), (
        "refuses leaves that outlive the CA"
    )
    assert r.called(r"^token create -policy=import-ca-issuer -orphan"), (
        "mints an orphan issuer token"
    )
    assert r.called(r"^token revoke -accessor acc-old-2$"), "revokes every earlier issuer token"
    assert not r.called(r"^token revoke -accessor acc-new$"), "keeps the new issuer token"
    assert not r.called(r"^token revoke -accessor acc-other$"), "keeps tokens under other policies"
    assert r.stdout.rstrip("\n") == "issuer-secret", "prints the issuer token alone on stdout"
    assert not any("root-secret" in arg for call in r.bao.calls for arg in call.argv), (
        "keeps the root token out of every bao argv"
    )
    assert not files_holding(r.root, "root-secret", "issuer-secret"), (
        "writes neither token to a file"
    )
    # OpenSSL 3.0 prints "subject=CN = stub-ca", later releases "subject=CN=stub-ca".
    assert r.said(r"subject=CN ?= ?stub-ca"), "prints the CA's subject"
    assert not r.said(r"root-secret|issuer-secret"), "prints no token on stderr"


# --- sign --------------------------------------------------------------------------


def test_sign_token_and_csr_piped(tmp_path, monkeypatch, stub):
    stdin = f"issuer-secret\n{stub.csr.rstrip(chr(10))}\n"
    r = run(tmp_path, monkeypatch, stub, stdin, "sign", "capture-1", ca_exists=True)
    assert r.status == 0, "succeeds"
    signed = r"^write -format=json import-pki/sign/client common_name=capture-1 ttl=4320h csr=-$"
    assert r.called(signed), "signs for the name given"
    subject = subprocess.run(
        ["openssl", "x509", "-noout", "-subject"],
        input=r.stdout,
        capture_output=True,
        text=True,
        check=False,
    ).stdout
    assert re.search(r"CN *= *capture-1", subject), "prints the certificate for that name"


def test_sign_a_comma_in_the_name(tmp_path, monkeypatch, stub):
    r = run(tmp_path, monkeypatch, stub, "issuer-secret\n", "sign", "capture-1,capture-2")
    assert r.status != 0, "fails"
    assert r.said(r"capture-\[A-Za-z0-9-\]"), "names the pattern"
    assert r.no_bao_calls(), "asks OpenBao nothing"
