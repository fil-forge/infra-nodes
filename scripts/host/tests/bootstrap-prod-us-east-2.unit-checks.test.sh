#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: refusing the key unit and
# Docker drop-in it finds.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.unit-checks.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Verify failures: the key unit and the Docker drop-in --------------------

new_case "key unit not enabled"
echo disabled >"$STATE/enabled-zfs-load-key-data.service"
expect_check_failure "key unit"

new_case "key unit static"
echo static >"$STATE/enabled-zfs-load-key-data.service"
expect_check_failure "key unit"

new_case "key unit file missing"
rm "$ROOT/etc/systemd/system/zfs-load-key-data.service"
ROOT_BEFORE="$(root_tree)"
expect_check_failure "key unit"

new_case "key unit without its boot dependency"
write_key_unit '[Unit]
Description=Load the ZFS encryption key for the data pool

[Service]
Type=oneshot
ExecStart=/sbin/zfs load-key data
'
ROOT_BEFORE="$(root_tree)"
expect_check_failure "key unit"
check "shows how the unit differs" said '+WantedBy=zfs-mount.service'

new_case "a drop-in replaces the key unit's ExecStart"
printf '%s\n' "{ path=/bin/true ; argv[]=/bin/true ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }" \
  >"$STATE/key-execstart"
expect_check_failure "key unit"

new_case "a drop-in ignores the key-loading command's failure"
printf '%s\n' "{ path=/bin/sh ; argv[]=/bin/sh -c $LOAD_KEY ; ignore_errors=yes ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }" \
  >"$STATE/key-execstart"
expect_check_failure "key unit"

new_case "key unit loading the state pool's key only"
write_key_unit '[Unit]
Description=Load the ZFS encryption key for the data pool
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c '"'"'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'"'"'

[Install]
WantedBy=zfs-mount.service
'
ROOT_BEFORE="$(root_tree)"
expect_check_failure "key unit"
check "shows the cache pool's missing line" said "+ExecStart=/bin/sh -c 'zfs get -H -o value keystatus blobcache"

new_case "a drop-in leaves out the cache pool's key"
write_key_execstart "$LOAD_KEY"
expect_check_failure "key unit"
check "names the missing command" said "zfs load-key blobcache"

for pool in data blobcache; do
  new_case "key file does not unlock $pool"
  touch "$STATE/load-key-fails-$pool"
  expect_check_failure "pool key file"
  check "names the pool" said "does not unlock $pool"
done

new_case "Docker drop-in missing"
: >"$STATE/docker-dropins"
expect_check_failure "docker drop-in"

new_case "Docker drop-in file gone while systemd still lists it"
rm "$ROOT/etc/systemd/system/docker.service.d/10-zfs-mounted.conf"
ROOT_BEFORE="$(root_tree)"
expect_check_failure "docker drop-in"

new_case "Docker drop-in guarding the state pool only"
write_docker_dropin '[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c '"'"'zfs list -H -o name data >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes'"'"'
'
ROOT_BEFORE="$(root_tree)"
expect_check_failure "docker drop-in"
check "shows the guard that also checks the cache" said "+ExecStartPre=/bin/sh -c 'zfs list -H -o name data blobcache/blobs"

new_case "Docker drop-in without the mount guard"
write_docker_dropin '[Unit]
Wants=zfs-mount.service
After=zfs-mount.service
'
ROOT_BEFORE="$(root_tree)"
expect_check_failure "docker drop-in"
check "shows how the drop-in differs" said '+ExecStartPre='

new_case "a later drop-in empties ExecStartPre"
printf '%s\n' /etc/systemd/system/docker.service.d/10-zfs-mounted.conf \
  /etc/systemd/system/docker.service.d/99-override.conf >"$STATE/docker-dropins"
: >"$STATE/docker-execstartpre"
expect_check_failure "docker drop-in"

new_case "a later drop-in ignores the guard's failure"
printf '%s\n' /etc/systemd/system/docker.service.d/10-zfs-mounted.conf \
  /etc/systemd/system/docker.service.d/99-override.conf >"$STATE/docker-dropins"
printf '%s\n' "{ path=/bin/sh ; argv[]=/bin/sh -c $GUARD ; ignore_errors=yes ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }" \
  >"$STATE/docker-execstartpre"
expect_check_failure "docker drop-in"

finish
