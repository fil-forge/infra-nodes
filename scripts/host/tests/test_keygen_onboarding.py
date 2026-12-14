"""keygen.py and onboarding-request.py.

Neither had a bash test of its own. These run each in process against a
FakeRunner whose OpenBao is a dict, whose ucantool and cast print what the real
ones print, and whose jq runs `.data.data` in Python.
"""

from __future__ import annotations

import json
import os

import pytest
from fakes import Call, FakeRunner, make_host, write_node

from filone.scripts import keygen, onboarding_request
from filone.system import Die, Result

SECRETS = "/run/fil-one/secrets"
PRIVATE_HEX = "ab" * 32
PEM = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIKEY\n-----END PRIVATE KEY-----"
NODE_ENV = (
    "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\n"
    "SPRUE_DID=did:web:sprue.example\nPIRI_HOSTNAME_SUFFIX=test-1.example\n"
    "INGOT_DID=did:web:ingot.test-1.example\n"
)
COMMANDS = "/blob/allocate /blob/accept /blob/release /blob/reject /blob/replica/allocate /pdp/info"


class KeygenRunner(FakeRunner):
    """docker (compose config and the bao CLI), jq, ucantool, cast and openssl."""

    def __init__(self, services: tuple[str, ...] = ("piri-0", "piri-1")) -> None:
        super().__init__()
        self.services = services
        self.store: dict[str, dict[str, str]] = {}
        self.sealed = False
        self.put_fails = False
        self.generated = 0
        self.generate: Result | None = None
        self.wallet: Result | None = None
        self.delegate_status = 0
        # What each delegate call found in its PEM file: (mode, content).
        self.pems: list[tuple[int, str]] = []

    def cmd_docker(self, call: Call) -> Result | int | str | None:
        argv = call.argv
        if argv[1] == "compose":
            assert argv[-3:] == ("config", "--no-interpolate", "--services")
            return "".join(f"{s}\n" for s in ("postgres", *self.services, "ingot"))
        assert argv[1] == "exec"
        args = list(argv[argv.index("bao") + 1 :])
        if args[0] == "status":
            return 2 if self.sealed else 0
        assert args[0] == "kv"
        return self.kv(call, args[1], [a for a in args[2:] if not a.startswith("-mount=")])

    def kv(self, call: Call, verb: str, args: list[str]) -> Result | str | int:
        if verb == "get":
            field = next((a[len("-field=") :] for a in args if a.startswith("-field=")), None)
            path = args[-1]
            if path not in self.store:
                return Result(2, "", f"No value found at filone/data/{path}\n")
            if field is None:
                if "-format=json" in args:
                    return json.dumps({"data": {"data": self.store[path]}}) + "\n"
                return "data\n"
            if field not in self.store[path]:
                return Result(1, "", f'Field "{field}" not present in secret\n')
            return self.store[path][field] + "\n"
        path, data = args
        assert data == "-", "values go in on stdin"
        fields = json.loads(call.input or "")
        if self.put_fails:
            return Result(2, "", "Error writing data\n")
        if verb == "patch":
            self.store[path].update(fields)
        else:
            self.store[path] = dict(fields)
        return 0

    def cmd_jq(self, call: Call) -> str:
        assert call.argv[1:] == ("-c", ".data.data")
        return json.dumps(json.loads(call.input or "")["data"]["data"]) + "\n"

    def cmd_ucantool(self, call: Call) -> Result:
        if call.argv[1:3] == ("identity", "generate"):
            if self.generate is not None:
                return self.generate
            self.generated += 1
            did = f"did:key:z6Mk{self.generated}"
            return Result(0, f"{PEM}{self.generated}\n", f"Generated identity: {did}\n")
        assert call.argv[1] == "delegate"
        key_file = next(a for a in call.argv if a.startswith("--issuer-private-key-file="))
        path = key_file.split("=", 1)[1]
        with open(path) as pem:
            self.pems.append((os.stat(path).st_mode & 0o777, pem.read()))
        if self.delegate_status:
            return Result(self.delegate_status, "", "ucantool: bad key\n")
        issuer = next(a for a in call.argv if a.startswith("--issuer-did-web="))
        return Result(0, f"proof-for-{issuer.split('=', 1)[1]}\n")

    def cmd_cast(self, call: Call) -> Result:
        assert call.argv[1:] == ("wallet", "new")
        if self.wallet is not None:
            return self.wallet
        return Result(
            0,
            "Successfully created new keypair.\n"
            "Address:     0x00000000000000000000000000000000000000aA\n"
            f"Private key: 0x{PRIVATE_HEX}\n",
        )

    def cmd_openssl(self, call: Call) -> str:
        return "cd" * 32 + "\n"


@pytest.fixture
def node(tmp_path):
    """A node, its runner and a function that runs a script's main on it."""
    root = str(tmp_path)
    runner = KeygenRunner()
    h, out = make_host(root, runner=runner, env={"PATH": "/usr/bin:/bin", "BAO_TOKEN": "s.host"})
    write_node(h.files, node_env=NODE_ENV)
    h.files.make_dirs("/usr/bin")
    for tool in ("ucantool", "cast"):
        h.files.write(f"/usr/bin/{tool}", "", 0o755)
    return h, runner, out


def run(h, script) -> tuple[int | None, str | None]:
    """main's status, and the message of the Die it raised, if any."""
    try:
        return script.main(h, []), None
    except Die as error:
        return None, error.message


def secret_files(h) -> list[str]:
    return os.listdir(h.files.path(SECRETS))


# --- keygen ----------------------------------------------------------------------


def test_keygen_first_run(node):
    h, runner, out = node
    status, error = run(h, keygen)
    assert (status, error) == (0, None), "keygen succeeds"
    store = runner.store
    assert store["piri-0"]["identity_pem"] == f"{PEM}1", "the PEM is stored as $(cat) read it"
    assert store["piri-0"]["did"] == "did:key:z6Mk1", "the DID is stored beside it"
    assert store["ingot"]["did"] == "did:key:z6Mk3", "ingot gets an identity"
    assert store["piri-1"]["sprue_proof"] == "proof-for-did:web:piri-1.test-1.example"
    assert store["piri-1"]["sprue_proof_audience"] == "did:web:sprue.example"
    assert store["piri-1"]["sprue_proof_commands"] == COMMANDS
    assert store["piri-1"]["sprue_proof_issuer"] == "did:web:piri-1.test-1.example"
    assert store["piri-0"]["owner_wallet_key"] == PRIVATE_HEX, "the key is stored without 0x"
    assert store["piri-0"]["owner_wallet_address"] == "0x00000000000000000000000000000000000000aA"
    assert store["postgres"] == {
        "admin_password": "cd" * 32,
        "piri_password": "cd" * 32,
        "ingot_password": "cd" * 32,
    }, "three hex passwords"
    assert runner.pems == [(0o600, f"{PEM}1\n"), (0o600, f"{PEM}2\n")], (
        "each delegation is signed from a 0600 PEM with a trailing newline"
    )
    delegate = runner.named("ucantool")[-1].argv
    assert delegate[2].startswith(f"--issuer-private-key-file={h.files.path(SECRETS)}/.keygen.")
    assert delegate[3:] == (
        "--issuer-did-web=did:web:piri-1.test-1.example",
        "--audience=did:web:sprue.example",
        "--command=/blob/allocate",
        "--command=/blob/accept",
        "--command=/blob/release",
        "--command=/blob/reject",
        "--command=/blob/replica/allocate",
        "--command=/pdp/info",
        "--container=base64+gzip",
    ), "delegate's arguments"
    for call in runner.calls:
        assert not any(PRIVATE_HEX in a or "PRIVATE KEY" in a for a in call.argv), (
            "no key in an argv"
        )
    assert secret_files(h) == [], "the work directory is removed"
    text = out.getvalue()
    for line in (
        "=== keygen (testnode) ===",
        "[1/4] Identities",
        "  piri-0 identity: did:key:z6Mk1",
        "  ingot identity: did:key:z6Mk3",
        "[2/4] Piri delegations to sprue",
        "  piri-0: issued",
        "[3/4] Owner wallets",
        "  piri-1: generated 0x00000000000000000000000000000000000000aA",
        "[4/4] Passwords",
        "  postgres#admin_password written",
        "=== keygen complete ===",
    ):
        assert f"{line}\n" in text, f"prints {line!r}"


def test_keygen_second_run_keeps_everything(node):
    h, runner, out = node
    run(h, keygen)
    before = json.dumps(runner.store)
    start = len(out.getvalue())
    status, _ = run(h, keygen)
    assert status == 0
    assert json.dumps(runner.store) == before, "nothing is rewritten"
    assert runner.generated == 3, "no new identity"
    text = out.getvalue()[start:]
    for line in (
        "  piri-0 identity already generated (did:key:z6Mk1)",
        "  ingot identity already generated (did:key:z6Mk3)",
        "  piri-1: already issued",
        "  piri-0: already generated (0x00000000000000000000000000000000000000aA)",
        "  postgres#ingot_password already set",
    ):
        assert f"{line}\n" in text, f"prints {line!r}"


def test_keygen_reissues_for_a_new_sprue_did(node):
    h, runner, out = node
    run(h, keygen)
    write_node(h.files, node_env=NODE_ENV.replace("sprue.example", "sprue2.example"))
    run(h, keygen)
    assert runner.store["piri-0"]["sprue_proof_audience"] == "did:web:sprue2.example"
    assert (
        "  piri-0: stored delegation predates SPRUE_DID=did:web:sprue2.example, commands"
        f' "{COMMANDS}" or issuer did:web:piri-0.test-1.example; reissuing\n'
    ) in out.getvalue(), "says why it reissues"


def test_keygen_adopts_a_single_piri(node):
    h, runner, out = node
    runner.store["piri"] = {"identity_pem": "OLD", "did": "did:key:zOld"}
    run(h, keygen)
    assert runner.store["piri"] == {"identity_pem": "OLD", "did": "did:key:zOld"}, "piri stays"
    assert runner.store["piri-0"]["identity_pem"] == "OLD", "piri-0 has piri's key"
    assert "  copied piri to piri-0 (did:key:zOld)\n" in out.getvalue()
    assert "  piri-0 identity already generated (did:key:zOld)\n" in out.getvalue()
    run(h, keygen)
    assert "  piri-0 already in OpenBao (did:key:zOld); leaving piri alone\n" in out.getvalue()


def test_keygen_copy_failure(node):
    h, runner, _ = node
    runner.store["piri"] = {"identity_pem": "OLD", "did": "did:key:zOld"}
    runner.put_fails = True
    assert run(h, keygen) == (None, "could not copy filone/piri to filone/piri-0")
    assert secret_files(h) == [], "the work directory is removed"


@pytest.mark.parametrize("tool", ["ucantool", "cast"])
def test_keygen_needs_tools(node, tool):
    h, _, _ = node
    h.files.remove(f"/usr/bin/{tool}")
    expected = f"{tool} is not on PATH; run scripts/host/install-tools.py"
    assert run(h, keygen) == (None, expected)


def test_keygen_key_without_did(node):
    h, runner, _ = node
    runner.store["piri-0"] = {"identity_pem": "KEY"}
    assert run(h, keygen) == (
        None,
        "piri-0 has a key in OpenBao but no DID beside it. Derive it — read the PEM from OpenBao\n"
        "       and pipe it to 'ucantool identity inspect' — and write it to filone/piri-0#did.",
    )


def test_keygen_wallet_without_address(node):
    h, runner, _ = node
    run(h, keygen)
    del runner.store["piri-1"]["owner_wallet_address"]
    assert run(h, keygen) == (
        None,
        "piri-1 has an owner wallet key in OpenBao but no address beside it. Derive it — read\n"
        "       the key from OpenBao and pipe it to 'cast wallet address' — and write it to\n"
        "       filone/piri-1#owner_wallet_address.",
    )


def test_keygen_no_did_printed(node):
    h, runner, _ = node
    runner.generate = Result(0, PEM, "something else\n")
    assert run(h, keygen) == (None, "ucantool identity generate printed no DID")
    assert "piri-0" not in runner.store, "nothing is written"


def test_keygen_generate_fails_silently(node):
    h, runner, out = node
    runner.generate = Result(3, "", "boom\n")
    assert run(h, keygen) == (3, None), "exits with ucantool's status, as set -e did"
    assert "ERROR" not in out.getvalue()
    assert secret_files(h) == [], "the work directory is removed"


def test_keygen_delegate_fails(node):
    h, runner, out = node
    runner.delegate_status = 4
    assert run(h, keygen) == (4, None), "exits with ucantool's status"
    assert "ucantool: bad key\n" in out.stderr.getvalue(), "ucantool's stderr passes through"
    assert secret_files(h) == [], "the PEM and the work directory are removed"


def test_keygen_unparseable_wallet(node):
    h, runner, _ = node
    runner.wallet = Result(0, "Address: 0xabc\n")
    assert run(h, keygen) == (None, "could not parse 'cast wallet new' output")


def test_keygen_needs_sprue_did(node):
    h, _, _ = node
    write_node(h.files, node_env=NODE_ENV.replace("SPRUE_DID=did:web:sprue.example\n", ""))
    assert run(h, keygen) == (None, "SPRUE_DID: unbound variable")


# --- onboarding-request ----------------------------------------------------------


def onboarded(runner: KeygenRunner) -> None:
    for i, service in enumerate(runner.services):
        runner.store[service] = {
            "did": f"did:key:z{i}",
            "sprue_proof": f"PROOF{i}",
            "owner_wallet_address": f"0xWALLET{i}",
        }


REQUEST_HEAD = """=== onboarding request (testnode) ===

Send this to Forge Central. Whoever runs infra-central turns it into one
onboarding run per Piri:

  make onboard-appliance STAGE=test REGION=test-1 \\
    PIRI_DID=did:web:piri-0.test-1.example \\
    PIRI_URL=https://piri-0.test-1.example \\
    PIRI_PROOF=piri-0-proof.txt \\
    ONBOARD_ARGS="--proof-out ingot-proof.txt"

  make onboard-appliance STAGE=test REGION=test-1 \\
    PIRI_DID=did:web:piri-1.test-1.example \\
    PIRI_URL=https://piri-1.test-1.example \\
    PIRI_PROOF=piri-1-proof.txt \\
    ONBOARD_ARGS="--proof-out ingot-proof.txt"

Each <service>-proof.txt is that Piri's delegation below, one line, no trailing
newline. It is not a secret: a delegation names its audience, and using one
means holding that Piri's key.

Central derives this node's Ingot identity rather than taking it as an argument.
It should come out as the DID this node is configured with:

  did:web:ingot.test-1.example

piri-0-proof.txt:
PROOF0

piri-1-proof.txt:
PROOF1

While central works on that, fund each Piri's owner wallet:

  piri-0: 0xWALLET0
  piri-1: 0xWALLET1

Each Piri registers itself in the provider registry on its first start, and that
transaction sends 5 FIL from its wallet. Send at least 6 to each, so the 5 and
the gas both fit; an unfunded wallet makes its Piri crash-loop on "wallet
balance is too low". On Calibration these are tFIL from a faucet.

Keep each owner wallet funded after registration. Piri sends every PDP
transaction from it, from creating the proof set (a 0.1 FIL fee) to the proofs,
and pays their gas and proof fees from its balance. Nothing pages when a wallet
runs low. Storage itself is paid from the Filecoin Pay deposit of PAYER_ADDRESS,
the payer that central's signing service signs for.

Every run above writes the same ingot-proof.txt, and that is intended. The file
holds hilt's delegation to this region's Ingot, addressed to the DID above, and
the region has one Ingot whichever Piri is being onboarded. Central issues it
once and returns it byte for byte on every later run, so each run overwrites the
file with the same content. The node needs it stored once.

"""

REQUEST_HILT = """OpenBao already holds a hilt delegation, which is the usual case after an app
reset or when adding a Piri. If the Ingot DID above has not changed since it was
stored and central's run says "returning the delegation issued earlier", there
is nothing to store; start the apps:

  scripts/host/provision-apps.sh

If the Ingot DID changed, that same message means central returned the old
DID's delegation and Ingot's S3 calls will get 403s. Ask central to run
make retire-region and onboard again, as "When the Ingot DID changes too" in
docs/RUNBOOK.md describes. If central issued a new delegation, store it as
below.

"""

REQUEST_TAIL = """ingot-proof.txt lands on your own machine, so paste the delegation into
store-hilt-proof.sh over stdin, then start the apps:

  scripts/host/store-hilt-proof.sh -
  scripts/host/provision-apps.sh

infra-central's docs/appliance-onboarding.md covers central's side of this.
"""


def test_onboarding_request(node):
    h, runner, out = node
    onboarded(runner)
    assert run(h, onboarding_request) == (0, None)
    assert out.getvalue() == REQUEST_HEAD + REQUEST_TAIL, "the request, byte for byte"


def test_onboarding_request_with_hilt_proof(node):
    h, runner, out = node
    onboarded(runner)
    runner.store["ingot"] = {"hilt_proof": "HILT"}
    assert run(h, onboarding_request) == (0, None)
    assert out.getvalue() == REQUEST_HEAD + REQUEST_HILT + REQUEST_TAIL, "with the hilt note"


@pytest.mark.parametrize(
    ("field", "message"),
    [
        ("did", "no piri-1 DID in OpenBao; run keygen.py"),
        ("sprue_proof", "no piri-1 delegation in OpenBao; run keygen.py"),
        ("owner_wallet_address", "no piri-1 owner wallet address in OpenBao; run keygen.py"),
    ],
)
def test_onboarding_request_needs_keygen(node, field, message):
    h, runner, out = node
    onboarded(runner)
    del runner.store["piri-1"][field]
    assert run(h, onboarding_request) == (None, message)
    assert out.stdout.getvalue() == "", "prints nothing of the request"


def test_onboarding_request_sealed(node):
    h, runner, _ = node
    runner.sealed = True
    assert run(h, onboarding_request) == (
        None,
        "OpenBao is sealed; run provision-platform.py first",
    )


def test_onboarding_request_needs_ingot_did(node):
    h, runner, out = node
    onboarded(runner)
    write_node(h.files, node_env=NODE_ENV.replace("INGOT_DID=did:web:ingot.test-1.example\n", ""))
    assert run(h, onboarding_request) == (None, "INGOT_DID: unbound variable")
    assert out.stdout.getvalue().endswith('ONBOARD_ARGS="--proof-out ingot-proof.txt"\n\n'), (
        "stops before the text that uses it"
    )
