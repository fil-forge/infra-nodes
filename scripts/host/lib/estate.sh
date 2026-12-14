#!/usr/bin/env bash
# The estate's buckets: their names, the list the import service assigns
# accounts from, the short-lived admin key that creates them, and the S3 calls
# that create them and set their encryption.
#
# Sourced by lib.sh, never on its own. The functions here use lib.sh's
# variables and helpers, such as die and import_service_image, which are all
# defined by the time any of them is called.
#
# The list is one "<bucket> <space DID>" line a bucket, in fill order, the
# format of the import service's IST1_PACK_S3_BUCKETS_FILE. It lives in the
# node's OpenBao at import-service#buckets: create-estate-buckets.sh writes it
# and deploy-import.sh renders it into the service's secrets directory.

# shellcheck shell=bash
# SC2154: filone_init reads the node's node.env, which sets REGION_LABEL.
# shellcheck disable=SC2154

ESTATE_BUCKETS_BAO_PATH=import-service
ESTATE_BUCKETS_BAO_FIELD=buckets

# What the admin key must hold to create a bucket, list the tenant's buckets,
# and set and read back a bucket's encryption.
ESTATE_ADMIN_PERMISSIONS="s3:CreateBucket s3:ListAllMyBuckets s3:PutEncryptionConfiguration s3:GetEncryptionConfiguration"

# Print estate-p<first> to estate-p<first+count-1>, three digits each, one a
# line. Fails, printing nothing, unless both are whole numbers, first is at
# least 1, count at least 1, and the last name fits in three digits.
#
# Usage: estate_bucket_names <first> <count>
estate_bucket_names() {
  local first="$1" count="$2" n
  [[ "$first" =~ ^[0-9]{1,3}$ ]] && [[ "$count" =~ ^[0-9]{1,3}$ ]] || return 1
  first=$((10#$first)) count=$((10#$count))
  [ "$first" -ge 1 ] && [ "$count" -ge 1 ] && [ $((first + count - 1)) -le 999 ] || return 1
  for ((n = first; n < first + count; n++)); do
    printf 'estate-p%03d\n' "$n"
  done
}

# Succeed on a bucket list the import service would read: at least one line,
# each "<bucket> <space DID>", the bucket an S3 bucket name and listed once.
# The rules are storage/pack_placement.py's read_bucket_file, so a list that
# passes here does not stop the service at start. This list carries no
# comments. On a list that fails, print what is wrong with it.
#
# Usage: bucket_list_valid <list>
bucket_list_valid() {
  local line bucket space extra n=0 seen=" "
  [ -n "$1" ] || { echo "it lists no bucket"; return 1; }
  while IFS= read -r line; do
    n=$((n + 1))
    bucket="" space="" extra=""
    read -r bucket space extra <<<"$line" || true
    if [ -z "$space" ] || [ -n "$extra" ]; then
      echo "line $n is not '<bucket> <space DID>'"
      return 1
    fi
    if [[ ! "$bucket" =~ ^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$ ]]; then
      echo "line $n: '$bucket' is not an S3 bucket name"
      return 1
    fi
    if [[ ! "$space" =~ ^did:[a-z0-9]+:[^[:space:]]+$ ]]; then
      echo "line $n: '$space' is not a space DID"
      return 1
    fi
    if [[ "$seen" == *" $bucket "* ]]; then
      echo "line $n lists $bucket again"
      return 1
    fi
    seen+="$bucket "
  done <<<"$1"
}

# Succeed when <new> keeps every line of <old>, in order, at its start: the
# buckets already listed keep their place and their space, and new ones come
# after them. The import service fills buckets in list order and records each
# account's bucket in the ledger, so a list that reorders or drops a bucket, or
# names a bucket with another space, no longer describes what it assigned.
#
# Usage: bucket_list_extends <old> <new>
bucket_list_extends() {
  [ -n "$1" ] || return 0
  case "$2" in
    "$1" | "$1"$'\n'*) return 0 ;;
  esac
  return 1
}

# Read the admin key Hilt printed when it created it, the JSON of `hilt client
# access-key create`, into ESTATE_ADMIN_KEY_ID and ESTATE_ADMIN_SECRET, and its
# expiry into ESTATE_ADMIN_EXPIRES. Fails on a file that does not read, a key
# pair missing, a key bound to a principal, a key that never expires, or a key
# missing any of ESTATE_ADMIN_PERMISSIONS, with the reason in
# ESTATE_ADMIN_KEY_PROBLEM. The secret is never printed.
#
# Usage: estate_admin_key_read <file>
estate_admin_key_read() {
  local file="$1" fields principal permissions permission missing=""
  ESTATE_ADMIN_KEY_ID="" ESTATE_ADMIN_SECRET="" ESTATE_ADMIN_EXPIRES="" ESTATE_ADMIN_KEY_PROBLEM=""
  [ -r "$file" ] || { ESTATE_ADMIN_KEY_PROBLEM="$file does not read"; return 1; }
  # One field a line, in a fixed order, with the permissions last on one line.
  if ! fields="$(jq -r '
      [ (.accessKeyId // ""), (.secretAccessKey // ""), (.expiresAt // ""),
        (.principalId // ""), ((.permissions // []) | join(" ")) ] | .[]
    ' "$file" 2>/dev/null)"; then
    ESTATE_ADMIN_KEY_PROBLEM="$file is not the JSON Hilt prints for a new key"
    return 1
  fi
  {
    IFS= read -r ESTATE_ADMIN_KEY_ID
    IFS= read -r ESTATE_ADMIN_SECRET
    IFS= read -r ESTATE_ADMIN_EXPIRES
    IFS= read -r principal
    IFS= read -r permissions
  } <<<"$fields"
  if [ -z "$ESTATE_ADMIN_KEY_ID" ] || [ -z "$ESTATE_ADMIN_SECRET" ]; then
    ESTATE_ADMIN_KEY_PROBLEM="$file holds no key pair; Hilt prints the secret only when it creates the key"
    return 1
  fi
  if [ -n "$principal" ]; then
    ESTATE_ADMIN_KEY_PROBLEM="the key is bound to a principal, and no policy grants a principal's key bucket creation"
    return 1
  fi
  if [ -z "$ESTATE_ADMIN_EXPIRES" ]; then
    ESTATE_ADMIN_KEY_PROBLEM="the key never expires; the admin key must be short-lived (create it with --expires-at)"
    return 1
  fi
  for permission in $ESTATE_ADMIN_PERMISSIONS; do
    [[ " $permissions " == *" $permission "* ]] || missing+=" $permission"
  done
  if [ -n "$missing" ]; then
    ESTATE_ADMIN_KEY_PROBLEM="the key lacks$missing"
    return 1
  fi
}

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
estate_s3_program() {
  cat <<'PY'
import os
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
            sys.stderr.write("%s: %s\n" % (bucket, err))
            return 1
        sys.stdout.flush()
    return 0


sys.exit(main())
PY
}

# Run estate_s3_program in a throwaway container of the import service's image,
# on the filone network, so it reaches Ingot at http://ingot:9000 as the
# service does. The key pair goes in by name from this function's environment,
# never in docker's argv. Bucket names on stdin; its lines on stdout.
#
# Usage: estate_s3 <access key id> <secret> <dry run: 0 or 1>
estate_s3() {
  local image
  image="$(import_service_image)"
  AWS_ACCESS_KEY_ID="$1" AWS_SECRET_ACCESS_KEY="$2" ESTATE_DRY_RUN="$3" \
    ESTATE_REGION="$REGION_LABEL" ESTATE_ENDPOINT=http://ingot:9000 \
    docker run --rm -i --network filone --read-only --cap-drop ALL \
    --security-opt no-new-privileges:true --entrypoint python3 \
    -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e ESTATE_DRY_RUN \
    -e ESTATE_REGION -e ESTATE_ENDPOINT \
    "$image" -c "$(estate_s3_program)"
}

# Print "<bucket> <space DID> <tenant DID>" for each named bucket Ingot's own
# database holds, ordered by name. Hilt mints a bucket's space when it creates
# the bucket and Ingot records it; no S3 call returns it. Over the Postgres
# container's socket, as admin, as stamp_postgres_wal queries it. The names go
# into the SQL, so only names estate_bucket_names makes are taken.
#
# Usage: estate_bucket_spaces <bucket>...
estate_bucket_spaces() {
  local container names="" bucket
  for bucket in "$@"; do
    [[ "$bucket" =~ ^estate-p[0-9]{3}$ ]] || die "'$bucket' is not an estate bucket name"
    names+="${names:+,}'$bucket'"
  done
  container="$(docker ps -q --filter label=com.docker.compose.project=filone-platform \
    --filter label=com.docker.compose.service=postgres)"
  [ -n "$container" ] || die "Postgres is not running; deploy the platform first"
  docker exec "$container" psql -X -U admin -d ingot -v ON_ERROR_STOP=1 -At -F ' ' -c \
    "SELECT name, space, tenant FROM ingot.buckets WHERE name IN ($names) ORDER BY name" ||
    die "could not read the buckets' spaces from Ingot's database"
}
