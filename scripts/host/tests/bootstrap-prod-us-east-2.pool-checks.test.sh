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
rm -r "$STATE/zpool/data"
expect_check_failure "pool imported"

new_case "cache pool not imported"
rm -r "$STATE/zpool/blobcache"
expect_check_failure "pool imported"
check "names the cache pool" said "pool 'blobcache' is not imported"

new_case "pool at another mount point"
zfs_set data mountpoint /data
expect_check_failure "pool mountpoint"

new_case "pool not mounted"
zfs_set data mounted no
expect_check_failure "pool mounted"

new_case "pool mounted by hand with canmount=noauto"
zfs_set data canmount noauto
expect_check_failure "pool canmount"

new_case "cache pool's root dataset with a mount point"
zfs_set blobcache mountpoint /blobcache
expect_check_failure "cache mountpoint"

new_case "pool degraded"
zpool_set data health DEGRADED
expect_check_failure "pool health"

new_case "cache pool unavailable"
zpool_set blobcache health UNAVAIL
expect_check_failure "pool health"
check "names the cache pool" said "blobcache is UNAVAIL"

new_case "pool health unreadable"
touch "$STATE/zpool/data/get-fails-health"
expect_check_failure "pool health"

new_case "one mirror member"
write_pool_status nvme-FIRST_DRIVE-part1
expect_check_failure "pool mirror"

new_case "member faulted while the pool reads ONLINE"
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1:FAULTED
expect_check_failure "pool mirror"

new_case "member named by kernel name"
write_pool_status nvme0n1p1 nvme-SECOND_DRIVE-part1
expect_check_failure "pool mirror"

new_case "mirror of whole drives"
write_pool_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
expect_check_failure "pool mirror"
check "names the whole drive" said "nvme-FIRST_DRIVE is a whole drive"

new_case "mirror of two partitions of one drive"
write_pool_status nvme-FIRST_DRIVE-part1 nvme-FIRST_DRIVE-part3
expect_check_failure "pool mirror"

new_case "pool with a log device"
POOL_EXTRA='\tlogs\n\t  nvme-LOG_DRIVE          ONLINE       0     0     0\n'
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1
POOL_EXTRA=""
expect_check_failure "pool mirror"

new_case "member counting checksum errors while ONLINE"
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1:ONLINE:3
expect_check_failure "pool errors"
check "names the member and its counts" said "nvme-SECOND_DRIVE-part1=0/0/3"

new_case "pool row counting write errors"
POOL_ROW_COUNTS="0     2     0"
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1
POOL_ROW_COUNTS=""
expect_check_failure "pool errors"
check "names the pool and its counts" said "data=0/2/0"

new_case "vdev row counting read errors"
VDEV_ROW_COUNTS="1.2K     0     0"
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1
VDEV_ROW_COUNTS=""
expect_check_failure "pool errors"
check "names the vdev and its counts" said "mirror-0=1.2K/0/0"

new_case "pool reporting data errors"
POOL_DATA_ERRORS='1 data errors, use '"'"'-v'"'"' for a list'
write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1
POOL_DATA_ERRORS=""
expect_check_failure "pool errors"

# --- Verify failures: the cache stripe ---------------------------------------

new_case "cache pool built as a mirror"
write_status blobcache "0     0     0" nvme-FIRST_DRIVE-part2 nvme-SECOND_DRIVE-part2
expect_check_failure "cache stripe"

new_case "cache stripe of one partition"
write_cache_status nvme-FIRST_DRIVE-part2
expect_check_failure "cache stripe"

new_case "cache stripe device faulted"
write_cache_status nvme-FIRST_DRIVE-part2 nvme-SECOND_DRIVE-part2:FAULTED
expect_check_failure "cache stripe"

new_case "cache stripe of whole drives"
write_cache_status nvme-FIRST_DRIVE nvme-SECOND_DRIVE
expect_check_failure "cache stripe"

new_case "cache stripe on a drive the mirror does not use"
write_cache_status nvme-FIRST_DRIVE-part2 nvme-THIRD_DRIVE-part1
expect_check_failure "cache stripe"
check "names the cache pool's partitions" said "nvme-THIRD_DRIVE-part1"

new_case "cache stripe device counting write errors"
write_cache_status nvme-FIRST_DRIVE-part2 nvme-SECOND_DRIVE-part2:ONLINE:4
expect_check_failure "pool errors"
check "names the cache pool" said "blobcache counts read/write/checksum errors"

new_case "cache stripe with an L2ARC device"
POOL_EXTRA='\tcache\n\t  nvme-L2ARC_DRIVE        ONLINE       0     0     0\n'
write_cache_status nvme-FIRST_DRIVE-part2 nvme-SECOND_DRIVE-part2
POOL_EXTRA=""
expect_check_failure "cache stripe"

# --- Verify failures: properties and keys, on either pool --------------------

new_case "pool built with another ashift"
zpool_set data ashift 9
expect_check_failure "pool properties"

new_case "cache pool without autotrim"
zpool_set blobcache autotrim off
expect_check_failure "pool properties"

new_case "cache pool with the default failmode"
zpool_set blobcache failmode wait
expect_check_failure "pool properties"

for pool in data blobcache; do
  for setting in compression=off atime=on xattr=on acltype=off; do
    new_case "$pool with ${setting%%=*} ${setting#*=}"
    zfs_set "$pool" "${setting%%=*}" "${setting#*=}"
    expect_check_failure "pool properties"
  done
done

new_case "pool acltype read back as posixacl"
zfs_set data acltype posixacl
zfs_set blobcache acltype posixacl
expect_success

new_case "zpool status unreadable"
touch "$STATE/zpool/data/status-fails"
expect_check_failure "pool mirror"

for pool in data blobcache; do
  new_case "$pool unencrypted"
  zfs_set "$pool" encryption off
  expect_check_failure "pool encryption"
done

new_case "encryption unreadable"
touch "$STATE/get-fails-encryption"
expect_check_failure "pool encryption"

for pool in data blobcache; do
  new_case "$pool key not loaded"
  zfs_set "$pool" keystatus unavailable
  expect_check_failure "pool key status"
done

new_case "cache pool's key not read from the key file"
zfs_set blobcache keylocation prompt
expect_check_failure "pool key location"

new_case "pool size unreadable"
touch "$STATE/zpool/data/get-fails-size"
expect_check_failure "pool size"

new_case "cache pool size unreadable"
touch "$STATE/zpool/blobcache/get-fails-size"
expect_check_failure "pool size"

finish
