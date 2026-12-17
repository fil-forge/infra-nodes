#!/usr/bin/env bash
# Load a node's Piris with enough new roots to fill AddRoots batches, to check
# that a transaction of pdp.aggregation.manager.batch_size roots lands on
# chain. Run it against staging after changing
# PIRI_PDP_AGGREGATION_MANAGER_BATCH_SIZE there and before copying the value
# to prod.
#
# Usage:
#   scripts/dev/addroots-load-test.sh <node>
#   scripts/dev/addroots-load-test.sh <node> --cleanup
#
# Example:
#   export HILT_PARTNER_KEY="$(AWS_PROFILE=filone-sandbox AWS_REGION=us-east-2 \
#     aws ssm get-parameter --name /forge-central/staging/hilt/partner-key \
#     --with-decryption --query Parameter.Value --output text)"
#   export E2E_RUN_ID=loadtest1
#   scripts/dev/addroots-load-test.sh staging/eu-central-3
#   scripts/dev/addroots-load-test.sh staging/eu-central-3 --cleanup
#
# The test runs e2e-test.sh to create a tenant and a bucket, then uploads
# random objects to the bucket in parallel. Ingot splits each object into
# pieces across the node's Piris, and each Piri folds the pieces it gets into
# roots. On staging/eu-central-3 on 2026-12-17, 600 objects of 16 MiB were
# about 1,300 blobs and 450 roots on each of its six Piris, arriving at about
# 12 roots a minute from a 10 MiB/s uplink.
#
# Piri holds an accepted blob for pdp.aggregation.commp.delay, 10 minutes on
# staging. It then sends a batch as soon as batch_size roots are queued, and
# otherwise sends the roots that are queued once every
# pdp.aggregation.manager.poll_interval, 30 seconds by default. At 12 roots a
# minute the largest transaction carried 20 roots, so for the test set
# PIRI_PDP_AGGREGATION_MANAGER_POLL_INTERVAL on the node to longer than the
# roots take to queue, 30m for a batch of 200, and remove it afterwards.
#
# The script prints the Grafana queries that show the result. The test passed
# when:
#   - every Piri's largest `added roots` count equals the batch size
#   - there are no `failed to add roots` lines
#
# --cleanup deletes the objects, then runs e2e-test.sh --cleanup, which deletes
# the bucket and the tenant. Run it only once no Piri has a blob held, due or
# waiting, which the last query shows: deleting an object sooner removes its
# blobs before they are added. The tenant's S3 key expires 2 hours after the
# test starts, so clean up within that time.
#
# Environment:
#   HILT_PARTNER_KEY  bearer key for the node's Hilt Tenant API; never printed
#   E2E_RUN_ID        names the tenant and bucket, as for e2e-test.sh
#   E2E_STATE_DIR     where e2e-test.sh keeps the S3 key; the same for both runs
#   LOAD_OBJECTS      objects to upload; default 600
#   LOAD_OBJECT_MIB   size of each object in MiB; default 16
#   LOAD_PARALLEL     uploads in flight at once; default 32
#
# Prerequisites:
#   - curl, jq and the AWS CLI v2
set -euo pipefail

usage="usage: scripts/dev/addroots-load-test.sh <node> [--cleanup]"
case "${1-}" in
  -h|--help) sed -n '2,55p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  "")        echo "$usage" >&2; exit 2 ;;
  -*)        echo "unknown option: $1" >&2; exit 2 ;;
esac

NODE="$1"
MODE="${2-test}"
case "$MODE" in
  test) ;;
  --cleanup) MODE=cleanup ;;
  *) echo "ERROR: unexpected argument: $MODE" >&2; exit 2 ;;
esac

die() { echo "ERROR: $1" >&2; exit 1; }

[ -n "${E2E_RUN_ID-}" ] || die "set E2E_RUN_ID to name this run's tenant and bucket"

OBJECTS="${LOAD_OBJECTS:-600}"
OBJECT_MIB="${LOAD_OBJECT_MIB:-16}"
PARALLEL="${LOAD_PARALLEL:-32}"
for n in "$OBJECTS" "$OBJECT_MIB" "$PARALLEL"; do
  [[ "$n" =~ ^[1-9][0-9]*$ ]] || die "LOAD_OBJECTS, LOAD_OBJECT_MIB and LOAD_PARALLEL must be positive numbers"
done

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

# The names e2e-test.sh derives from the same inputs.
BUCKET="infra-nodes-e2e-${NODE//\//-}-$E2E_RUN_ID"
STATE="${E2E_STATE_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/filone-e2e-$BUCKET}"
PREFIX="addroots-load-test"

# use_tenant_key — point the S3 client at the files e2e-test.sh left, and at
# nothing else: an operator's own AWS profile or region in the environment
# takes precedence over them, and Ingot then rejects the requests.
use_tenant_key() {
  [ -f "$STATE/aws-credentials" ] || die "no S3 key in $STATE; was the test run with this E2E_RUN_ID and E2E_STATE_DIR?"
  unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_PROFILE \
    AWS_DEFAULT_PROFILE AWS_REGION AWS_DEFAULT_REGION AWS_ENDPOINT_URL AWS_ENDPOINT_URL_S3
  export AWS_CONFIG_FILE="$STATE/aws-config"
  export AWS_SHARED_CREDENTIALS_FILE="$STATE/aws-credentials"
  export AWS_EC2_METADATA_DISABLED=true
  export AWS_PAGER=""
}

if [ "$MODE" = cleanup ]; then
  # Only where the end-to-end test recorded the bucket and left a key, so a
  # cleanup after a failed setup, or a second one after the bucket has gone,
  # still reaches e2e-test.sh, which deletes whatever is left.
  if [ -f "$STATE/bucket" ] && [ -f "$STATE/aws-credentials" ]; then
    (
      use_tenant_key
      if err="$(aws s3 rm "s3://$BUCKET/$PREFIX/" --recursive --only-show-errors 2>&1)"; then
        echo "Deleted the load test's objects from $BUCKET"
      elif grep -q NoSuchBucket <<<"$err"; then
        echo "The bucket $BUCKET does not exist"
      else
        die "delete the load test's objects — $(tail -3 <<<"$err" | tr '\n' ' ')"
      fi
    )
    echo
  fi
  exec scripts/ci/e2e-test.sh "$NODE" --cleanup
fi

scripts/ci/e2e-test.sh "$NODE"
echo
use_tenant_key

SIZE=$((OBJECT_MIB * 1024 * 1024))
FAILED="$STATE/addroots-load-test.failed"
: >"$FAILED"

# upload_one <n> — upload one object of random bytes. Each line appended to
# $FAILED is shorter than PIPE_BUF, so parallel appends do not interleave.
upload_one() {
  head -c "$SIZE" /dev/urandom |
    aws s3 cp - "s3://$BUCKET/$PREFIX/$1.bin" --expected-size "$SIZE" --only-show-errors ||
    echo "$1" >>"$FAILED"
}
export -f upload_one
export BUCKET PREFIX SIZE FAILED

echo "=== AddRoots load test of the $NODE node ==="
echo "  Bucket:  $BUCKET"
echo "  Objects: $OBJECTS of $OBJECT_MIB MiB, $PARALLEL at a time"
echo

started="$(date -u +%H:%M:%S)"
start="$(date +%s)"
# upload_one records a failed upload and returns 0, so xargs fails only when a
# worker died without recording anything, and the count below is then wrong.
xargs_status=0
# shellcheck disable=SC2016  # $1 is for the inner bash
seq 1 "$OBJECTS" | xargs -P "$PARALLEL" -I{} bash -c 'upload_one "$1"' upload_one {} || xargs_status=$?
elapsed=$(($(date +%s) - start))
[ "$elapsed" -gt 0 ] || elapsed=1

failed="$(wc -l <"$FAILED" | tr -d ' ')"
uploaded=$((OBJECTS - failed))
service="appliance-${NODE//\//-}-piri"

echo "  Uploaded $uploaded objects in $elapsed s, $((uploaded * 60 / elapsed)) a minute; $failed failed"
echo "  Uploads ran from $started to $(date -u +%H:%M:%S) UTC"
echo
echo "AddRoots starts one CommP delay after $started UTC. In Grafana, read:"
echo "  The largest transaction on each Piri, which should equal the batch size:"
echo "    max by (instance) (max_over_time({service_name=\"$service\"} |= \"added roots\" | regexp \`\"count\": (?P<n>[0-9]+)\` | unwrap n [1h]))"
echo "  Failures, of which there should be none:"
echo "    {service_name=\"$service\"} |= \"failed to add roots\""
echo "  Blobs held before CommP, due for it, or waiting to be added on chain:"
echo "    max by (instance) (piri_pdp_commp_held_blobs{node=\"$NODE\"} + piri_pdp_commp_due_blobs{node=\"$NODE\"} + piri_pdp_aggregated_blobs{node=\"$NODE\"})"
echo
echo "When the last query is 0 for every Piri, and not before, run:"
echo "  scripts/dev/addroots-load-test.sh $NODE --cleanup"

[ "$xargs_status" -eq 0 ] || die "xargs exited $xargs_status: an upload worker died, so the count above is not reliable"
[ "$failed" -eq 0 ] || die "$failed uploads failed; their numbers are in $FAILED"
