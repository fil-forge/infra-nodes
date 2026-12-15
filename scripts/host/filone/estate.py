"""The estate's buckets: their names, the list the import service assigns
accounts from, the short-lived admin key that creates them, and the S3 calls
that create them and set their encryption. The Python form of lib/estate.sh.

The list is one "<bucket> <space DID>" line a bucket, in fill order, the
format of the import service's IST1_PACK_S3_BUCKETS_FILE. It lives in the
node's OpenBao at import-service#buckets: create-estate-buckets.py writes it
and deploy-import.py renders it into the service's secrets directory.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field

from filone import import_service
from filone.node import Node
from filone.system import CAPTURE, PASS, Die, Host, Result

ESTATE_BUCKETS_BAO_PATH = "import-service"
ESTATE_BUCKETS_BAO_FIELD = "buckets"

# What the admin key must hold to create a bucket, list the tenant's buckets,
# and set and read back a bucket's encryption.
ESTATE_ADMIN_PERMISSIONS = (
    "s3:CreateBucket s3:ListAllMyBuckets"
    " s3:PutEncryptionConfiguration s3:GetEncryptionConfiguration"
)

_WHOLE = re.compile(r"[0-9]{1,3}")
_BUCKET = re.compile(r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]")
# [^[:space:]] in the C locale: anything but space, \t, \n, \v, \f and \r.
SPACE_DID = re.compile(r"did:[a-z0-9]+:[^ \t\n\v\f\r]+")
_ESTATE_NAME = re.compile(r"estate-p[0-9]{3}")


def read_fields(line: str, count: int) -> list[str]:
    """`read -r a b c <<<"$line"` with the default IFS: count words, the last taking the rest.

    Leading and trailing blanks go, words split on runs of spaces and tabs,
    and a variable with nothing left for it is empty.
    """
    rest = line.strip(" \t\n")
    words: list[str] = []
    while len(words) < count - 1 and rest:
        parts = re.split(r"[ \t\n]+", rest, maxsplit=1)
        words.append(parts[0])
        rest = parts[1] if len(parts) > 1 else ""
    words.append(rest)
    return words + [""] * (count - len(words))


def awk_fields(line: str) -> list[str]:
    """A line's fields as awk splits them by default."""
    return [word for word in re.split(r"[ \t\n]+", line) if word]


def count_lines(text: str) -> int:
    """`grep -c . <<<"$text"`: the lines with anything on them."""
    return sum(1 for line in text.split("\n") if line)


# --- Names and the list --------------------------------------------------------


def estate_bucket_names(first: str, count: str) -> list[str] | None:
    """estate-p<first> to estate-p<first+count-1>, three digits each.

    None, where the bash printed nothing and failed, unless both are whole
    numbers, first is at least 1, count at least 1, and the last name fits in
    three digits. A leading zero is read as decimal.
    """
    if not (_WHOLE.fullmatch(first) and _WHOLE.fullmatch(count)):
        return None
    start, number = int(first, 10), int(count, 10)
    if not (start >= 1 and number >= 1 and start + number - 1 <= 999):
        return None
    return [f"estate-p{index:03d}" for index in range(start, start + number)]


def bucket_list_valid(text: str) -> str | None:
    """What is wrong with a bucket list, or None for one the import service would read.

    At least one line, each "<bucket> <space DID>", the bucket an S3 bucket
    name and listed once. The rules are storage/pack_placement.py's
    read_bucket_file, so a list that passes here does not stop the service at
    start. This list carries no comments.
    """
    if not text:
        return "it lists no bucket"
    seen: set[str] = set()
    # `while read -r line; done <<<"$1"`: the here-string adds the newline that
    # ends the last line, so every line of text is read, a final empty one too.
    for number, line in enumerate(text.split("\n"), start=1):
        bucket, space, extra = read_fields(line, 3)
        if not space or extra:
            return f"line {number} is not '<bucket> <space DID>'"
        if not _BUCKET.fullmatch(bucket):
            return f"line {number}: '{bucket}' is not an S3 bucket name"
        if not SPACE_DID.fullmatch(space):
            return f"line {number}: '{space}' is not a space DID"
        if bucket in seen:
            return f"line {number} lists {bucket} again"
        seen.add(bucket)
    return None


def bucket_list_extends(old: str, new: str) -> bool:
    """Whether new keeps every line of old, in order, at its start.

    The buckets already listed keep their place and their space, and new ones
    come after them. The import service fills buckets in list order and
    records each account's bucket in the ledger, so a list that reorders or
    drops a bucket, or names a bucket with another space, no longer describes
    what it assigned.
    """
    return not old or new == old or new.startswith(old + "\n")


# --- The admin key -------------------------------------------------------------


@dataclass
class AdminKey:
    """The admin key Hilt printed when it created it, or why it was refused.

    problem is empty for a key the script may run with. The secret is never
    printed, so it stays out of repr.
    """

    key_id: str = ""
    secret: str = field(default="", repr=False)
    expires: str = ""
    problem: str = ""

    @property
    def ok(self) -> bool:
        return not self.problem


def _jq_raw(value: object) -> str:
    """A value as `jq -r` prints it, for the values a key file can hold."""
    if isinstance(value, str):
        return value
    if value is True:
        return "true"
    if value is None or value is False:
        return "null"
    return json.dumps(value, separators=(",", ":"))


def _key_fields(text: str) -> str | None:
    """What estate.sh's jq program printed for the file's text, or None where jq failed.

    One field a line, in a fixed order, with the permissions last on one line,
    for each JSON value in the file, as jq reads a stream of them. A field
    `// ""` leaves empty when it is null or false.
    """
    decoder = json.JSONDecoder()
    out: list[str] = []
    index = 0
    while True:
        while index < len(text) and text[index] in " \t\n\r":
            index += 1
        if index == len(text):
            break
        try:
            value, index = decoder.raw_decode(text, index)
        except ValueError:
            return None
        if value is None:
            value = {}
        if not isinstance(value, dict):
            return None

        def get(name: str, key: dict[str, object] = value) -> object:
            found = key.get(name)
            return "" if found is None or found is False else found

        permissions = get("permissions") or []
        if not isinstance(permissions, list):
            return None
        if any(isinstance(item, (dict, list)) for item in permissions):
            return None
        joined = " ".join("" if item is None else _jq_raw(item) for item in permissions)
        for name in ("accessKeyId", "secretAccessKey", "expiresAt", "principalId"):
            out.append(_jq_raw(get(name)))
        out.append(joined)
    return "".join(line + "\n" for line in out)


def estate_admin_key_read(h: Host, file: str) -> AdminKey:
    """Read the admin key from the JSON of `hilt client access-key create`.

    Refused, with the reason in problem, on a file that does not read, a key
    pair missing, a key bound to a principal, a key that never expires, or a
    key missing any of ESTATE_ADMIN_PERMISSIONS.
    """
    key = AdminKey()
    try:
        text = h.files.read_text(file)
    except IsADirectoryError:
        # [ -r ] passes on a directory, and jq then fails on it.
        key.problem = f"{file} is not the JSON Hilt prints for a new key"
        return key
    except OSError:
        key.problem = f"{file} does not read"
        return key
    printed = _key_fields(text)
    if printed is None:
        key.problem = f"{file} is not the JSON Hilt prints for a new key"
        return key
    # $(...) strips the trailing newlines, and the reads take one line each.
    lines = printed.rstrip("\n").split("\n")
    lines += [""] * (5 - len(lines))
    key.key_id, key.secret, key.expires, principal, permissions = lines[:5]
    if not key.key_id or not key.secret:
        key.problem = (
            f"{file} holds no key pair; Hilt prints the secret only when it creates the key"
        )
        return key
    if principal:
        key.problem = (
            "the key is bound to a principal, and no policy grants a principal's key"
            " bucket creation"
        )
        return key
    if not key.expires:
        key.problem = (
            "the key never expires; the admin key must be short-lived (create it with --expires-at)"
        )
        return key
    missing = "".join(
        f" {permission}"
        for permission in ESTATE_ADMIN_PERMISSIONS.split()
        if f" {permission} " not in f" {permissions} "
    )
    if missing:
        key.problem = f"the key lacks{missing}"
    return key


# --- The S3 calls --------------------------------------------------------------

# The Python program that makes the S3 calls, run by estate_s3 with the boto3
# the import service's own image carries. Bucket names come in on stdin, one a
# line. For each, in order, it prints "<bucket> <bucket state> <encryption
# state>":
#
#   bucket state      exists, created, or would-create
#   encryption state  none, set-none, or would-set-none
#
# A bucket the tenant does not hold is created. A bucket whose default
# encryption is not "none" has it set to "none" and read back, and a read-back
# that says anything else stops the run. With ESTATE_DRY_RUN=1 it creates and
# sets nothing, and says what it would do. A bucket another tenant holds, or
# any S3 error, stops the run with the bucket named on stderr and exit status
# 1, after the lines of the buckets before it.
#
# Byte for byte the program estate.sh passed, without the final newline that
# its $(estate_s3_program) dropped.
ESTATE_S3_PROGRAM = """import os
import sys

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

NONE = {"Rules": [{"ApplyServerSideEncryptionByDefault": {"SSEAlgorithm": "none"}}]}


class Refused(Exception):
    pass


def code(err):
    return err.response.get("Error", {}).get("Code", "")


def algorithm(s3, bucket):
    try:
        answer = s3.get_bucket_encryption(Bucket=bucket)
    except ClientError as err:
        if code(err) == "ServerSideEncryptionConfigurationNotFoundError":
            return ""
        raise
    rules = answer.get("ServerSideEncryptionConfiguration", {}).get("Rules", [])
    if not rules:
        return ""
    return rules[0].get("ApplyServerSideEncryptionByDefault", {}).get("SSEAlgorithm", "")


def prepare(s3, bucket, held, region, dry_run):
    if bucket not in held:
        if dry_run:
            return "would-create would-set-none"
        try:
            # As `aws s3 mb` sends it, outside us-east-1.
            s3.create_bucket(Bucket=bucket,
                             CreateBucketConfiguration={"LocationConstraint": region})
        except ClientError as err:
            if code(err) != "BucketAlreadyOwnedByYou":
                if code(err) == "BucketAlreadyExists":
                    raise Refused("another tenant holds it")
                raise
        state = "created"
    else:
        state = "exists"
    found = algorithm(s3, bucket)
    if found == "none":
        return state + " none"
    if dry_run:
        return state + " would-set-none"
    s3.put_bucket_encryption(Bucket=bucket, ServerSideEncryptionConfiguration=NONE)
    found = algorithm(s3, bucket)
    if found != "none":
        raise Refused("its encryption reads back as %r after it was set to none" % (found,))
    return state + " set-none"


def main():
    region = os.environ["ESTATE_REGION"]
    dry_run = os.environ.get("ESTATE_DRY_RUN") == "1"
    s3 = boto3.client(
        "s3", endpoint_url=os.environ["ESTATE_ENDPOINT"], region_name=region,
        config=Config(s3={"addressing_style": "path"},
                      retries={"max_attempts": 5, "mode": "standard"}))
    names = sys.stdin.read().split()
    held = set(b["Name"] for b in s3.list_buckets().get("Buckets", []))
    for bucket in names:
        try:
            print("%s %s" % (bucket, prepare(s3, bucket, held, region, dry_run)))
        except (Refused, ClientError) as err:
            sys.stdout.flush()
            sys.stderr.write("%s: %s\\n" % (bucket, err))
            return 1
        sys.stdout.flush()
    return 0


sys.exit(main())"""


def estate_s3_program() -> str:
    """The program estate_s3 runs. See ESTATE_S3_PROGRAM."""
    return ESTATE_S3_PROGRAM


def estate_s3(n: Node, key_id: str, secret: str, dry_run: bool, names: list[str]) -> Result:
    """Run estate_s3_program on names in a throwaway container of the import service's image.

    On the filone network, so it reaches Ingot at http://ingot:9000 as the
    service does. The key pair goes in by name from docker's environment,
    never in its argv. The program's lines are the Result's stdout, and its
    errors its stderr.
    """
    image = import_service.import_service_image(n)
    return n.h.run(
        "docker",
        "run",
        "--rm",
        "-i",
        "--network",
        "filone",
        "--read-only",
        "--cap-drop",
        "ALL",
        "--security-opt",
        "no-new-privileges:true",
        "--entrypoint",
        "python3",
        "-e",
        "AWS_ACCESS_KEY_ID",
        "-e",
        "AWS_SECRET_ACCESS_KEY",
        "-e",
        "ESTATE_DRY_RUN",
        "-e",
        "ESTATE_REGION",
        "-e",
        "ESTATE_ENDPOINT",
        image,
        "-c",
        estate_s3_program(),
        extra_env={
            "AWS_ACCESS_KEY_ID": key_id,
            "AWS_SECRET_ACCESS_KEY": secret,
            "ESTATE_DRY_RUN": "1" if dry_run else "0",
            "ESTATE_REGION": n.var("REGION_LABEL"),
            "ESTATE_ENDPOINT": "http://ingot:9000",
        },
        # <<<"$names": one a line, and the here-string's final newline.
        input="\n".join(names) + "\n",
        stdout=CAPTURE,
        stderr=CAPTURE,
    )


def estate_bucket_spaces(h: Host, buckets: list[str]) -> list[str]:
    """ "<bucket> <space DID> <tenant DID>" for each named bucket Ingot's database holds.

    Ordered by name. Hilt mints a bucket's space when it creates the bucket
    and Ingot records it; no S3 call returns it. Over the Postgres container's
    socket, as admin, as stamp_postgres_wal queries it. The names go into the
    SQL, so only names estate_bucket_names makes are taken.
    """
    names = ""
    for bucket in buckets:
        if not _ESTATE_NAME.fullmatch(bucket):
            raise Die(f"'{bucket}' is not an estate bucket name")
        names += f"{',' if names else ''}'{bucket}'"
    container = h.run(
        "docker",
        "ps",
        "-q",
        "--filter",
        "label=com.docker.compose.project=filone-platform",
        "--filter",
        "label=com.docker.compose.service=postgres",
        stderr=PASS,
    ).out
    if not container:
        raise Die("Postgres is not running; deploy the platform first")
    result = h.run(
        "docker",
        "exec",
        container,
        "psql",
        "-X",
        "-U",
        "admin",
        "-d",
        "ingot",
        "-v",
        "ON_ERROR_STOP=1",
        "-At",
        "-F",
        " ",
        "-c",
        f"SELECT name, space, tenant FROM ingot.buckets WHERE name IN ({names}) ORDER BY name",
        stderr=PASS,
    )
    if not result.ok:
        raise Die("could not read the buckets' spaces from Ingot's database")
    return result.out.split("\n") if result.out else []
