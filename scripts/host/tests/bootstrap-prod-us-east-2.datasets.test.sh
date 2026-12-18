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
zfs_set data/fil-one/ingot/blobs quota 1000000
zfs_set data/fil-one/control/postgres reservation 2000000
run_bootstrap
check "exits non-zero" failed
check "reports the blobs quota" said "data/fil-one/ingot/blobs: quota is 1000000, expected $EXPECT_BLOBS_QUOTA"
check "reports the postgres reservation as well" \
  said "data/fil-one/control/postgres: reservation is 2000000, expected $EXPECT_POSTGRES_RESERVATION"
check "leaves the blobs quota alone" prop_is data/fil-one/ingot/blobs quota 1000000
check "leaves the postgres reservation alone" prop_is data/fil-one/control/postgres reservation 2000000
check "creates none of the missing ones" not_called '^zfs create'
check "changes nothing" changed_nothing
check "calls ufw only to read its status" only_ufw_status

new_case "ingot/blobs with 128K records"
zfs_set data/fil-one/ingot/blobs quota "$EXPECT_BLOBS_QUOTA"
zfs_set data/fil-one/ingot/blobs mounted yes
zfs_set data/fil-one/ingot/blobs recordsize 131072
run_bootstrap
check "exits non-zero" failed
check "reports the record size" \
  said "data/fil-one/ingot/blobs: recordsize is 131072, expected $EXPECT_BLOBS_RECORDSIZE"
check "leaves the record size alone" prop_is data/fil-one/ingot/blobs recordsize 131072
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
  for dataset in data data/fil-one data/fil-one/ingot; do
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
