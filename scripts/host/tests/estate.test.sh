#!/usr/bin/env bash
# Tests for the estate's bucket helpers in scripts/host/lib/estate.sh and the
# checks create-estate-buckets.sh makes before it touches the node, run from
# any machine:
#
#   scripts/host/tests/estate.test.sh
#
# Covers the bucket names, the bucket list check deploy-import.sh shares, the
# rule that the list only grows, the admin key the script refuses, and the
# Python program that makes the S3 calls, run against a fake boto3: a bucket
# created and its encryption set and read back, a bucket already held left
# alone, one the listing missed that CreateBucket says the tenant already
# holds, a dry run that changes nothing, another tenant's bucket, and a
# read-back that does not say "none".
#
# Needs jq and python3, and no boto3: the fake one comes first on PYTHONPATH.
#
# Plain bash 4.4 or later.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the scripts
# under test find theirs. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/estate-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

failures=0
current=""

pass() { printf '  ok   %s\n' "$current: $1"; }
flunk() {
  printf '  FAIL %s\n' "$current: $1"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then pass "$description"; else flunk "$description"; fi
}
fails() { ! "$@"; }

die() { echo "DIE: $*" >&2; exit 1; }
# shellcheck source=../lib/estate.sh
. "$SCRIPTS/lib/estate.sh"

echo "==> names"

current="estate_bucket_names"
check "names the first three" \
  test "$(estate_bucket_names 1 3 | tr '\n' ' ')" = "estate-p001 estate-p002 estate-p003 "
names="$(estate_bucket_names 1 250)"
check "names 250 from estate-p001" test "$(grep -c . <<<"$names")" -eq 250
check "ends at estate-p250" test "$(tail -n1 <<<"$names")" = estate-p250
check "reads a leading zero as decimal" test "$(estate_bucket_names 008 1)" = estate-p008
check "refuses a count of 0" fails estate_bucket_names 1 0
check "refuses to start at 0" fails estate_bucket_names 0 3
check "refuses a name past three digits" fails estate_bucket_names 998 3
check "refuses a count that is not a number" fails estate_bucket_names 1 lots

echo "==> bucket list"

current="bucket_list_valid"
good=$'estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo'
check "takes a list of buckets and spaces" bucket_list_valid "$good"
why() { bucket_list_valid "$1" || true; }
check "refuses an empty list" test "$(why "")" = "it lists no bucket"
check "refuses a line without a space" \
  test "$(why $'estate-p001 did:key:z6MkOne\nestate-p002')" = "line 2 is not '<bucket> <space DID>'"
check "refuses a line with a third field" \
  test "$(why 'estate-p001 did:key:z6MkOne extra')" = "line 1 is not '<bucket> <space DID>'"
check "refuses a bucket name S3 would refuse" \
  test "$(why 'Estate_P001 did:key:z6MkOne')" = "line 1: 'Estate_P001' is not an S3 bucket name"
check "refuses a space that is not a DID" \
  test "$(why 'estate-p001 z6MkOne')" = "line 1: 'z6MkOne' is not a space DID"
check "refuses a bucket listed twice" \
  test "$(why $'estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo')" = "line 2 lists estate-p001 again"

current="bucket_list_extends"
check "takes any list when none is stored" bucket_list_extends "" "$good"
check "takes the same list" bucket_list_extends "$good" "$good"
check "takes buckets added after the stored ones" \
  bucket_list_extends 'estate-p001 did:key:z6MkOne' "$good"
check "refuses a list that drops a bucket" \
  fails bucket_list_extends "$good" 'estate-p001 did:key:z6MkOne'
check "refuses a list that reorders the buckets" \
  fails bucket_list_extends 'estate-p002 did:key:z6MkTwo' "$good"
check "refuses a stored bucket with another space" \
  fails bucket_list_extends 'estate-p001 did:key:z6MkOther' "$good"
check "refuses a stored space that is only the start of the new one" \
  fails bucket_list_extends 'estate-p001 did:key:z6MkOn' "$good"

echo "==> admin key"

current="estate_admin_key_read"
key() { # key <file> <jq filter applied to a good key>
  jq -n '{accessKeyId: "did:key:z6MkAdmin", secretAccessKey: "uSecret", type: "service",
          expiresAt: "2026-12-14T12:00:00Z",
          permissions: ["s3:CreateBucket", "s3:ListAllMyBuckets",
                        "s3:PutEncryptionConfiguration", "s3:GetEncryptionConfiguration"]}' |
    jq "$2" >"$WORK/$1"
}
problem() { estate_admin_key_read "$1" || true; echo "$ESTATE_ADMIN_KEY_PROBLEM"; }

key good.json .
estate_admin_key_read "$WORK/good.json" || true
check "reads the key id" test "$ESTATE_ADMIN_KEY_ID" = did:key:z6MkAdmin
check "reads the secret" test "$ESTATE_ADMIN_SECRET" = uSecret
check "reads the expiry" test "$ESTATE_ADMIN_EXPIRES" = 2026-12-14T12:00:00Z
check "takes a key with an expiry and every permission" estate_admin_key_read "$WORK/good.json"

check "refuses a file that is not there" \
  test "$(problem "$WORK/missing.json")" = "$WORK/missing.json does not read"
printf 'not json\n' >"$WORK/text.json"
check "refuses a file that is not JSON" \
  test "$(problem "$WORK/text.json")" = "$WORK/text.json is not the JSON Hilt prints for a new key"
key listed.json 'del(.secretAccessKey)'
check "refuses a key listed without its secret" \
  test "$(problem "$WORK/listed.json")" = "$WORK/listed.json holds no key pair; Hilt prints the secret only when it creates the key"
key forever.json '.expiresAt = null'
check "refuses a key that never expires" \
  test "$(problem "$WORK/forever.json")" = "the key never expires; the admin key must be short-lived (create it with --expires-at)"
key principal.json '.principalId = "user-1" | del(.permissions)'
check "refuses a key bound to a principal" \
  test "$(problem "$WORK/principal.json")" = "the key is bound to a principal, and no policy grants a principal's key bucket creation"
key estate.json '.permissions = ["s3:ListAllMyBuckets", "s3:GetEncryptionConfiguration"]'
check "refuses a key that cannot create buckets or set their encryption" \
  test "$(problem "$WORK/estate.json")" = "the key lacks s3:CreateBucket s3:PutEncryptionConfiguration"

current="create-estate-buckets.sh"
out="$WORK/script.out"
run_script() { bash "$SCRIPTS/create-estate-buckets.sh" "$@" >"$out" 2>&1; }
check "refuses to run without an admin key" fails run_script --count 3
check "says so" grep -q "no admin key" "$out"
check "refuses to run with a key that never expires, before touching the node" \
  fails run_script --count 3 --admin-key-file "$WORK/forever.json"
check "names the reason" grep -q "refusing to run with the admin key in .*: the key never expires" "$out"
check "refuses a count past estate-p999" \
  fails run_script --count 1000 --admin-key-file "$WORK/good.json"

echo "==> S3 calls"

# A fake boto3 and botocore: the S3 client keeps the tenant's buckets and their
# default encryption from $FAKE_S3, a JSON file, and appends every call to
# $FAKE_S3_CALLS. "others" are buckets another tenant holds; "sticky" are
# buckets whose encryption reads back as the value given whatever is set;
# "unlisted" are the tenant's buckets that ListBuckets misses, so CreateBucket
# answers BucketAlreadyOwnedByYou.
PY="$WORK/py"
mkdir -p "$PY/boto3" "$PY/botocore"
: >"$PY/botocore/__init__.py"
cat >"$PY/botocore/config.py" <<'FAKE'
class Config(object):
    def __init__(self, **kwargs):
        self.kwargs = kwargs
FAKE
cat >"$PY/botocore/exceptions.py" <<'FAKE'
class ClientError(Exception):
    def __init__(self, response, operation):
        Exception.__init__(self, "%s: %s" % (operation, response["Error"]["Code"]))
        self.response = response
FAKE
cat >"$PY/boto3/__init__.py" <<'FAKE'
import json
import os

from botocore.exceptions import ClientError


class _S3(object):
    def __init__(self, endpoint_url, region_name):
        with open(os.environ["FAKE_S3"]) as handle:
            state = json.load(handle)
        self.held = state.get("held", {})
        self.others = set(state.get("others", []))
        self.sticky = state.get("sticky", {})
        self.unlisted = state.get("unlisted", {})
        self._call("client", endpoint_url, region_name)

    def _call(self, *words):
        with open(os.environ["FAKE_S3_CALLS"], "a") as handle:
            handle.write(" ".join(words) + "\n")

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
            raise ClientError({"Error": {"Code": "ServerSideEncryptionConfigurationNotFoundError"}},
                              "GetBucketEncryption")
        return {"ServerSideEncryptionConfiguration": {"Rules": [
            {"ApplyServerSideEncryptionByDefault": {"SSEAlgorithm": algorithm}}]}}

    def put_bucket_encryption(self, Bucket, ServerSideEncryptionConfiguration):
        algorithm = ServerSideEncryptionConfiguration["Rules"][0][
            "ApplyServerSideEncryptionByDefault"]["SSEAlgorithm"]
        self._call("put_bucket_encryption", Bucket, algorithm)
        self.held[Bucket] = algorithm


def client(service, endpoint_url=None, region_name=None, config=None):
    assert service == "s3"
    return _S3(endpoint_url, region_name)
FAKE

case_count=0
# s3 <description> <dry run> <state JSON> <bucket>...: run the program on the
# buckets, leaving its output in $s3_out, its errors in $s3_err and its calls
# in $s3_calls.
s3() {
  current="$1"
  local dry_run="$2" state="$3"
  shift 3
  case_count=$((case_count + 1))
  s3_out="$WORK/s3-$case_count.out" s3_err="$WORK/s3-$case_count.err"
  s3_calls="$WORK/s3-$case_count.calls"
  printf '%s\n' "$state" >"$WORK/s3-$case_count.json"
  : >"$s3_calls"
  status=0
  printf '%s\n' "$@" |
    PYTHONPATH="$PY" FAKE_S3="$WORK/s3-$case_count.json" FAKE_S3_CALLS="$s3_calls" \
    ESTATE_REGION=us-east-2 ESTATE_ENDPOINT=http://ingot:9000 ESTATE_DRY_RUN="$dry_run" \
    python3 -c "$(estate_s3_program)" >"$s3_out" 2>"$s3_err" || status=$?
}
output_is() { test "$(cat "$s3_out")" = "$1"; }
made() { grep -qxF "$1" "$s3_calls"; }
not_made() { ! grep -q "$1" "$s3_calls"; }

s3 "two new buckets" 0 '{}' estate-p001 estate-p002
check "succeeds" test "$status" -eq 0
check "reaches Ingot over the filone network" made "client http://ingot:9000 us-east-2"
check "creates each in the node's region" made "create_bucket estate-p002 us-east-2"
check "sets each one's encryption to none" made "put_bucket_encryption estate-p001 none"
check "reports each created and set" output_is $'estate-p001 created set-none\nestate-p002 created set-none'

s3 "buckets already held" 0 '{"held": {"estate-p001": "none", "estate-p002": "AES256"}}' \
  estate-p001 estate-p002
check "succeeds" test "$status" -eq 0
check "creates none" not_made "^create_bucket"
check "leaves a bucket already at none" not_made "^put_bucket_encryption estate-p001"
check "sets one that is not" made "put_bucket_encryption estate-p002 none"
check "reports each" output_is $'estate-p001 exists none\nestate-p002 exists set-none'

s3 "a dry run" 1 '{"held": {"estate-p001": "AES256"}}' estate-p001 estate-p002
check "succeeds" test "$status" -eq 0
check "creates nothing" not_made "^create_bucket"
check "sets nothing" not_made "^put_bucket_encryption"
check "says what it would do" \
  output_is $'estate-p001 exists would-set-none\nestate-p002 would-create would-set-none'

s3 "a bucket the tenant holds that the listing missed" 0 '{"unlisted": {"estate-p001": ""}}' \
  estate-p001 estate-p002
check "succeeds" test "$status" -eq 0
check "sets its encryption to none" made "put_bucket_encryption estate-p001 none"
check "goes on to the next" made "create_bucket estate-p002 us-east-2"
check "reports each" output_is $'estate-p001 created set-none\nestate-p002 created set-none'

s3 "another tenant's bucket" 0 '{"others": ["estate-p002"]}' estate-p001 estate-p002 estate-p003
check "fails" test "$status" -eq 1
check "names the bucket and why" grep -qxF "estate-p002: another tenant holds it" "$s3_err"
check "reports the buckets before it" output_is "estate-p001 created set-none"
check "goes no further" not_made "estate-p003"

s3 "a read-back that is not none" 0 '{"held": {"estate-p001": "AES256"}, "sticky": {"estate-p001": "AES256"}}' \
  estate-p001
check "fails" test "$status" -eq 1
check "says what it read" \
  grep -qxF "estate-p001: its encryption reads back as 'AES256' after it was set to none" "$s3_err"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
