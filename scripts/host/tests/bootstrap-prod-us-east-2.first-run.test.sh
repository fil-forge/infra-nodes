#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: a clean first run, a
# second, and daemon.json.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.first-run.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- A clean first run, then a second ----------------------------------------

new_case "clean first run"
run_bootstrap
check "succeeds" succeeded
check "creates control/postgres with its reservation" \
  prop_is data/fil-one/control/postgres reservation "$EXPECT_POSTGRES_RESERVATION"
check "creates control/openbao with its reservation" \
  prop_is data/fil-one/control/openbao reservation "$EXPECT_OPENBAO_RESERVATION"
check "creates control/state with its quota" \
  prop_is data/fil-one/control/state quota "$EXPECT_STATE_QUOTA"
check "creates control/caddy with its quota" \
  prop_is data/fil-one/control/caddy quota "$EXPECT_CADDY_QUOTA"
check "creates control/alloy with its quota" \
  prop_is data/fil-one/control/alloy quota "$EXPECT_ALLOY_QUOTA"
check "creates piri with its quota" \
  prop_is data/fil-one/piri quota "$EXPECT_PIRI_QUOTA"
check "creates ingot/segments with its quota" \
  prop_is data/fil-one/ingot/segments quota "$EXPECT_SEGMENTS_QUOTA"
check "creates compat with its quota" \
  prop_is data/fil-one/compat quota "$EXPECT_COMPAT_QUOTA"
check "creates nothing on the cache pool" not_called '^zfs create .* blobcache/'
check "creates no Ingot cache on the state pool" not_called '^zfs create .* data/fil-one/ingot/blobs$'
check "checks the cache dataset's record size" called '^zfs get .*recordsize blobcache/blobs$'
check "tries the key file on the state pool without loading it" called '^zfs load-key -n data$'
check "tries the key file on the cache pool without loading it" called '^zfs load-key -n blobcache$'
check "creates exactly eight datasets" \
  test "$(grep -c '^zfs create' "$STATE/calls")" -eq 8
check "checks where the cache dataset mounted" called '^zfs get .*mountpoint blobcache/blobs$'
check "writes daemon.json with json-file rotation" \
  grep -q '"log-driver": "json-file"' "$ROOT/etc/docker/daemon.json"
check "restarts Docker for the new daemon.json" called '^systemctl restart docker'
check "creates the filone network" called '^docker network create --subnet 172\.18\.0\.0/16 filone'
check "writes node.conf for prod/us-east-2" grep -qx 'FILONE_NODE=prod/us-east-2' "$ROOT/etc/fil-one/node.conf"
check "node.conf names machine a" grep -qx 'FILONE_MACHINE=a' "$ROOT/etc/fil-one/node.conf"
check "node.conf tracks main" grep -qx 'FILONE_GIT_REF=main' "$ROOT/etc/fil-one/node.conf"
check "node.conf names the checkout" grep -qx 'FILONE_CHECKOUT=/opt/fil-one/infra-nodes' "$ROOT/etc/fil-one/node.conf"
check "caps the ARC from the next boot" grep -qx "$EXPECT_ZFS_CONF" "$ROOT/etc/modprobe.d/zfs.conf"
check "leaves the running ARC alone" not_called '/sys/module/zfs'
check "looks for the zfs module in the running kernel's initramfs" called '^lsinitramfs /boot/initrd\.img-7\.0\.0-1-generic$'
check "leaves an initramfs without the zfs module alone" not_called '^update-initramfs'
check "writes the tmpfiles.d entries" grep -qx 'd /run/fil-one/secrets 0700 root root -' "$ROOT/etc/tmpfiles.d/filone.conf"
check "gives Postgres the directory of its socket" test -d "$ROOT/run/fil-one/postgres"
check "creates the secrets tmpfs directory" test -d "$ROOT/run/fil-one/secrets"
check "installs the systemd units" test -f "$ROOT/etc/systemd/system/filone-reconcile.timer"
check "does not enable any unit" not_called '^systemctl enable'
check "writes the completion stamp" test -s "$ROOT/etc/fil-one/bootstrap-complete"
check "prints the Ingot blob budget" printed "INGOT_LOCAL_BLOB_MAX_BYTES=$EXPECT_BLOB_BUDGET"
check "leaves no temporary file" tmp_empty
check "calls ufw only to read its status" only_ufw_status

current="second run"
: >"$STATE/calls"
before="$(root_files)"
run_bootstrap
check "succeeds" succeeded
check "changes nothing" not_called "$CHANGES"
check "leaves every file as it was, the stamp included" test "$(root_files)" = "$before"
check "still prints the Ingot blob budget" printed "INGOT_LOCAL_BLOB_MAX_BYTES=$EXPECT_BLOB_BUDGET"
check "calls ufw only to read its status" only_ufw_status

current="daemon.json matches while containers run"
: >"$STATE/calls"
echo 0123456789ab >"$STATE/containers"
run_bootstrap
check "succeeds" succeeded
check "changes nothing" not_called "$CHANGES"

# --- daemon.json someone else wrote ------------------------------------------

new_case "daemon.json with other settings"
mkdir -p "$ROOT/etc/docker"
printf '{"data-root": "/srv/docker", "iptables": false}\n' >"$ROOT/etc/docker/daemon.json"
run_bootstrap
check "exits non-zero" failed
check "names the check 'docker log config'" said "check 'docker log config' failed"
check "shows how the file differs" said '"data-root": "/srv/docker"'
check "leaves daemon.json as it was" \
  grep -qx '{"data-root": "/srv/docker", "iptables": false}' "$ROOT/etc/docker/daemon.json"
check "changes nothing" not_called "$CHANGES"
check "calls ufw only to read its status" only_ufw_status

finish
