#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: the ZFS ARC cap.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.arc.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- The ZFS ARC cap ---------------------------------------------------------

new_case "zfs.conf already holds the cap"
mkdir -p "$ROOT/etc/modprobe.d"
printf '%s\n' "$EXPECT_ZFS_CONF" >"$ROOT/etc/modprobe.d/zfs.conf"
expect_success
check "leaves zfs.conf as it was" not_called '^install -m .* /etc/modprobe\.d/zfs\.conf$'
check "leaves the initramfs alone" not_called '^(lsinitramfs|update-initramfs)'

new_case "initramfs holding the zfs module"
printf '%s\n' usr/lib/modules/7.0.0-1-generic/kernel/zfs/zfs.ko.zst >"$STATE/initramfs"
expect_success
check "builds the initramfs again" called '^update-initramfs -u -k all$'

new_case "initramfs that cannot be listed"
touch "$STATE/lsinitramfs-fails"
run_bootstrap
check "exits non-zero" failed
check "names the check 'zfs arc cap'" said "check 'zfs arc cap' failed"
check "says to update the initramfs by hand" said "run 'update-initramfs -u -k all'"

new_case "zfs.conf with other options"
mkdir -p "$ROOT/etc/modprobe.d"
printf 'options zfs zfs_arc_max=17179869184\n' >"$ROOT/etc/modprobe.d/zfs.conf"
ROOT_BEFORE="$(root_tree)"
expect_check_failure "zfs arc cap"
check "shows how the file differs" said '+options zfs zfs_arc_max=274877906944'

finish
