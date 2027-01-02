#!/usr/bin/env bash
# Prepare the IST-1 host for the prod/us-east-2 FilOne appliance.
#
# One host, as with bootstrap-staging-eu-central-3.sh: the pools, the dataset
# layout and the checks below are this machine's, and another node gets a
# script of its own.
#
# Run as root from the node's checkout, once before anything holds state and
# again whenever in doubt. A second run changes nothing:
#
#   cd /opt/fil-one/infra-nodes
#   JUMP_HOST_ADDRESS=<jump host address> scripts/host/bootstrap-prod-us-east-2.sh <a|b>
#
# The argument is the machine within the node, a or b, which node.conf records
# as FILONE_MACHINE and every metric and log line carries as filone_machine.
# Once node.conf records a machine, a run naming the other one is refused, so a
# mistyped letter cannot relabel a live machine.
#
# The checkout is at /opt/fil-one/infra-nodes on the OS disk, as on the cloud
# nodes, and section 1 refuses to run from anywhere else. It holds no state, so
# it needs nothing the pool gives, and on the OS disk the scripts are still
# there for whoever repairs a pool that is locked or missing.
#
# The host arrives with its two ZFS pools built, its key unit and Docker
# drop-in in place, and SSH admitted from the jump host only, all as
# docs/decisions/2026-11-prod-us-east-2.md records: data, a mirror of the first
# partition of each NVMe drive, holds the node's state, and blobcache, a stripe
# of the second partitions, holds Ingot's cache in its one dataset,
# blobcache/blobs, created with the pool. Section 1 checks all of that, and
# everything the later sections would refuse, before anything changes; a
# failed check stops the run and names itself. Section 2 creates the node's
# datasets on the state pool, section 3 sets Docker's log rotation, section 4
# caps the ZFS ARC from the next boot on, and section 5 does what the staging
# bootstrap does for FilOne's own paths, network, node.conf and units.
#
# It never adds, removes or reorders a firewall rule. The host has no
# out-of-band console, so a lost SSH rule leaves a provider ticket as the only
# way back in. UFW does not filter ports Docker publishes; the node's compose
# files decide those.
#
# It does not enable the timers: provision-platform.sh needs to run first, and
# the runbook enables them after it.
#
# Files under /etc are read only through cmp and diff, and written only through
# install and rm, which is what lets the test in tests/ run it against stubs.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

CHECKOUT=/opt/fil-one/infra-nodes
# Where this script runs from, which section 1 checks is $CHECKOUT.
RUNNING_FROM="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"
NODE=prod/us-east-2
NODE_CONF=/etc/fil-one/node.conf
# The state pool.
POOL=data
POOL_MOUNTPOINT=/mnt/data
# Both pools are unlocked by the one key file.
POOL_KEYLOCATION=file:///etc/zfs/keys/data.key
# The cache pool. Its root dataset mounts nowhere, and its one dataset mounts
# where Ingot's data directory is bound from, inside the state pool's tree.
CACHE_POOL=blobcache
CACHE_DATASET=$CACHE_POOL/blobs
CACHE_MOUNTPOINT=$POOL_MOUNTPOINT/fil-one/ingot/blobs
# The key unit keeps the name it had when it loaded the state pool alone.
KEY_UNIT=zfs-load-key-data.service
DOCKER_DROPIN=/etc/systemd/system/docker.service.d/10-zfs-mounted.conf
KEY_UNIT_FILE=/etc/systemd/system/$KEY_UNIT
DAEMON_JSON=/etc/docker/daemon.json
ZFS_MODPROBE_CONF=/etc/modprobe.d/zfs.conf
STAMP=/etc/fil-one/bootstrap-complete
# The same fixed subnet as staging. Nothing on this host filters by it today;
# it is fixed so that a later rule can.
FILONE_SUBNET=172.18.0.0/16

MIB=1048576
GIB=$((1024 * MIB))
# The cache dataset's record size. Ingot's cache files average 226 MB, and
# larger records write them in fewer, larger writes and free them in fewer
# blocks when Ingot evicts. See docs/decisions/2026-11-prod-us-east-2.md.
CACHE_RECORDSIZE=$((1 * MIB))
# The ZFS ARC's ceiling, sized in docs/decisions/2026-11-prod-us-east-2.md
# from the memory everything else on the host needs.
ARC_MAX=$((256 * GIB))

fail() { die "check '$1' failed: $2"; }

# Compare stdin with a file: prints same, differs or absent. cmp exits 2 when
# it cannot read the file, which for root means it is not there.
compare_file() {
  local status=0
  cmp -s - "$1" || status=$?
  # cmp stops reading at the first difference, and reads nothing when the
  # path is absent. Read the rest, so the writer never meets a closed pipe,
  # which pipefail and set -e would turn into a silent exit.
  cat >/dev/null || true
  case "$status" in
    0) echo same ;;
    1) echo differs ;;
    *) echo absent ;;
  esac
}

# Install stdin at a path, mode 0644, unless the path already holds exactly
# that. Says so when it writes.
install_if_changed() {
  local destination="$1" tmp
  tmp="$(mktemp)" || die "mktemp failed"
  if ! cat >"$tmp"; then
    rm -f "$tmp"
    die "could not write $tmp"
  fi
  if ! cmp -s "$tmp" "$destination"; then
    if ! install -m 0644 "$tmp" "$destination"; then
      rm -f "$tmp"
      die "could not write $destination"
    fi
    echo "  wrote $destination"
  fi
  rm -f "$tmp"
}

ipv4_to_int() { # prints the address as a number, or fails
  local IFS=. a b c d octet
  [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || return 1
  read -r a b c d <<<"$1"
  for octet in "$a" "$b" "$c" "$d"; do
    [ "$((10#$octet))" -le 255 ] || return 1
  done
  echo $(((10#$a << 24) | (10#$b << 16) | (10#$c << 8) | 10#$d))
}

# The FILONE_MACHINE node.conf records, or nothing when it records none or does
# not exist. diff against empty input prints every line of the file after
# "> ". The last assignment wins, as when filone_init sources the file.
recorded_machine() {
  local lines
  lines="$(printf '' | diff - "$NODE_CONF" 2>/dev/null)" || true
  sed -n 's/^> FILONE_MACHINE=//p' <<<"$lines" | tail -n 1
}

# Whether an address is inside an address or network as UFW prints it.
in_network() { # in_network <address> <address[/prefix]>
  local address network prefix=32 mask
  address="$(ipv4_to_int "$1")" || return 1
  case "$2" in */*) prefix="${2#*/}" ;; esac
  [[ "$prefix" =~ ^[0-9]{1,2}$ ]] || return 1
  [ "$prefix" -le 32 ] || return 1
  network="$(ipv4_to_int "${2%/*}")" || return 1
  mask=$(((0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF))
  [ $((address & mask)) -eq $((network & mask)) ]
}

# Docker's log rotation: json-file for every container this Docker creates.
# A change applies only to containers created after the restart, so it is made
# before the first one exists.
daemon_json() {
  cat <<'JSON'
{
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "50m",
    "max-file": "5"
  }
}
JSON
}

# The ARC cap: the zfs module reads it when it loads, at boot. The file holds
# this one line, exactly what the runbook's hand-run command writes, so a run
# after that command finds it the same.
zfs_modprobe_conf() {
  echo "options zfs zfs_arc_max=$ARC_MAX"
}

# The key unit and the Docker drop-in, as docs/decisions/2026-11-prod-us-east-2.md
# gives them, are files in the node's directory, which the runbook installs
# from the checkout. The key unit loads both pools' keys before
# zfs-mount.service mounts them, the state pool's first, so a cache pool that
# did not import leaves the state pool unlocked and mounted. The drop-in makes
# Docker wait for the pools to mount and refuse to start while the state pool
# or the cache dataset is missing, or any dataset of either is unmounted.
HOST_FILES="$RUNNING_FROM/nodes/$NODE/host"
key_unit() { cat "$HOST_FILES/$KEY_UNIT"; }
docker_dropin() { cat "$HOST_FILES/$(basename "$DOCKER_DROPIN")"; }

# --- 1. Verify, changing nothing ---------------------------------------------

[ "$(id -u)" -eq 0 ] || fail root "must run as root"
# git prints the real path, so a symlink at $CHECKOUT that leads to the pool
# is refused as well. Its own message stays visible: it also refuses a
# checkout another user owns.
toplevel="$(git -C "$RUNNING_FROM" rev-parse --show-toplevel)" ||
  fail checkout "expected a git checkout at $RUNNING_FROM"
[ "$toplevel" = "$CHECKOUT" ] ||
  fail checkout "this script runs from the checkout at $toplevel; the node's checkout belongs at $CHECKOUT, on the OS disk. Clone the repository there and run it from there"
for file in "$KEY_UNIT" "$(basename "$DOCKER_DROPIN")"; do
  [ -r "$HOST_FILES/$file" ] ||
    fail checkout "$HOST_FILES/$file is missing; the checkout is incomplete"
done

# The address SSH is admitted from. Read at run time rather than committed:
# this repository is public.
[ -n "${JUMP_HOST_ADDRESS:-}" ] ||
  fail "jump host address" "set JUMP_HOST_ADDRESS to the jump host's public IPv4 address"
ipv4_to_int "$JUMP_HOST_ADDRESS" >/dev/null ||
  fail "jump host address" "JUMP_HOST_ADDRESS is '$JUMP_HOST_ADDRESS', not an IPv4 address"

# The machine within the node. An argument rather than an environment variable,
# so a value exported in the shell cannot pick it.
[ "$#" -eq 1 ] ||
  fail machine "pass the machine within the node, a or b, as the only argument"
case "$1" in
  a | b) MACHINE="$1" ;;
  *) fail machine "the machine is '$1'; it must be a or b" ;;
esac
recorded="$(recorded_machine)"
[ -z "$recorded" ] || [ "$recorded" = "$MACHINE" ] ||
  fail machine "$NODE_CONF records this host as machine $recorded, not $MACHINE. Run bootstrap with $recorded, or correct $NODE_CONF by hand if the record is wrong"

for pool in "$POOL" "$CACHE_POOL"; do
  zpool list -H -o name "$pool" >/dev/null 2>&1 ||
    fail "pool imported" "pool '$pool' is not imported"
done

# A pool property, failing the named check when zfs cannot read it.
pool_value() { # pool_value <check> <pool> <property>
  zfs get -H -o value "$3" "$2" || fail "$1" "cannot read $3 of $2"
}

value="$(pool_value "pool mountpoint" "$POOL" mountpoint)"
[ "$value" = "$POOL_MOUNTPOINT" ] ||
  fail "pool mountpoint" "$POOL is mounted at '$value', expected $POOL_MOUNTPOINT"
value="$(pool_value "pool mounted" "$POOL" mounted)"
[ "$value" = yes ] || fail "pool mounted" "$POOL is not mounted"
# A dataset with canmount=noauto or off can be mounted by hand, and still stays
# unmounted at boot, where the Docker drop-in then refuses to start Docker.
value="$(pool_value "pool canmount" "$POOL" canmount)"
[ "$value" = on ] ||
  fail "pool canmount" "$POOL canmount is '$value', expected on; it would not mount at boot"
# The cache pool's root dataset mounts nowhere, so that nothing written to it
# by mistake lands on the OS disk or over the state pool's tree.
value="$(pool_value "cache mountpoint" "$CACHE_POOL" mountpoint)"
[ "$value" = none ] ||
  fail "cache mountpoint" "$CACHE_POOL's root dataset has the mount point '$value', expected none; only $CACHE_DATASET mounts"
# The cache dataset is created with its pool, by hand, because the Docker
# drop-in keeps Docker down until it exists, and this script needs Docker.
# Section 1's dataset checks below check its properties.
zfs list -H -o name "$CACHE_DATASET" >/dev/null 2>&1 ||
  fail "cache dataset" "$CACHE_DATASET does not exist. Create it once $POOL/fil-one/ingot exists, with 'zfs create -p $POOL/fil-one/ingot' if it does not: zfs create -o recordsize=1M -o mountpoint=$CACHE_MOUNTPOINT $CACHE_DATASET. Docker stays down until it exists"
# The cache dataset mounts inside $POOL/fil-one/ingot. Created after it, that
# dataset or $POOL/fil-one would mount over the cache and hide it, and Ingot
# would write its cache to the state pool.
zfs list -H -o name "$POOL/fil-one/ingot" >/dev/null 2>&1 ||
  fail "cache dataset" "$CACHE_DATASET exists but $POOL/fil-one/ingot does not, and creating it now would mount it over the cache. Unmount $CACHE_DATASET, run 'zfs create -p $POOL/fil-one/ingot', then 'zfs mount $CACHE_DATASET'"

for pool in "$POOL" "$CACHE_POOL"; do
  value="$(zpool get -H -o value health "$pool")" ||
    fail "pool health" "cannot read the health of $pool"
  [ "$value" = ONLINE ] || fail "pool health" "$pool is $value, expected ONLINE"
done

# A pool's tree as zpool status prints it. zpool status indents the config by
# two spaces per level after a tab: the pool, its top-level vdevs, then their
# members. Sections such as logs, cache, special or spares sit at the pool's
# level after the pool's own tree. A pool and its drives stay ONLINE while they
# count read, write or checksum errors, so every row of the pool's tree must
# count none. Sets status and, from the tree: vdevs and vdev_names, the
# top-level vdevs; members and member_names, the devices below them; bad, the
# rows not ONLINE; kernel, the devices named by kernel name; extra, the
# sections outside the tree; errors, the rows counting errors.
read_pool_tree() { # read_pool_tree <check> <pool>
  local layout
  status="$(zpool status "$2")" || fail "$1" "cannot read zpool status $2"
  layout="$(awk -v pool="$2" '
    function count_errors() {
      if ($3 != "0" || $4 != "0" || $5 != "0") errors = errors " " $1 "=" $3 "/" $4 "/" $5
    }
    function device() {
      if ($2 != "ONLINE") bad = bad " " $1 "=" $2
      if ($1 ~ /^(nvme[0-9]+n[0-9]+|sd[a-z]+)/) kernel = kernel " " $1
      count_errors()
    }
    /^\tNAME/ { in_config = 1; next }
    in_config && /^$/ { in_config = 0 }
    !in_config { next }
    /^\t[^ \t]/ {
      section = $1
      if (section != pool) extra = extra " " section; else count_errors()
      next
    }
    section != pool { next }
    /^\t  [^ ]/ { vdevs++; vdev_names = vdev_names " " $1; device() }
    /^\t    [^ ]/ { members++; member_names = member_names " " $1; device() }
    END { printf "%d|%s|%d|%s|%s|%s|%s|%s\n", vdevs, vdev_names, members, member_names, bad, kernel, extra, errors }
  ' <<<"$status")"
  IFS='|' read -r vdevs vdev_names members member_names bad kernel extra errors <<<"$layout"
}

# The drives a pool's partitions are on, sorted, one per line: each device's
# name without its -part<n>.
drives_of() { # drives_of <device>...
  local device
  for device in "$@"; do printf '%s\n' "${device%-part*}"; done | sort
}

# What every device in a pool's tree must be: ONLINE, named by
# /dev/disk/by-id as a partition, and counting no errors, with no device
# outside the tree and no data errors. Uses what read_pool_tree set.
check_pool_devices() { # check_pool_devices <check> <pool> <kind> <device>...
  local check="$1" pool="$2" kind="$3" device
  shift 3
  [ -z "$bad" ] || fail "$check" "$pool devices not ONLINE:$bad"
  [ -z "$kernel" ] ||
    fail "$check" "$pool devices named by kernel name, which can change between boots:$kernel"
  for device in "$@"; do
    [[ "$device" =~ -part[0-9]+$ ]] ||
      fail "$check" "$pool's device $device is a whole drive; the storage record builds the $kind from one partition of each drive"
  done
  [ -z "$extra" ] ||
    fail "$check" "$pool has devices outside its $kind, which the storage record does not describe:$extra"
  [ -z "$errors" ] ||
    fail "pool errors" "$pool counts read/write/checksum errors:$errors. Find the cause, then clear them with 'zpool clear $pool'"
  grep -qx 'errors: No known data errors' <<<"$status" ||
    fail "pool errors" "zpool status $pool does not report 'No known data errors'"
}

# The state pool: one mirror of a partition on each of two drives.
read_pool_tree "pool mirror" "$POOL"
{ [ "$vdevs" = 1 ] && [[ "$vdev_names" == " mirror-"* ]] && [ "$members" = 2 ]; } ||
  fail "pool mirror" "$POOL should be one mirror of two partitions; zpool status shows $vdevs top-level vdev(s),$vdev_names, with $members member(s)"
# shellcheck disable=SC2086 # one device name per word
check_pool_devices "pool mirror" "$POOL" mirror $member_names
# shellcheck disable=SC2086
state_drives="$(drives_of $member_names)"
[ "$(uniq <<<"$state_drives" | wc -l)" -eq 2 ] ||
  fail "pool mirror" "both halves of $POOL's mirror are on one drive:$member_names"

# The cache pool: a stripe of the other partition of the same two drives, each
# partition a top-level vdev of its own.
read_pool_tree "cache stripe" "$CACHE_POOL"
{ [ "$vdevs" = 2 ] && [ "$members" = 0 ]; } ||
  fail "cache stripe" "$CACHE_POOL should be a stripe of two partitions, each a top-level vdev; zpool status shows $vdevs top-level vdev(s),$vdev_names, with $members device(s) below them"
# shellcheck disable=SC2086
check_pool_devices "cache stripe" "$CACHE_POOL" stripe $vdev_names
# shellcheck disable=SC2086
[ "$(drives_of $vdev_names)" = "$state_drives" ] ||
  fail "cache stripe" "$CACHE_POOL's partitions,$vdev_names, are not on the drives $POOL's mirror uses; each drive holds one partition of each pool"

# The properties the storage record creates both pools with. ashift is fixed
# when a pool is created, so a pool built without it must be built again.
for pool in "$POOL" "$CACHE_POOL"; do
  for setting in ashift=12 autotrim=on; do
    value="$(zpool get -H -o value "${setting%%=*}" "$pool")" ||
      fail "pool properties" "cannot read ${setting%%=*} of $pool"
    [ "$value" = "${setting#*=}" ] ||
      fail "pool properties" "$pool ${setting%%=*} is '$value', expected ${setting#*=}"
  done
  # OpenZFS reads acltype=posixacl back as posix.
  for setting in compression=lz4 atime=off xattr=sa acltype=posix; do
    value="$(pool_value "pool properties" "$pool" "${setting%%=*}")"
    [ "$value" != posixacl ] || value=posix
    [ "$value" = "${setting#*=}" ] ||
      fail "pool properties" "$pool ${setting%%=*} is '$value', expected ${setting#*=}"
  done

  value="$(pool_value "pool encryption" "$pool" encryption)"
  [ "$value" = aes-256-gcm ] || fail "pool encryption" "$pool encryption is '$value', expected aes-256-gcm"
  value="$(pool_value "pool key status" "$pool" keystatus)"
  [ "$value" = available ] || fail "pool key status" "$pool key status is '$value', expected available"
  value="$(pool_value "pool key location" "$pool" keylocation)"
  [ "$value" = "$POOL_KEYLOCATION" ] ||
    fail "pool key location" "$pool key location is '$value', expected $POOL_KEYLOCATION; the key would not load at boot"
  # The key status stays available when the key file goes after the pool is
  # unlocked. A dry-run load reads the file and tests it against the pool
  # without loading anything.
  zfs load-key -n "$pool" >/dev/null ||
    fail "pool key file" "${POOL_KEYLOCATION#file://} does not unlock $pool, so the pool would stay locked after a reboot"
done
# The cache pool returns errors when its drive fails rather than blocking every
# read and write; the state pool keeps ZFS's default, wait.
value="$(zpool get -H -o value failmode "$CACHE_POOL")" ||
  fail "pool properties" "cannot read failmode of $CACHE_POOL"
[ "$value" = continue ] ||
  fail "pool properties" "$CACHE_POOL failmode is '$value', expected continue: zpool set failmode=continue $CACHE_POOL"

# Sizes come from the pools' sizes, which `zpool get size` reports as a fixed
# number of bytes for a mirror and for a stripe, so every run computes the same
# values.
pool_size="$(zpool get -Hp -o value size "$POOL")" ||
  fail "pool size" "cannot read the size of $POOL"
[[ "$pool_size" =~ ^[0-9]+$ ]] || fail "pool size" "cannot read the size of $POOL from '$pool_size'"
cache_size="$(zpool get -Hp -o value size "$CACHE_POOL")" ||
  fail "pool size" "cannot read the size of $CACHE_POOL"
[[ "$cache_size" =~ ^[0-9]+$ ]] || fail "pool size" "cannot read the size of $CACHE_POOL from '$cache_size'"

# The key unit must hold exactly what the storage record gives, and be enabled
# in its own right. is-enabled also exits 0 for a static or indirect unit,
# which nothing starts at boot, so its answer is read rather than its status.
case "$(key_unit | compare_file "$KEY_UNIT_FILE")" in
  absent)
    fail "key unit" "$KEY_UNIT_FILE is missing, so the pools would stay locked after a reboot"
    ;;
  differs)
    key_unit | diff -u "$KEY_UNIT_FILE" - >&2 || true
    fail "key unit" "$KEY_UNIT_FILE differs from the storage record's unit above, so a pool may stay locked after a reboot"
    ;;
esac
value="$(systemctl is-enabled "$KEY_UNIT" 2>/dev/null)" || true
[ "$value" = enabled ] ||
  fail "key unit" "$KEY_UNIT is '${value:-unknown}', not enabled, so the pools would stay locked after a reboot"
# A drop-in can empty ExecStart and put another command in its place, so each
# key-loading command must be among the commands systemd will run, with its
# failure failing the unit.
execstart="$(systemctl show -p ExecStart --value "$KEY_UNIT")"
while IFS= read -r load_key; do
  grep -qF -- "argv[]=/bin/sh -c $load_key ; ignore_errors=no" <<<"$execstart" ||
    fail "key unit" "$KEY_UNIT does not run '$load_key', so a drop-in overrides $KEY_UNIT_FILE and a pool would stay locked after a reboot"
done < <(key_unit | sed -n "s/^ExecStart=\/bin\/sh -c '\(.*\)'\$/\1/p")
# The drop-in must hold exactly what the storage record gives, and systemd
# must have loaded it.
case "$(docker_dropin | compare_file "$DOCKER_DROPIN")" in
  absent)
    fail "docker drop-in" "$DOCKER_DROPIN is missing, so Docker could start before the pools mount"
    ;;
  differs)
    docker_dropin | diff -u "$DOCKER_DROPIN" - >&2 || true
    fail "docker drop-in" "$DOCKER_DROPIN differs from the storage record's drop-in above, so Docker could start before the pools mount"
    ;;
esac
grep -qxF "$DOCKER_DROPIN" <<<"$(systemctl show -p DropInPaths --value docker.service | tr ' ' '\n')" ||
  fail "docker drop-in" "systemd does not load $DOCKER_DROPIN for docker.service, so Docker could start before the pools mount"
# A later drop-in can empty ExecStartPre and drop the guard with it, or add it
# back with a "-" prefix that ignores its failure, so the guard must be among
# the commands systemd will run, with its failure stopping the start.
guard="$(docker_dropin | sed -n "s/^ExecStartPre=\/bin\/sh -c '\(.*\)'\$/\1/p")"
grep -qF -- "argv[]=/bin/sh -c $guard ; ignore_errors=no" <<<"$(systemctl show -p ExecStartPre --value docker.service)" ||
  fail "docker drop-in" "docker.service does not run the mount guard before it starts, so another drop-in overrides $DOCKER_DROPIN"

# Docker is asked about after the pools, because the drop-in keeps it down
# while the cache dataset is missing, and the pool checks name the cause.
command -v docker >/dev/null || fail docker "docker is not installed"
# Asked first, so that a later failed `docker network inspect` means the
# network is missing rather than that the daemon is down.
docker info >/dev/null 2>&1 || fail "docker daemon" "the Docker daemon is not answering"
# deploy-apps.sh runs `pull --policy missing`, and 2.40 is the oldest Compose
# verified to have it. Only the major and minor are compared, as on staging.
compose_version="$(docker compose version --short 2>/dev/null)" ||
  fail "compose version" "the docker compose plugin is not installed"
[[ "$compose_version" =~ ^v?([0-9]+)\.([0-9]+) ]] ||
  fail "compose version" "cannot read the Compose version from '$compose_version'"
if [ "${BASH_REMATCH[1]}" -lt 2 ] ||
  { [ "${BASH_REMATCH[1]}" -eq 2 ] && [ "${BASH_REMATCH[2]}" -lt 40 ]; }; then
  fail "compose version" "Docker Compose $compose_version is installed; FilOne needs 2.40 or later"
fi

command -v ufw >/dev/null || fail "ufw active" "ufw is not installed"
ufw_status="$(ufw status)" || fail "ufw active" "could not read ufw status"
grep -qx 'Status: active' <<<"$ufw_status" || fail "ufw active" "ufw is not active"
# Port 22 from the jump host: `22`, `22/tcp` or the OpenSSH profile, allowed
# or rate-limited, from the address itself or a network that holds it. A rule
# scoped to one interface or one destination address may not admit the
# address SSH arrives on, so it does not count.
ssh_rule='^(22(/tcp)?|OpenSSH) +(ALLOW|LIMIT)( IN)? +([0-9.]+(/[0-9]+)?)( |$)'
# Any rule: To, action, direction and the first word of From.
ufw_rule='^(.*[^ ]) +(ALLOW|DENY|REJECT|LIMIT)( (IN|OUT|FWD))? +([^ ]+)'

# Whether a UFW rule's To column may take in TCP port 22. Only a port list or
# range that leaves 22 out, or a UDP rule, is taken not to; an address alone,
# Anywhere and any application profile are taken to.
may_cover_ssh() { # may_cover_ssh <To column>
  local to="${1%% on *}" ports item
  local -a items
  ports="${to##* }"
  case "$ports" in */udp) return 1 ;; esac
  ports="${ports%/tcp}"
  [[ "$ports" =~ ^[0-9][0-9,:]*$ ]] || return 0
  IFS=, read -r -a items <<<"$ports"
  for item in "${items[@]}"; do
    case "$item" in
      *:*) [ "${item%%:*}" -gt 22 ] || [ "${item#*:}" -lt 22 ] || return 0 ;;
      *) [ "$item" -ne 22 ] || return 0 ;;
    esac
  done
  return 1
}

# UFW applies the first rule that matches, so a rule that denies or rejects
# the jump host's SSH above the one admitting it shuts SSH out, however the
# current session survives. Rules are read in order up to the first of either.
ssh_admitted=0
ssh_denied=""
while IFS= read -r line; do
  # A rule's comment can hold any word, an action among them.
  line="${line%% # *}"
  if [[ "$line" =~ $ssh_rule ]]; then
    if in_network "$JUMP_HOST_ADDRESS" "${BASH_REMATCH[5]}"; then
      ssh_admitted=1
      break
    fi
    continue
  fi
  [[ "$line" =~ $ufw_rule ]] || continue
  case "${BASH_REMATCH[2]}" in DENY | REJECT) ;; *) continue ;; esac
  [ "${BASH_REMATCH[4]:-IN}" = IN ] || continue
  case "$line" in *"(v6)"*) continue ;; esac
  to="${BASH_REMATCH[1]}"
  [ "${BASH_REMATCH[5]}" = Anywhere ] || in_network "$JUMP_HOST_ADDRESS" "${BASH_REMATCH[5]}" || continue
  may_cover_ssh "$to" || continue
  ssh_denied="$line"
  break
done <<<"$ufw_status"
[ -z "$ssh_denied" ] ||
  fail "ssh rule" "the UFW rule '$ssh_denied' comes before any rule admitting port 22 from $JUMP_HOST_ADDRESS, and UFW applies the first that matches. This script changes no firewall rule; fix it by hand, keeping your current session open"
[ "$ssh_admitted" -eq 1 ] ||
  fail "ssh rule" "no UFW rule admits port 22 from $JUMP_HOST_ADDRESS on every interface and local address. This script changes no firewall rule; fix it by hand, keeping your current session open"

# An existing filone network must be the one staging uses.
if docker network inspect filone >/dev/null 2>&1; then
  actual_subnet="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' filone)" ||
    fail "filone network" "cannot read the subnet of the filone network"
  [ "$actual_subnet" = "$FILONE_SUBNET" ] ||
    fail "filone network" "the filone network uses $actual_subnet, expected $FILONE_SUBNET"
fi

# daemon.json is written only where none exists. A file someone else wrote may
# hold settings of theirs, so a different one is shown and left alone rather
# than replaced. Writing means restarting Docker, so it needs Docker idle.
daemon_json_state="$(daemon_json | compare_file "$DAEMON_JSON")"
case "$daemon_json_state" in
  differs)
    daemon_json | diff -u "$DAEMON_JSON" - >&2 || true
    fail "docker log config" "$DAEMON_JSON differs from the log rotation above. Merge the rotation into it by hand and restart Docker, then run this again"
    ;;
  absent)
    # Stopped containers count too: they keep the log settings they were
    # created with, so they would start again without rotation.
    containers="$(docker ps -aq)" ||
      fail "docker idle" "cannot list containers, so cannot tell whether restarting Docker is safe"
    [ -z "$containers" ] ||
      fail "docker idle" "$DAEMON_JSON needs writing and Docker restarting, but containers exist, and they would keep logging without rotation. Remove them first"
    ;;
esac

# zfs.conf is written only where none exists. A file someone else wrote may
# hold other zfs module options, so a different one is shown and left alone.
zfs_conf_state="$(zfs_modprobe_conf | compare_file "$ZFS_MODPROBE_CONF")"
if [ "$zfs_conf_state" = differs ]; then
  zfs_modprobe_conf | diff -u "$ZFS_MODPROBE_CONF" - >&2 || true
  fail "zfs arc cap" "$ZFS_MODPROBE_CONF differs from the ARC cap above. Move any other zfs options to a file of their own under /etc/modprobe.d, leave only the line above in it, then run this again"
fi

# The state pool's datasets, and the size property each sets: control state is
# reserved or capped, and so are Piri's directory and Ingot's catalog log.
#
# postgres's reservation is half the state pool. With Ingot's cache on a pool
# of its own, only Postgres and OpenBao grow without a cap, and OpenBao's raft
# store is small, so the reservation mostly keeps the capped datasets from
# taking what Postgres was promised; above it, Postgres can still grow into the
# rest of the pool.
#
# piri holds what piri init writes and the config provision-apps.sh renders;
# its blobs go to object storage.
#
# caddy holds Caddy's certificates, ACME account keys and autosaved config, and
# alloy the write-ahead log Alloy buffers telemetry in while Grafana Cloud is
# unreachable. Each has a quota of its own so that neither can grow into the
# pool the other datasets share. The two sizes are this script's choice; no
# record sets them.
#
# compat holds the IST-1 compatibility server's shards. An upload stays in
# their scratch directories until it commits, so it is on the mirror, and it
# grows while Ingot or central is unreachable, so it is capped. 200 GiB is the
# starting size; growing it to about 700 GiB needs the drives repartitioned.
#
# nodes/prod/us-east-2 binds these mount points, under /mnt/data/fil-one, into
# the containers, and tests/ checks that every bind there under /mnt lies in
# one of them or in the cache dataset below.
# Two things there depend on this layout. Its node.env sets
# FILONE_CONTROL_DIR=/mnt/data/fil-one/control and
# FILONE_DATA_DIR=/mnt/data/fil-one/ingot, because lib.sh's defaults are the
# cloud nodes' /mnt/fil-one paths, and FILONE_STATE_DIR_IS_MOUNT=true, so that
# filone_init refuses to run while control/state is unmounted as well as while
# the control directory is. And Ingot keeps its segments and cache under
# one data directory, so its compose file binds the cache dataset as that
# directory, for the cache, and ingot/segments over its segments.
percent() { echo $((pool_size * $1 / 100 / MIB * MIB)); }
datasets="
control/postgres reservation $(percent 50)
control/openbao reservation $((10 * GIB))
control/state quota $((50 * GIB))
control/caddy quota $((1 * GIB))
control/alloy quota $((10 * GIB))
piri quota $((50 * GIB))
ingot/segments quota $((50 * GIB))
compat quota $((200 * GIB))
"
# The datasets zfs create -p makes on the way, which set nothing of their own.
parents="fil-one fil-one/control fil-one/ingot"

# The cache pool holds one dataset, Ingot's data directory, which has the pool
# to itself: no quota, and 1 MiB records. It mounts at the path the state
# pool's layout gave ingot/blobs, inside data/fil-one/ingot, so the compose
# binds stay as they were. zfs mount -a, which zfs-mount.service runs at boot,
# mounts by path across every imported pool, so it mounts after its parent.
# Section 1 found it exists.

dataset_value() { # dataset_value <property> <dataset>
  zfs get -Hp -o value "$1" "$2" || fail datasets "cannot read $1 of $2"
}

# An existing dataset is never changed: a smaller quota on one that holds data
# is not something to apply unattended. Every difference is reported before
# the run stops, and nothing is created while any remains.
mismatches=0
mismatch() { # mismatch <dataset> <property> <actual> <expected>
  echo "ERROR: $1: $2 is $3, expected $4" >&2
  mismatches=$((mismatches + 1))
}
# What every existing dataset must be, parent or not: mounted where it
# belongs, so that a dataset created under it lands on it, mounted again at
# boot, and unlocked by its pool's key, the only one the key unit loads for
# that pool at boot.
check_existing() { # check_existing <dataset> <mount point>
  actual="$(dataset_value mountpoint "$1")"
  [ "$actual" = "$2" ] || mismatch "$1" mountpoint "$actual" "$2"
  actual="$(dataset_value mounted "$1")"
  [ "$actual" = yes ] || mismatch "$1" mounted "$actual" yes
  actual="$(dataset_value canmount "$1")"
  [ "$actual" = on ] || mismatch "$1" canmount "$actual" on
  actual="$(dataset_value encryptionroot "$1")"
  [ "$actual" = "${1%%/*}" ] || mismatch "$1" encryptionroot "$actual" "${1%%/*}"
}
# A quota or reservation, which must be the expected value, none reading 0.
check_size() { # check_size <dataset> <property> <expected>
  actual="$(dataset_value "$2" "$1")"
  [ "$actual" = "$3" ] || mismatch "$1" "$2" "$actual" "$3"
}
# A quota above the datasets caps them all together, and a reservation there
# takes space they were promised, so the pools' root datasets and the parents
# must set neither. zfs get -p reads none as 0.
# The pool checks above cover the root datasets' mounts and keys.
for dataset in "$POOL" "$CACHE_POOL"; do
  check_size "$dataset" quota 0
  check_size "$dataset" reservation 0
done
for name in $parents; do
  dataset="$POOL/$name"
  zfs list -H -o name "$dataset" >/dev/null 2>&1 || continue
  check_size "$dataset" quota 0
  check_size "$dataset" reservation 0
  check_existing "$dataset" "$POOL_MOUNTPOINT/$name"
done
while read -r name property want; do
  [ -n "$name" ] || continue
  dataset="$POOL/fil-one/$name"
  zfs list -H -o name "$dataset" >/dev/null 2>&1 || continue
  # Its other size property must be none.
  for check_property in quota reservation; do
    expected=0
    [ "$check_property" != "$property" ] || expected="$want"
    check_size "$dataset" "$check_property" "$expected"
  done
  check_existing "$dataset" "$POOL_MOUNTPOINT/fil-one/$name"
done <<<"$datasets"
actual="$(dataset_value recordsize "$CACHE_DATASET")"
[ "$actual" = "$CACHE_RECORDSIZE" ] || mismatch "$CACHE_DATASET" recordsize "$actual" "$CACHE_RECORDSIZE"
check_size "$CACHE_DATASET" quota 0
check_size "$CACHE_DATASET" reservation 0
check_existing "$CACHE_DATASET" "$CACHE_MOUNTPOINT"
# Ingot's cache on the state pool, from the layout before the split, would
# take the cache dataset's mount point and fill the pool Postgres is on.
if zfs list -H -o name "$POOL/fil-one/ingot/blobs" >/dev/null 2>&1; then
  echo "ERROR: $POOL/fil-one/ingot/blobs exists; Ingot's cache belongs on $CACHE_DATASET, which mounts at $CACHE_MOUNTPOINT" >&2
  mismatches=$((mismatches + 1))
fi
[ "$mismatches" -eq 0 ] ||
  fail datasets "$mismatches dataset value(s) differ from this script's and were left alone.
       Change them by hand with 'zfs set' or 'zfs mount', or change this script, then run it again.
       A quota or reservation expected to be 0 is cleared with 'zfs set <property>=none'.
       A record size applies only to files created after 'zfs set recordsize=<size>'.
       A dataset with an encryption root of its own must be created again under its pool's key,
       or made to inherit it with 'zfs change-key -i' once its own key is loaded."

# --- 2. Datasets -------------------------------------------------------------

while read -r name property want; do
  [ -n "$name" ] || continue
  dataset="$POOL/fil-one/$name"
  zfs list -H -o name "$dataset" >/dev/null 2>&1 && continue
  echo "  creating $dataset ($property $want)"
  zfs create -p -o "$property=$want" "$dataset" || fail datasets "could not create $dataset"
done <<<"$datasets"

# Each one where the bind mounts will look for it, and mounted there, so that
# nothing lands on the pool's root dataset instead.
check_mounted() { # check_mounted <dataset> <mount point>
  actual="$(dataset_value mountpoint "$1")"
  [ "$actual" = "$2" ] || fail "datasets mounted" "$1 is at '$actual', expected $2"
  [ "$(dataset_value mounted "$1")" = yes ] || fail "datasets mounted" "$1 is not mounted"
}
for name in $parents $(awk 'NF { print "fil-one/" $1 }' <<<"$datasets"); do
  check_mounted "$POOL/$name" "$POOL_MOUNTPOINT/$name"
done
check_mounted "$CACHE_DATASET" "$CACHE_MOUNTPOINT"
# A dataset mounted later at or above the cache's mount point hides it while
# ZFS still reports the cache mounted, so the mount the path resolves to must
# be the cache's.
value="$(findmnt -n -o SOURCE --target "$CACHE_MOUNTPOINT")" ||
  fail "cache mounted" "cannot read what is mounted at $CACHE_MOUNTPOINT"
[ "$value" = "$CACHE_DATASET" ] ||
  fail "cache mounted" "$CACHE_MOUNTPOINT resolves to $value, not $CACHE_DATASET, which is hidden under it. Unmount $value and the cache, then run 'zfs mount -a'"

# --- 3. Docker's log rotation ------------------------------------------------

if [ "$daemon_json_state" = absent ]; then
  install -d -m 0755 /etc/docker
  daemon_json | install_if_changed "$DAEMON_JSON"
  echo "  restarting Docker"
  systemctl restart docker.service ||
    fail "docker restart" "Docker did not restart with the new $DAEMON_JSON"
  docker info >/dev/null || fail "docker restart" "Docker did not come back after the restart"
fi

# --- 4. The ZFS ARC cap ------------------------------------------------------

# Applies from the next time the zfs module loads. The running ARC keeps its
# ceiling until then; docs/decisions/2026-11-prod-us-east-2.md gives the
# command that lowers it on a live host. An initramfs that holds the module
# loads it before the root filesystem, with the copy of zfs.conf it was built
# with, so it is built again, for every installed kernel: a kernel update
# waiting for a reboot boots from its own initramfs.
if [ "$zfs_conf_state" = absent ]; then
  install -d -m 0755 /etc/modprobe.d
  zfs_modprobe_conf | install_if_changed "$ZFS_MODPROBE_CONF"
  initramfs="/boot/initrd.img-$(uname -r)"
  initramfs_files="$(lsinitramfs "$initramfs")" ||
    fail "zfs arc cap" "cannot list $initramfs. If it holds zfs.ko, run 'update-initramfs -u -k all', or the cap will not apply at boot"
  if grep -q '/zfs\.ko' <<<"$initramfs_files"; then
    echo "  updating the initramfs, which holds the zfs module"
    update-initramfs -u -k all ||
      fail "zfs arc cap" "update-initramfs failed. Run 'update-initramfs -u -k all' by hand, or the cap will not apply at boot"
  fi
fi

# --- 5. FilOne's paths, network, node.conf and units -------------------------

install -d -m 0700 /run/fil-one /run/fil-one/secrets /run/fil-one/bao
# 999 is Postgres's user in its image.
install -d -m 0700 -o 999 -g 999 /run/fil-one/postgres
install -d -m 0755 /etc/fil-one /etc/tmpfiles.d
install_if_changed /etc/tmpfiles.d/filone.conf <<'TMPFILES'
d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
d /run/fil-one/postgres 0700 999 999 -
TMPFILES

# Section 1 checked the subnet of one that exists.
docker network inspect filone >/dev/null 2>&1 ||
  docker network create --subnet "$FILONE_SUBNET" filone ||
  fail "filone network" "could not create the filone network"

# filone_init reads this and then nodes/$NODE/node.env.
install_if_changed "$NODE_CONF" <<CONF
FILONE_NODE=$NODE
FILONE_MACHINE=$MACHINE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
CONF

FILONE_CHECKOUT="$RUNNING_FROM"
sync_systemd_units

# When bootstrap first finished. Written once, so a later run changes nothing.
if [ "$(compare_file "$STAMP" </dev/null)" = absent ]; then
  date -u +%Y-%m-%dT%H:%M:%SZ | install_if_changed "$STAMP"
fi

# node.env commits this value, so it is printed rather than written: 80% of
# the cache pool's size, leaving room above the budget for bodies in flight
# and for the share ZFS keeps back for itself.
# provision-apps.sh refuses to start until it is set.
echo "prod/us-east-2 bootstrap complete"
echo "Set this in nodes/$NODE/node.env:"
echo "  INGOT_LOCAL_BLOB_MAX_BYTES=$((cache_size * 80 / 100))"
