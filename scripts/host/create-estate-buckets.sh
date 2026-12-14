#!/usr/bin/env bash
# Create the estate's buckets on this node's Ingot, set each one's default
# encryption to "none" and read it back, and write the list the import service
# assigns accounts from into the node's OpenBao at import-service#buckets.
#
# The buckets are estate-p<first> onward, three digits each, <count> of them.
# The count comes from the estate's size, which this node cannot read, so it is
# an argument: docs/runbook/set-up-estate-buckets.md says how to work it out.
#
# It runs with the tenant's short-lived admin key, read from the JSON Hilt
# printed when it created the key, and refuses to start without one, with one
# that never expires, or with one that lacks a permission it needs. The S3
# calls run in a throwaway container of the import service's image on the
# filone network, which reaches Ingot as the service does; the key goes in by
# name, never in an argument. Each bucket's space comes from Ingot's own
# database, where Hilt's answer to the creation was recorded.
#
# Idempotent. A bucket the tenant already holds is left as it is, its
# encryption set only when it does not already read "none", and a run that
# stopped part way is finished by running it again. The list in OpenBao only
# grows: a run whose list would drop, reorder or re-space a bucket already
# listed stops before it creates anything, and an unchanged list is not
# written. A bucket another tenant holds stops the run.
#
# --dry-run makes only the reads: it lists the tenant's buckets and reads their
# encryption and spaces, says what it would create, set and write, and changes
# nothing. It needs the admin key all the same.
#
# The service reads the list once, at start: scripts/host/deploy-import.sh
# renders it and recreates the service.
#
# Usage:
#   scripts/host/create-estate-buckets.sh --count <n> --admin-key-file <file> [--first <n>] [--dry-run]
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

usage="usage: create-estate-buckets.sh --count <n> --admin-key-file <file> [--first <n>] [--dry-run]"
count="" first=1 key_file="" dry_run=0
while [ $# -gt 0 ]; do
  case "$1" in
    --count) count="${2:?$usage}"; shift 2 ;;
    --first) first="${2:?$usage}"; shift 2 ;;
    --admin-key-file) key_file="${2:?$usage}"; shift 2 ;;
    --dry-run) dry_run=1; shift ;;
    -h | --help) sed -n '2,33p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "unexpected argument '$1'
       $usage" ;;
  esac
done
[ -n "$count" ] || die "$usage"
[ -n "$key_file" ] || die "no admin key. $usage"

names="$(estate_bucket_names "$first" "$count")" ||
  die "--first $first --count $count does not name estate-p001 to estate-p999: both are whole
       numbers from 1, and the last bucket's number has three digits."

# Before anything on the node is touched.
estate_admin_key_read "$key_file" ||
  die "refusing to run with the admin key in $key_file: $ESTATE_ADMIN_KEY_PROBLEM"

filone_init

echo "=== estate buckets ($FILONE_NODE)$([ "$dry_run" -eq 0 ] || echo ': dry run') ==="
echo "  admin key $ESTATE_ADMIN_KEY_ID, expiring $ESTATE_ADMIN_EXPIRES"

bao_is_unsealed || die "OpenBao is sealed; run deploy-platform.sh first"
bao_path_exists "$ESTATE_BUCKETS_BAO_PATH" ||
  die "OpenBao has no $FILONE_BAO_MOUNT/$ESTATE_BUCKETS_BAO_PATH yet. Store the import service's
       secrets first: docs/runbook/set-up-import-service.md."

image="$(import_service_image)"
docker image inspect "$image" >/dev/null 2>&1 ||
  die "the import service's image $image is not on this host; run scripts/host/deploy-import.sh
       first, which pulls it."

# The list already stored, if any. Checked by name before anything is created,
# so a --first or --count that would drop or reorder a listed bucket stops here.
listed=""
if bao_has "$ESTATE_BUCKETS_BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD"; then
  listed="$(bao_get "$ESTATE_BUCKETS_BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD")"
  if ! why="$(bucket_list_valid "$listed")"; then
    die "OpenBao's $FILONE_BAO_MOUNT/$ESTATE_BUCKETS_BAO_PATH#$ESTATE_BUCKETS_BAO_FIELD is not a bucket list: $why"
  fi
fi
listed_names="$(awk '{ print $1 }' <<<"$listed")"
bucket_list_extends "$listed_names" "$names" ||
  die "OpenBao lists $(grep -c . <<<"$listed_names") buckets, from $(head -n1 <<<"$listed_names")
       to $(tail -n1 <<<"$listed_names"), and this run's $(head -n1 <<<"$names") to
       $(tail -n1 <<<"$names") does not keep them at its start. The list only grows: start --first at
       the list's first bucket and take a --count that reaches past its last."

echo "  buckets $(head -n1 <<<"$names") to $(tail -n1 <<<"$names"), $(grep -c . <<<"$names") of them"

# --- 1. Buckets and their encryption ----------------------------------------

echo "[1/3] Buckets and their encryption"
status=0
errors="$(mktemp "$FILONE_SECRETS_DIR/.estate-s3.XXXXXX")" || die "mktemp failed in $FILONE_SECRETS_DIR"
trap 'rm -f "$errors"' EXIT
results="$(estate_s3 "$ESTATE_ADMIN_KEY_ID" "$ESTATE_ADMIN_SECRET" "$dry_run" <<<"$names" 2>"$errors")" ||
  status=$?
unset ESTATE_ADMIN_SECRET
[ -z "$results" ] || while read -r line; do echo "  $line"; done <<<"$results"
[ "$status" -eq 0 ] ||
  die "the run stopped: $(tail -n 5 "$errors")
       The buckets above are done, and running this again carries on from there."
[ "$(grep -c . <<<"$results")" -eq "$(grep -c . <<<"$names")" ] ||
  die "the S3 calls answered for $(grep -c . <<<"$results") of $(grep -c . <<<"$names") buckets"

# --- 2. Spaces --------------------------------------------------------------

echo "[2/3] Spaces"
# A bucket a dry run would create has no space yet.
present="$(awk '$2 != "would-create" { print $1 }' <<<"$results")"
spaces=""
if [ -n "$present" ]; then
  # shellcheck disable=SC2086 # one name per word
  spaces="$(estate_bucket_spaces $present)"
fi

list="" tenants=""
while read -r bucket; do
  [ -n "$bucket" ] || continue
  row="$(awk -v b="$bucket" '$1 == b' <<<"$spaces")"
  [ -n "$row" ] ||
    die "Ingot's database has no row for $bucket, which the S3 calls report it holds"
  read -r _ space tenant <<<"$row"
  [[ "$space" =~ ^did:[a-z0-9]+:[^[:space:]]+$ ]] ||
    die "Ingot records '$space' as $bucket's space, which is not a DID"
  list+="${list:+$'\n'}$bucket $space"
  tenants+="$tenant"$'\n'
done <<<"$present"

if [ -n "$tenants" ]; then
  tenants="$(sort -u <<<"${tenants%$'\n'}")"
  [ "$(grep -c . <<<"$tenants")" -eq 1 ] ||
    die "the buckets belong to more than one tenant: $(tr '\n' ' ' <<<"$tenants")"
  [[ "$tenants" == did:plc:* ]] ||
    die "Ingot records the buckets' tenant as $tenants, which is not a Hilt tenant"
  echo "  $(grep -c . <<<"$present") buckets, all of tenant $tenants"
fi

# --- 3. The list ------------------------------------------------------------

echo "[3/3] The list in $FILONE_BAO_MOUNT/$ESTATE_BUCKETS_BAO_PATH#$ESTATE_BUCKETS_BAO_FIELD"
if [ "$dry_run" -eq 1 ]; then
  would="$(awk '$2 == "would-create"' <<<"$results" | grep -c . || true)"
  echo "  dry run: would create $would buckets and list $(grep -c . <<<"$names"); OpenBao lists"
  echo "  $(grep -c . <<<"$listed" || true) now. Nothing was created, set or written."
  exit 0
fi

if ! why="$(bucket_list_valid "$list")"; then
  die "the list this run made is not one the import service would read: $why"
fi
bucket_list_extends "$listed" "$list" ||
  die "a bucket OpenBao lists now has another space in Ingot, so the list would change what the
       ledger has already assigned. Nothing was written. Compare
       'bao kv get -mount=$FILONE_BAO_MOUNT -field=$ESTATE_BUCKETS_BAO_FIELD $ESTATE_BUCKETS_BAO_PATH'
       with Ingot's ingot.buckets before going on."

if [ "$list" = "$listed" ]; then
  echo "  unchanged: $(grep -c . <<<"$list") buckets"
  exit 0
fi

# patch, so the service's other secrets at this path stay. The list goes in
# over stdin.
printf '%s' "$list" |
  bao kv patch -mount="$FILONE_BAO_MOUNT" "$ESTATE_BUCKETS_BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD=-" >/dev/null ||
  die "could not write $FILONE_BAO_MOUNT/$ESTATE_BUCKETS_BAO_PATH#$ESTATE_BUCKETS_BAO_FIELD"
mark_openbao_written
request_openbao_snapshot

echo "  written: $(grep -c . <<<"$list") buckets."
echo "  Next: scripts/host/deploy-import.sh, which renders the list and restarts the service."
