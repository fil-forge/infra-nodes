"""Tests for filone.estate and the checks create-estate-buckets.py makes before it
touches the node. The port of estate.test.sh, case for case and check for check.

Covers the bucket names, the bucket list check deploy-import.py shares, the
rule that the list only grows, the admin key the script refuses, and the
Python program that makes the S3 calls, run in process against a fake boto3: a
bucket created and its encryption set and read back, a bucket already held
left alone, one the listing missed that CreateBucket says the tenant already
holds, a dry run that changes nothing, another tenant's bucket, and a
read-back that does not say "none".
"""

from __future__ import annotations

import io
import json
import sys
import types
from dataclasses import dataclass, field
from typing import Any

import pytest
from fakes import make_host

from filone import estate
from filone.scripts import create_estate_buckets
from filone.system import Die

# --- names ---------------------------------------------------------------------


def test_estate_bucket_names():
    assert estate.estate_bucket_names("1", "3") == [
        "estate-p001",
        "estate-p002",
        "estate-p003",
    ], "names the first three"
    names = estate.estate_bucket_names("1", "250") or []
    assert len(names) == 250, "names 250 from estate-p001"
    assert names[-1] == "estate-p250", "ends at estate-p250"
    assert estate.estate_bucket_names("008", "1") == ["estate-p008"], (
        "reads a leading zero as decimal"
    )
    assert estate.estate_bucket_names("1", "0") is None, "refuses a count of 0"
    assert estate.estate_bucket_names("0", "3") is None, "refuses to start at 0"
    assert estate.estate_bucket_names("998", "3") is None, "refuses a name past three digits"
    assert estate.estate_bucket_names("1", "lots") is None, "refuses a count that is not a number"


# --- bucket list ---------------------------------------------------------------

GOOD = "estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo"


def test_bucket_list_valid():
    why = estate.bucket_list_valid
    assert why(GOOD) is None, "takes a list of buckets and spaces"
    assert why("") == "it lists no bucket", "refuses an empty list"
    assert why("estate-p001 did:key:z6MkOne\nestate-p002") == (
        "line 2 is not '<bucket> <space DID>'"
    ), "refuses a line without a space"
    assert why("estate-p001 did:key:z6MkOne extra") == ("line 1 is not '<bucket> <space DID>'"), (
        "refuses a line with a third field"
    )
    assert why("Estate_P001 did:key:z6MkOne") == (
        "line 1: 'Estate_P001' is not an S3 bucket name"
    ), "refuses a bucket name S3 would refuse"
    assert why("estate-p001 z6MkOne") == "line 1: 'z6MkOne' is not a space DID", (
        "refuses a space that is not a DID"
    )
    assert why("estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo") == (
        "line 2 lists estate-p001 again"
    ), "refuses a bucket listed twice"


def test_bucket_list_extends():
    extends = estate.bucket_list_extends
    assert extends("", GOOD), "takes any list when none is stored"
    assert extends(GOOD, GOOD), "takes the same list"
    assert extends("estate-p001 did:key:z6MkOne", GOOD), "takes buckets added after the stored ones"
    assert not extends(GOOD, "estate-p001 did:key:z6MkOne"), "refuses a list that drops a bucket"
    assert not extends("estate-p002 did:key:z6MkTwo", GOOD), (
        "refuses a list that reorders the buckets"
    )
    assert not extends("estate-p001 did:key:z6MkOther", GOOD), (
        "refuses a stored bucket with another space"
    )
    assert not extends("estate-p001 did:key:z6MkOn", GOOD), (
        "refuses a stored space that is only the start of the new one"
    )


# --- admin key -----------------------------------------------------------------


def good_key() -> dict[str, Any]:
    return {
        "accessKeyId": "did:key:z6MkAdmin",
        "secretAccessKey": "uSecret",
        "type": "service",
        "expiresAt": "2026-12-14T12:00:00Z",
        "permissions": [
            "s3:CreateBucket",
            "s3:ListAllMyBuckets",
            "s3:PutEncryptionConfiguration",
            "s3:GetEncryptionConfiguration",
        ],
    }


@pytest.fixture
def keys(tmp_path):
    """Key files as estate.test.sh's key() wrote them, and a Host on tmp_path."""

    def key(name: str, value: dict[str, Any]) -> str:
        path = tmp_path / name
        path.write_text(json.dumps(value, indent=2) + "\n")
        return str(path)

    forever = good_key()
    forever["expiresAt"] = None
    listed = good_key()
    del listed["secretAccessKey"]
    principal = good_key()
    principal["principalId"] = "user-1"
    del principal["permissions"]
    partial = good_key()
    partial["permissions"] = ["s3:ListAllMyBuckets", "s3:GetEncryptionConfiguration"]
    (tmp_path / "text.json").write_text("not json\n")
    return {
        "dir": str(tmp_path),
        "good": key("good.json", good_key()),
        "forever": key("forever.json", forever),
        "listed": key("listed.json", listed),
        "principal": key("principal.json", principal),
        "estate": key("estate.json", partial),
    }


def test_estate_admin_key_read(keys):
    h, _ = make_host(keys["dir"])
    work = keys["dir"]

    def problem(path: str) -> str:
        return estate.estate_admin_key_read(h, path).problem

    key = estate.estate_admin_key_read(h, keys["good"])
    assert key.key_id == "did:key:z6MkAdmin", "reads the key id"
    assert key.secret == "uSecret", "reads the secret"
    assert key.expires == "2026-12-14T12:00:00Z", "reads the expiry"
    assert key.ok, "takes a key with an expiry and every permission"

    assert problem(f"{work}/missing.json") == f"{work}/missing.json does not read", (
        "refuses a file that is not there"
    )
    assert problem(f"{work}/text.json") == (
        f"{work}/text.json is not the JSON Hilt prints for a new key"
    ), "refuses a file that is not JSON"
    assert problem(keys["listed"]) == (
        f"{work}/listed.json holds no key pair; Hilt prints the secret only when it creates the key"
    ), "refuses a key listed without its secret"
    assert problem(keys["forever"]) == (
        "the key never expires; the admin key must be short-lived (create it with --expires-at)"
    ), "refuses a key that never expires"
    assert problem(keys["principal"]) == (
        "the key is bound to a principal, and no policy grants a principal's key bucket creation"
    ), "refuses a key bound to a principal"
    assert problem(keys["estate"]) == (
        "the key lacks s3:CreateBucket s3:PutEncryptionConfiguration"
    ), "refuses a key that cannot create buckets or set their encryption"


def test_create_estate_buckets(keys):
    def run_script(*argv: str) -> tuple[int, str]:
        h, output = make_host(keys["dir"])
        try:
            status = create_estate_buckets.main(h, list(argv))
        except Die as error:
            h.warn(f"ERROR: {error.message}")
            status = error.status
        return status, output.getvalue()

    status, out = run_script("--count", "3")
    assert status != 0, "refuses to run without an admin key"
    assert "no admin key" in out, "says so"
    status, out = run_script("--count", "3", "--admin-key-file", keys["forever"])
    assert status != 0, "refuses to run with a key that never expires, before touching the node"
    assert f"refusing to run with the admin key in {keys['forever']}: the key never expires" in (
        out
    ), "names the reason"
    status, out = run_script("--count", "1000", "--admin-key-file", keys["good"])
    assert status != 0, "refuses a count past estate-p999"


# --- S3 calls ------------------------------------------------------------------
# A fake boto3 and botocore, installed in sys.modules while the program runs in
# process: the S3 client keeps the tenant's buckets and their default
# encryption from a FakeS3, and appends every call to its calls. "others" are
# buckets another tenant holds; "sticky" are buckets whose encryption reads
# back as the value given whatever is set; "unlisted" are the tenant's buckets
# that ListBuckets misses, so CreateBucket answers BucketAlreadyOwnedByYou.


class ClientError(Exception):
    def __init__(self, response: dict[str, Any], operation: str) -> None:
        super().__init__(f"{operation}: {response['Error']['Code']}")
        self.response = response


class Config:
    def __init__(self, **kwargs: Any) -> None:
        self.kwargs = kwargs


@dataclass
class FakeS3:
    held: dict[str, str] = field(default_factory=dict)
    others: set[str] = field(default_factory=set)
    sticky: dict[str, str] = field(default_factory=dict)
    unlisted: dict[str, str] = field(default_factory=dict)
    calls: list[str] = field(default_factory=list)

    def _call(self, *words: str) -> None:
        self.calls.append(" ".join(words))

    def client(self, service, endpoint_url=None, region_name=None, config=None):
        assert service == "s3"
        self._call("client", str(endpoint_url), str(region_name))
        return self

    def list_buckets(self):
        self._call("list_buckets")
        return {"Buckets": [{"Name": name} for name in sorted(self.held)]}

    def create_bucket(self, Bucket, CreateBucketConfiguration):
        self._call("create_bucket", Bucket, CreateBucketConfiguration["LocationConstraint"])
        if Bucket in self.others:
            raise ClientError({"Error": {"Code": "BucketAlreadyExists"}}, "CreateBucket")
        if Bucket in self.unlisted:
            self.held[Bucket] = self.unlisted[Bucket]
            raise ClientError({"Error": {"Code": "BucketAlreadyOwnedByYou"}}, "CreateBucket")
        self.held[Bucket] = ""

    def get_bucket_encryption(self, Bucket):
        self._call("get_bucket_encryption", Bucket)
        algorithm = self.sticky.get(Bucket, self.held.get(Bucket, ""))
        if not algorithm:
            raise ClientError(
                {"Error": {"Code": "ServerSideEncryptionConfigurationNotFoundError"}},
                "GetBucketEncryption",
            )
        return {
            "ServerSideEncryptionConfiguration": {
                "Rules": [{"ApplyServerSideEncryptionByDefault": {"SSEAlgorithm": algorithm}}]
            }
        }

    def put_bucket_encryption(self, Bucket, ServerSideEncryptionConfiguration):
        algorithm = ServerSideEncryptionConfiguration["Rules"][0][
            "ApplyServerSideEncryptionByDefault"
        ]["SSEAlgorithm"]
        self._call("put_bucket_encryption", Bucket, algorithm)
        self.held[Bucket] = algorithm

    # Reading the log, as the bash test's made and not_made.
    def made(self, line: str) -> bool:
        return line in self.calls

    def not_made(self, prefix: str) -> bool:
        return not any(prefix in call for call in self.calls)


@dataclass
class S3Run:
    status: int
    out: str
    err: str


def run_s3(monkeypatch, s3: FakeS3, dry_run: str, *buckets: str) -> S3Run:
    """Run estate_s3_program on the buckets against s3, as the container would."""
    boto3 = types.ModuleType("boto3")
    boto3.client = s3.client  # ty: ignore[missing-attribute]
    botocore = types.ModuleType("botocore")
    config = types.ModuleType("botocore.config")
    config.Config = Config  # ty: ignore[missing-attribute]
    exceptions = types.ModuleType("botocore.exceptions")
    exceptions.ClientError = ClientError  # ty: ignore[missing-attribute]
    for name, module in (
        ("boto3", boto3),
        ("botocore", botocore),
        ("botocore.config", config),
        ("botocore.exceptions", exceptions),
    ):
        monkeypatch.setitem(sys.modules, name, module)
    monkeypatch.setenv("ESTATE_REGION", "us-east-2")
    monkeypatch.setenv("ESTATE_ENDPOINT", "http://ingot:9000")
    monkeypatch.setenv("ESTATE_DRY_RUN", dry_run)
    out, err = io.StringIO(), io.StringIO()
    monkeypatch.setattr(sys, "stdin", io.StringIO("".join(f"{b}\n" for b in buckets)))
    monkeypatch.setattr(sys, "stdout", out)
    monkeypatch.setattr(sys, "stderr", err)
    try:
        exec(compile(estate.estate_s3_program(), "<estate_s3_program>", "exec"), {})
        status = 0
    except SystemExit as stop:
        status = stop.code if isinstance(stop.code, int) else 1
    finally:
        monkeypatch.undo()
    return S3Run(status, out.getvalue().rstrip("\n"), err.getvalue())


def test_two_new_buckets(monkeypatch):
    s3 = FakeS3()
    run = run_s3(monkeypatch, s3, "0", "estate-p001", "estate-p002")
    assert run.status == 0, "succeeds"
    assert s3.made("client http://ingot:9000 us-east-2"), "reaches Ingot over the filone network"
    assert s3.made("create_bucket estate-p002 us-east-2"), "creates each in the node's region"
    assert s3.made("put_bucket_encryption estate-p001 none"), "sets each one's encryption to none"
    assert run.out == "estate-p001 created set-none\nestate-p002 created set-none", (
        "reports each created and set"
    )


def test_buckets_already_held(monkeypatch):
    s3 = FakeS3(held={"estate-p001": "none", "estate-p002": "AES256"})
    run = run_s3(monkeypatch, s3, "0", "estate-p001", "estate-p002")
    assert run.status == 0, "succeeds"
    assert not any(c.startswith("create_bucket") for c in s3.calls), "creates none"
    assert not any(c.startswith("put_bucket_encryption estate-p001") for c in s3.calls), (
        "leaves a bucket already at none"
    )
    assert s3.made("put_bucket_encryption estate-p002 none"), "sets one that is not"
    assert run.out == "estate-p001 exists none\nestate-p002 exists set-none", "reports each"


def test_a_dry_run(monkeypatch):
    s3 = FakeS3(held={"estate-p001": "AES256"})
    run = run_s3(monkeypatch, s3, "1", "estate-p001", "estate-p002")
    assert run.status == 0, "succeeds"
    assert not any(c.startswith("create_bucket") for c in s3.calls), "creates nothing"
    assert not any(c.startswith("put_bucket_encryption") for c in s3.calls), "sets nothing"
    assert run.out == (
        "estate-p001 exists would-set-none\nestate-p002 would-create would-set-none"
    ), "says what it would do"


def test_a_bucket_the_tenant_holds_that_the_listing_missed(monkeypatch):
    s3 = FakeS3(unlisted={"estate-p001": ""})
    run = run_s3(monkeypatch, s3, "0", "estate-p001", "estate-p002")
    assert run.status == 0, "succeeds"
    assert s3.made("put_bucket_encryption estate-p001 none"), "sets its encryption to none"
    assert s3.made("create_bucket estate-p002 us-east-2"), "goes on to the next"
    assert run.out == "estate-p001 created set-none\nestate-p002 created set-none", "reports each"


def test_another_tenants_bucket(monkeypatch):
    s3 = FakeS3(others={"estate-p002"})
    run = run_s3(monkeypatch, s3, "0", "estate-p001", "estate-p002", "estate-p003")
    assert run.status == 1, "fails"
    assert "estate-p002: another tenant holds it" in run.err.split("\n"), "names the bucket and why"
    assert run.out == "estate-p001 created set-none", "reports the buckets before it"
    assert s3.not_made("estate-p003"), "goes no further"


def test_a_read_back_that_is_not_none(monkeypatch):
    s3 = FakeS3(held={"estate-p001": "AES256"}, sticky={"estate-p001": "AES256"})
    run = run_s3(monkeypatch, s3, "0", "estate-p001")
    assert run.status == 1, "fails"
    assert (
        "estate-p001: its encryption reads back as 'AES256' after it was set to none"
        in run.err.split("\n")
    ), "says what it read"
