#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: the datasets.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.datasets.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Datasets ----------------------------------------------------------------

new_case "datasets with other values beside missing ones"
zfs_set data/fil-one/ingot/segments quota 1000000
zfs_set data/fil-one/control/postgres reservation 2000000
run_bootstrap
check "exits non-zero" failed
check "reports the segments quota" said "data/fil-one/ingot/segments: quota is 1000000, expected $EXPECT_SEGMENTS_QUOTA"
check "reports the postgres reservation as well" \
  said "data/fil-one/control/postgres: reservation is 2000000, expected $EXPECT_POSTGRES_RESERVATION"
check "leaves the segments quota alone" prop_is data/fil-one/ingot/segments quota 1000000
check "leaves the postgres reservation alone" prop_is data/fil-one/control/postgres reservation 2000000
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing
check "calls ufw only to read its status" only_ufw_status

new_case "cache dataset missing"
rm -r "$STATE/zfs/blobcache%blobs"
expect_check_failure "cache dataset"
check "says how to create it" \
  said "zfs create -o recordsize=1M -o mountpoint=/mnt/data/fil-one/ingot/blobs blobcache/blobs"

# The drop-in keeps Docker down while the cache dataset is missing, so the
# missing dataset is reported rather than the daemon.
new_case "cache dataset missing, with Docker down"
rm -r "$STATE/zfs/blobcache%blobs"
touch "$STATE/daemon-down"
expect_check_failure "cache dataset"

# Created after the cache dataset, data/fil-one/ingot or data/fil-one would
# mount over it and hide it.
new_case "cache dataset before its parent on the state pool"
rm -r "$STATE/zfs/data%fil-one%ingot" "$STATE/zfs/data%fil-one"
expect_check_failure "cache dataset"
check "names the missing parent" said "data/fil-one/ingot does not"

new_case "cache dataset hidden under another mount"
echo data/fil-one >"$STATE/cache-mount-source"
run_bootstrap
check "exits non-zero" failed
check "names the check 'cache mounted'" said "check 'cache mounted' failed"
check "goes no further than the datasets" not_called '^systemctl restart'

new_case "cache dataset with 128K records"
zfs_set blobcache/blobs recordsize 131072
run_bootstrap
check "exits non-zero" failed
check "reports the record size" \
  said "blobcache/blobs: recordsize is 131072, expected $EXPECT_BLOBS_RECORDSIZE"
check "leaves the record size alone" prop_is blobcache/blobs recordsize 131072
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing

new_case "cache dataset with a quota"
zfs_set blobcache/blobs quota 1000000
run_bootstrap
check "exits non-zero" failed
check "reports the quota" said "blobcache/blobs: quota is 1000000, expected 0"
check "changes nothing" changed_nothing

new_case "cache dataset mounted elsewhere"
zfs_set blobcache/blobs mountpoint /blobcache/blobs
run_bootstrap
check "exits non-zero" failed
check "reports the mount point" \
  said "blobcache/blobs: mountpoint is /blobcache/blobs, expected /mnt/data/fil-one/ingot/blobs"
check "changes nothing" changed_nothing

new_case "cache dataset with an encryption root of its own"
zfs_set blobcache/blobs encryptionroot blobcache/blobs
run_bootstrap
check "exits non-zero" failed
check "reports the encryption root" \
  said "blobcache/blobs: encryptionroot is blobcache/blobs, expected blobcache"
check "changes nothing" changed_nothing

new_case "Ingot's cache dataset left on the state pool"
zfs_set data/fil-one/ingot/blobs mounted yes
run_bootstrap
check "exits non-zero" failed
check "reports it" said "data/fil-one/ingot/blobs exists"
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing

new_case "data/fil-one mounted elsewhere"
zfs_set data/fil-one mountpoint /srv/fil-one
run_bootstrap
check "exits non-zero" failed
check "reports the mount point" said "data/fil-one: mountpoint is /srv/fil-one, expected /mnt/data/fil-one"
check "changes nothing" changed_nothing

new_case "existing parent dataset unmounted beside missing ones"
zfs_set data/fil-one mountpoint /mnt/data/fil-one
zfs_set data/fil-one mounted yes
zfs_set data/fil-one/control mounted no
run_bootstrap
check "exits non-zero" failed
check "reports the unmounted parent" said "data/fil-one/control: mounted is no, expected yes"
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing

new_case "existing dataset with an encryption root of its own"
zfs_set data/fil-one/control/state quota "$EXPECT_STATE_QUOTA"
zfs_set data/fil-one/control/state mounted yes
zfs_set data/fil-one/control/state encryptionroot data/fil-one/control/state
run_bootstrap
check "exits non-zero" failed
check "reports the encryption root" \
  said "data/fil-one/control/state: encryptionroot is data/fil-one/control/state, expected data"
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing

new_case "existing dataset mounted by hand with canmount=noauto"
zfs_set data/fil-one/control/state quota "$EXPECT_STATE_QUOTA"
zfs_set data/fil-one/control/state mounted yes
zfs_set data/fil-one/control/state canmount noauto
run_bootstrap
check "exits non-zero" failed
check "reports canmount" said "data/fil-one/control/state: canmount is noauto, expected on"
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing

new_case "existing parent dataset mounted by hand with canmount=noauto"
zfs_set data/fil-one mounted yes
zfs_set data/fil-one canmount noauto
run_bootstrap
check "exits non-zero" failed
check "reports canmount" said "data/fil-one: canmount is noauto, expected on"
check "changes nothing" changed_nothing

for property in quota reservation; do
  for dataset in data blobcache data/fil-one data/fil-one/ingot; do
    new_case "$dataset with a $property"
    zfs_set "$dataset" mounted yes
    zfs_set "$dataset" "$property" 1000000
    run_bootstrap
    check "exits non-zero" failed
    check "reports the $property" said "$dataset: $property is 1000000, expected 0"
    check "leaves the $property alone" prop_is "$dataset" "$property" 1000000
    check "creates none of the missing ones" not_called '^zfs create'
    check "changes nothing" changed_nothing
  done
done

new_case "created datasets that do not mount"
touch "$STATE/create-unmounted"
run_bootstrap
check "exits non-zero" failed
check "names the check 'datasets mounted'" said "check 'datasets mounted' failed"
check "goes no further than the datasets" not_called '^systemctl restart'

new_case "Docker restart fails"
touch "$STATE/restart-fails"
run_bootstrap
check "exits non-zero" failed
check "names the check 'docker restart'" said "check 'docker restart' failed"

finish
