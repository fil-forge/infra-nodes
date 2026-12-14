#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: refusing a host, checkout
# or pool it cannot use.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.pool-checks.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Verify failures: the host, the checkout and the pool --------------------

new_case "not root"
echo 1000 >"$STATE/uid"
expect_check_failure root

new_case "not in a git checkout"
rm "$STATE/checkout"
expect_check_failure checkout

for elsewhere in /root/fil-one/infra-nodes /mnt/data/fil-one/infra-nodes; do
  new_case "checkout at $elsewhere"
  echo "$elsewhere" >"$STATE/checkout"
  expect_check_failure checkout
  check "names the expected location" said "belongs at /opt/fil-one/infra-nodes"
done

new_case "old Compose"
echo 2.39.1 >"$STATE/compose-version"
expect_check_failure "compose version"

new_case "pool not imported"
rm "$STATE/zpool-imported"
expect_check_failure "pool imported"

new_case "pool at another mount point"
zfs_set data mountpoint /data
expect_check_failure "pool mountpoint"

new_case "pool not mounted"
zfs_set data mounted no
expect_check_failure "pool mounted"

new_case "pool mounted by hand with canmount=noauto"
zfs_set data canmount noauto
expect_check_failure "pool canmount"

new_case "pool degraded"
echo DEGRADED >"$STATE/zpool-health"
expect_check_failure "pool health"

new_case "pool health unreadable"
touch "$STATE/zpool-get-fails-health"
expect_check_failure "pool health"

new_case "one mirror member"
write_pool_status nvme-FIRST_DRIVE
expect_check_failure "pool mirror"

new_case "member faulted while the pool reads ONLINE"
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE:FAULTED
expect_check_failure "pool mirror"

new_case "member named by kernel name"
write_pool_status nvme0n1 nvme-SECOND_DRIVE
expect_check_failure "pool mirror"

new_case "pool with a log device"
POOL_EXTRA='\tlogs\n\t  nvme-LOG_DRIVE          ONLINE       0     0     0\n'
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
POOL_EXTRA=""
expect_check_failure "pool mirror"

new_case "member counting checksum errors while ONLINE"
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE:ONLINE:3
expect_check_failure "pool errors"
check "names the member and its counts" said "nvme-SECOND_DRIVE=0/0/3"

new_case "pool row counting write errors"
POOL_ROW_COUNTS="0     2     0"
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
POOL_ROW_COUNTS=""
expect_check_failure "pool errors"
check "names the pool and its counts" said "data=0/2/0"

new_case "vdev row counting read errors"
VDEV_ROW_COUNTS="1.2K     0     0"
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
VDEV_ROW_COUNTS=""
expect_check_failure "pool errors"
check "names the vdev and its counts" said "mirror-0=1.2K/0/0"

new_case "pool reporting data errors"
POOL_DATA_ERRORS='1 data errors, use '"'"'-v'"'"' for a list'
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
POOL_DATA_ERRORS=""
expect_check_failure "pool errors"

new_case "pool built with another ashift"
echo 9 >"$STATE/zpool-ashift"
expect_check_failure "pool properties"

new_case "pool without autotrim"
echo off >"$STATE/zpool-autotrim"
expect_check_failure "pool properties"

for setting in compression=off atime=on xattr=on acltype=off; do
  new_case "pool with ${setting%%=*} ${setting#*=}"
  zfs_set data "${setting%%=*}" "${setting#*=}"
  expect_check_failure "pool properties"
done

new_case "pool acltype read back as posixacl"
zfs_set data acltype posixacl
expect_success

new_case "zpool status unreadable"
touch "$STATE/zpool-status-fails"
expect_check_failure "pool mirror"

new_case "pool unencrypted"
zfs_set data encryption off
expect_check_failure "pool encryption"

new_case "encryption unreadable"
touch "$STATE/get-fails-encryption"
expect_check_failure "pool encryption"

new_case "key not loaded"
zfs_set data keystatus unavailable
expect_check_failure "pool key status"

new_case "key not read from the key file"
zfs_set data keylocation prompt
expect_check_failure "pool key location"

new_case "pool size unreadable"
touch "$STATE/zpool-get-fails-size"
expect_check_failure "pool size"

finish
