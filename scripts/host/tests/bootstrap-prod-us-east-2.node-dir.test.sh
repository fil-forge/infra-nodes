#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: the node directory's
# binds.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.node-dir.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- The node directory ------------------------------------------------------

# nodes/prod/us-east-2 binds the datasets this script creates. Read statically,
# without docker: every bind in its compose files is written as a source line
# followed by its target line.
NODE_DIR="$HERE/../../../nodes/prod/us-east-2"

new_case "the node directory matches the datasets"
run_bootstrap
check "succeeds" succeeded
# Each dataset the run created, as the mount point bootstrap checked it at, and
# the cache dataset, which is created with its pool, at the mount point the
# run accepted.
mounts="$(sed -nE 's#^zfs create .* data/(fil-one/[^ ]+)$#/mnt/data/\1#p' "$STATE/calls")
$(cat "$STATE/zfs/blobcache%blobs/mountpoint")"
# One line per bind: project, source, target.
binds="$(for project in platform apps compat; do
  awk -v project="$project" '
    $1 == "source:" { source = $2; next }
    $1 == "target:" && source != "" { print project " " source " " $2 }
    { source = "" }
  ' "$NODE_DIR/$project/compose.yml"
done)"
bind_source() { # bind_source <project> <target>: the source bound at that target
  awk -v project="$1" -v target="$2" '$1 == project && $3 == target { print $2 }' <<<"$binds"
}
mount_of() { # mount_of <path>: the created dataset whose mount point holds it
  local mount best=""
  for mount in $mounts; do
    case "$1/" in "$mount"/*) [ "${#mount}" -le "${#best}" ] || best="$mount" ;; esac
  done
  printf '%s' "$best"
}
node_value() { sed -nE "s/^$1=(.*)$/\\1/p" "$NODE_DIR/node.env" | tail -1; }

check "node.env's control directory is the control datasets' parent" \
  test "$(node_value FILONE_CONTROL_DIR)" = /mnt/data/fil-one/control
check "node.env has filone_init require control/state to be mounted" \
  test "$(node_value FILONE_STATE_DIR_IS_MOUNT)" = true
check "node.env's data directory is the Ingot datasets' parent" \
  test "$(node_value FILONE_DATA_DIR)" = /mnt/data/fil-one/ingot
check "Postgres is bound to control/postgres" \
  test "$(mount_of "$(bind_source platform /var/lib/postgresql)")" = /mnt/data/fil-one/control/postgres
check "OpenBao is bound to control/openbao" \
  test "$(mount_of "$(bind_source platform /openbao/file)")" = /mnt/data/fil-one/control/openbao
check "the status document is served from control/state" \
  test "$(mount_of "$(bind_source platform /srv/filone/.well-known)")" = /mnt/data/fil-one/control/state
check "the deploy stamps are read from control/state" \
  test "$(mount_of "$(bind_source platform /metrics)")" = /mnt/data/fil-one/control/state
check "Caddy's certificates are on control/caddy" \
  test "$(mount_of "$(bind_source platform /data)")" = /mnt/data/fil-one/control/caddy
check "Caddy's autosaved config is on control/caddy" \
  test "$(mount_of "$(bind_source platform /config)")" = /mnt/data/fil-one/control/caddy
check "Alloy's write-ahead log is control/alloy" \
  test "$(bind_source platform /var/lib/alloy/data)" = /mnt/data/fil-one/control/alloy
check "the Piri is bound to a directory on the piri dataset" \
  test "$(mount_of "$(bind_source apps /data/piri)")" = /mnt/data/fil-one/piri
check "the Piri's directory is below the dataset's mount point" \
  test "$(bind_source apps /data/piri)" != /mnt/data/fil-one/piri
check "Ingot's data directory is the cache dataset" \
  test "$(mount_of "$(bind_source apps /data)")" = /mnt/data/fil-one/ingot/blobs
check "Ingot's data directory is the cache dataset's mount point" \
  test "$(bind_source apps /data)" = /mnt/data/fil-one/ingot/blobs
check "Ingot's segments are ingot/segments" \
  test "$(bind_source apps /data/segments)" = /mnt/data/fil-one/ingot/segments
check "the compatibility server's data directory is the compat dataset" \
  test "$(bind_source compat /var/pandora)" = /mnt/data/fil-one/compat
# Every bind from /mnt, named above or not, lies on a dataset the run created
# or on the cache dataset, rather than on a parent such as control, which has
# no quota of its own.
off_dataset=""
while read -r _ source _; do
  case "$source" in /mnt/*) ;; *) continue ;; esac
  [ -n "$(mount_of "$source")" ] || off_dataset="$off_dataset $source"
done <<<"$binds"
check "binds nothing from /mnt outside the created datasets" test -z "$off_dataset"

finish
