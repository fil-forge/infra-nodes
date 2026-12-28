# shellcheck shell=bash
# Stubs and helpers shared by the tests for
# scripts/host/bootstrap-prod-us-east-2.sh, the
# bootstrap-prod-us-east-2.*.test.sh files next to this one. Each sources this
# file, runs its cases and ends with finish. Each runs from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.pool-checks.test.sh
#
# The script runs as root against a real pool, so here it runs against stubs.
# Each case puts stub zfs, zpool, docker, ufw, systemctl, findmnt, git and id commands first
# on PATH. They answer from files in a temporary directory and append every
# call to a log the assertions read. Stub install, cmp, diff and rm commands
# absorb the file reads and writes: a path under /etc, /run, /mnt, /var/lib or
# /root is moved under the case's own root directory. The script reads and
# writes those paths only through these commands, so nothing outside the
# temporary directory changes, even on a host with FilOne installed.
#
# Plain bash 4.4 or later, with no dependencies beyond the ones the script
# itself has.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the scripts
# under test find theirs. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/../bootstrap-prod-us-east-2.sh"
REAL_CMP="$(command -v cmp)"
REAL_DIFF="$(command -v diff)"
REAL_RM="$(command -v rm)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/bootstrap-prod-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# The state pool's size and the cache pool's, round numbers so the expected
# values below can be checked by hand.
POOL_SIZE=500000000000
CACHE_POOL_SIZE=14000000000000
MIB=1048576
GIB=1073741824
# Documentation addresses (RFC 5737), never real ones.
JUMP=192.0.2.10
OTHER=198.51.100.7

# The values bootstrap must compute from the pool sizes: a percentage of the
# state pool, rounded down to a whole MiB, a fixed size, or a percentage of the
# cache pool.
EXPECT_POSTGRES_RESERVATION=$((POOL_SIZE * 50 / 100 / MIB * MIB))
EXPECT_OPENBAO_RESERVATION=$((10 * GIB))
EXPECT_STATE_QUOTA=$((50 * GIB))
EXPECT_CADDY_QUOTA=$((1 * GIB))
EXPECT_ALLOY_QUOTA=$((10 * GIB))
EXPECT_PIRI_QUOTA=$((50 * GIB))
EXPECT_COMPAT_QUOTA=$((200 * GIB))
EXPECT_SEGMENTS_QUOTA=$((50 * GIB))
EXPECT_BLOB_BUDGET=$((CACHE_POOL_SIZE * 80 / 100))
EXPECT_BLOBS_RECORDSIZE=$((1 * MIB))
# 256 GiB, written out so that a change to the script's arithmetic shows.
EXPECT_ZFS_CONF='options zfs zfs_arc_max=274877906944'

failures=0
current=""

pass() { printf '  ok   %s\n' "$current: $1"; }
flunk() {
  printf '  FAIL %s\n' "$current: $1"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then pass "$description"; else flunk "$description"; fi
}

# --- Stubs -------------------------------------------------------------------

write_stubs() {
  local bin="$1" tool

  cat >"$bin/id" <<'STUB'
#!/usr/bin/env bash
echo "id $*" >>"$STUB_STATE/calls"
[ "$1" = -u ] && { cat "$STUB_STATE/uid"; exit 0; }
exit 1
STUB

  # Where git says the checkout the script runs from is. No file means the
  # script is not in a checkout.
  cat >"$bin/git" <<'STUB'
#!/usr/bin/env bash
echo "git $*" >>"$STUB_STATE/calls"
[ "$*" = "-C $STUB_RUNNING_FROM rev-parse --show-toplevel" ] || exit 1
cat "$STUB_STATE/checkout" 2>/dev/null
STUB

  # Datasets are directories under $STUB_STATE/zfs, named with % for /, and
  # each property is a file in its directory. An unset quota or reservation
  # reads 0, which is what `zfs get -p` prints for none, and an unset
  # mountpoint is inherited from the nearest ancestor that sets one. An unset
  # encryptionroot reads the dataset's pool, as for one that inherits its key,
  # and an unset canmount reads on, its default. An unset recordsize reads
  # 131072, the 128K the pool's datasets inherit.
  # A file get-fails-<property> makes reading that property fail.
  cat >"$bin/zfs" <<'STUB'
#!/usr/bin/env bash
echo "zfs $*" >>"$STUB_STATE/calls"
root="$STUB_STATE/zfs"
key() { printf '%s' "$1" | tr / %; }
ds="${!#}"
case "$1" in
  list)
    [ -d "$root/$(key "$ds")" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
    echo "$ds" ;;
  get)
    prop="${@: -2:1}"
    [ ! -f "$STUB_STATE/get-fails-$prop" ] || { echo "stub zfs: get $prop failed" >&2; exit 1; }
    [ -d "$root/$(key "$ds")" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
    if [ -f "$root/$(key "$ds")/$prop" ]; then
      cat "$root/$(key "$ds")/$prop"
    elif [ "$prop" = mountpoint ]; then
      d="$ds" rest=""
      while [ ! -f "$root/$(key "$d")/mountpoint" ]; do
        [ "$d" != "${d%/*}" ] || { echo -; exit 0; }
        rest="/${d##*/}$rest"
        d="${d%/*}"
      done
      echo "$(cat "$root/$(key "$d")/mountpoint")$rest"
    else
      case "$prop" in quota|reservation) echo 0 ;; encryptionroot) echo "${ds%%/*}" ;; canmount) echo on ;; recordsize) echo 131072 ;; *) echo - ;; esac
    fi ;;
  create)
    shift
    props=""
    while [ $# -gt 1 ]; do
      case "$1" in
        -o) props="$props $2"; shift 2 ;;
        -p) shift ;;
        *) echo "stub zfs: unexpected create argument $1" >&2; exit 2 ;;
      esac
    done
    [ -d "$root/$(key "$ds")" ] && { echo "cannot create '$ds': dataset already exists" >&2; exit 1; }
    mounted=yes
    [ ! -f "$STUB_STATE/create-unmounted" ] || mounted=no
    path="$ds"
    while [ "$path" != "${path%/*}" ]; do
      if [ ! -d "$root/$(key "$path")" ]; then
        mkdir -p "$root/$(key "$path")"
        echo "$mounted" >"$root/$(key "$path")/mounted"
      fi
      path="${path%/*}"
    done
    for pair in $props; do
      printf '%s\n' "${pair#*=}" >"$root/$(key "$ds")/${pair%%=*}"
    done ;;
  load-key)
    [ "$2" = -n ] || { echo "stub zfs: load-key without -n" >&2; exit 2; }
    [ ! -f "$STUB_STATE/load-key-fails-$ds" ] || { echo "Key load error: Failed to open key material file." >&2; exit 255; }
    exit 0 ;;
  *)
    exit 0 ;;
esac
STUB

  # Imported pools are directories under $STUB_STATE/zpool, and each property
  # and the pool's status a file in its directory. A file get-fails-<property>
  # or status-fails there makes reading it fail.
  cat >"$bin/zpool" <<'STUB'
#!/usr/bin/env bash
echo "zpool $*" >>"$STUB_STATE/calls"
pool="${!#}"
dir="$STUB_STATE/zpool/$pool"
[ -d "$dir" ] || { echo "cannot open '$pool': no such pool" >&2; exit 1; }
case "$1" in
  list) echo "$pool" ;;
  get)
    prop="${@: -2:1}"
    [ ! -f "$dir/get-fails-$prop" ] || { echo "stub zpool: get $prop failed" >&2; exit 1; }
    cat "$dir/$prop" ;;
  status)
    [ ! -f "$dir/status-fails" ] || { echo "stub zpool: status failed" >&2; exit 1; }
    cat "$dir/status" ;;
  *) exit 0 ;;
esac
STUB

  cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case "$1 ${2:-}" in
  "compose version") cat "$STUB_STATE/compose-version" ;;
  "network inspect")
    [ -f "$STUB_STATE/network-subnet" ] || { echo "network filone not found" >&2; exit 1; }
    if [ "$3" = -f ]; then cat "$STUB_STATE/network-subnet"; else echo '[]'; fi ;;
  "network create")
    printf '%s\n' "$4" >"$STUB_STATE/network-subnet" ;;
  "info ")
    [ ! -f "$STUB_STATE/daemon-down" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; } ;;
  "ps -q")
    [ ! -f "$STUB_STATE/ps-fails" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
    cat "$STUB_STATE/containers" ;;
  "ps -aq")
    [ ! -f "$STUB_STATE/ps-fails" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
    cat "$STUB_STATE/containers"
    [ ! -f "$STUB_STATE/stopped-containers" ] || cat "$STUB_STATE/stopped-containers" ;;
  *) exit 0 ;;
esac
STUB

  cat >"$bin/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$1" in
  # is-enabled exits 0 for static, indirect and the other states systemctl
  # documents with 0, not only for enabled.
  is-enabled)
    state="$(cat "$STUB_STATE/enabled-$2" 2>/dev/null || echo disabled)"
    echo "$state"
    case "$state" in enabled|enabled-runtime|static|indirect|alias|generated|transient) ;; *) exit 1 ;; esac ;;
  show)
    case "$*" in
      *DropInPaths*) cat "$STUB_STATE/docker-dropins" ;;
      *ExecStartPre*) cat "$STUB_STATE/docker-execstartpre" ;;
      *ExecStart*) cat "$STUB_STATE/key-execstart" ;;
      *) exit 1 ;;
    esac ;;
  restart) [ ! -f "$STUB_STATE/restart-fails" ] ;;
  *) exit 0 ;;
esac
STUB

  cat >"$bin/ufw" <<'STUB'
#!/usr/bin/env bash
echo "ufw $*" >>"$STUB_STATE/calls"
[ "$*" = status ] && cat "$STUB_STATE/ufw-status"
exit 0
STUB

  # Writes land under $STUB_ROOT instead of on this machine.
  cat >"$bin/install" <<'STUB'
#!/usr/bin/env bash
echo "install $*" >>"$STUB_STATE/calls"
map() {
  case "$1" in
    /etc/*|/run/*|/mnt/*|/var/lib/*|/root/*) printf '%s%s' "$STUB_ROOT" "$1" ;;
    *) printf '%s' "$1" ;;
  esac
}
dirs=0
args=()
while [ $# -gt 0 ]; do
  case "$1" in
    -d) dirs=1 ;;
    -m|-o|-g) shift ;;
    *) args+=("$(map "$1")") ;;
  esac
  shift
done
if [ "$dirs" = 1 ]; then mkdir -p "${args[@]}"; exit; fi
n=${#args[@]}
dest="${args[$((n - 1))]}"
if [ "$n" -gt 2 ] || [ -d "$dest" ]; then
  mkdir -p "$dest"
  cp "${args[@]:0:$((n - 1))}" "$dest/"
else
  mkdir -p "$(dirname "$dest")"
  cp "${args[0]}" "$dest"
fi
STUB

  # cmp, diff and rm run the real command on the moved paths. rm is logged,
  # so a removal under /etc counts as a change.
  for tool in cmp diff rm; do
    cat >"$bin/$tool" <<STUB
#!/usr/bin/env bash
[ "$tool" != rm ] || echo "rm \$*" >>"\$STUB_STATE/calls"
map() {
  case "\$1" in
    /etc/*|/run/*|/mnt/*|/var/lib/*|/root/*) printf '%s%s' "\$STUB_ROOT" "\$1" ;;
    *) printf '%s' "\$1" ;;
  esac
}
args=()
for arg in "\$@"; do args+=("\$(map "\$arg")"); done
exec "\$REAL_$(printf '%s' "$tool" | tr '[:lower:]' '[:upper:]')" "\${args[@]}"
STUB
  done

  # The initramfs lists the files in $STUB_STATE/initramfs, none when there is
  # no such file. A file lsinitramfs-fails makes listing it fail.
  cat >"$bin/lsinitramfs" <<'STUB'
#!/usr/bin/env bash
echo "lsinitramfs $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/lsinitramfs-fails" ] || exit 1
cat "$STUB_STATE/initramfs" 2>/dev/null || true
STUB

  # What the cache's mount point resolves to: the cache dataset, or the source
  # in $STUB_STATE/cache-mount-source when a case hides it under another mount.
  cat >"$bin/findmnt" <<'STUB'
#!/usr/bin/env bash
echo "findmnt $*" >>"$STUB_STATE/calls"
cat "$STUB_STATE/cache-mount-source" 2>/dev/null || echo blobcache/blobs
STUB

  cat >"$bin/update-initramfs" <<'STUB'
#!/usr/bin/env bash
echo "update-initramfs $*" >>"$STUB_STATE/calls"
STUB

  cat >"$bin/uname" <<'STUB'
#!/usr/bin/env bash
[ "$*" = -r ] && { echo 7.0.0-1-generic; exit 0; }
exit 1
STUB

  chmod +x "$bin"/*
}

# Every case runs the same stubs, so the file writes them once. On macOS a
# newly written executable takes about 30 ms longer to start the first time.
BIN="$WORK/bin"
mkdir -p "$BIN"
write_stubs "$BIN"

# --- A healthy host ----------------------------------------------------------

zfs_set() { # zfs_set <dataset> <property> <value>
  local dir
  dir="$STATE/zfs/$(printf '%s' "$1" | tr / %)"
  mkdir -p "$dir"
  printf '%s\n' "$3" >"$dir/$2"
}

zpool_set() { # zpool_set <pool> <property> <value>
  mkdir -p "$STATE/zpool/$1"
  printf '%s\n' "$3" >"$STATE/zpool/$1/$2"
}

# A new case: fresh state, a host that passes every check, and no calls yet.
new_case() {
  current="$1"
  case_count=$((case_count + 1))
  CASE="$WORK/case-$case_count"
  STATE="$CASE/state"
  ROOT="$CASE/root"
  mkdir -p "$STATE/zfs" "$ROOT" "$CASE/tmp"
  : >"$STATE/calls"

  echo 0 >"$STATE/uid"
  echo /opt/fil-one/infra-nodes >"$STATE/checkout"
  echo 2.40.3 >"$STATE/compose-version"
  : >"$STATE/containers"

  local pool setting
  for pool in data blobcache; do
    zpool_set "$pool" health ONLINE
    zpool_set "$pool" ashift 12
    zpool_set "$pool" autotrim on
    for setting in encryption=aes-256-gcm keystatus=available \
      keylocation=file:///etc/zfs/keys/data.key compression=lz4 atime=off \
      xattr=sa acltype=posix; do
      zfs_set "$pool" "${setting%%=*}" "${setting#*=}"
    done
  done
  zpool_set data size "$POOL_SIZE"
  zpool_set blobcache size "$CACHE_POOL_SIZE"
  zpool_set blobcache failmode continue
  write_pool_status nvme-FIRST_DRIVE-part1 nvme-SECOND_DRIVE-part1
  write_cache_status nvme-FIRST_DRIVE-part2 nvme-SECOND_DRIVE-part2

  zfs_set data mountpoint /mnt/data
  zfs_set data mounted yes
  zfs_set blobcache mountpoint none
  zfs_set blobcache mounted no
  # The state pool's datasets the cache dataset mounts inside, which come
  # before it.
  zfs_set data/fil-one mounted yes
  zfs_set data/fil-one/ingot mounted yes
  # The cache dataset, created with its pool as the storage record gives it.
  zfs_set blobcache/blobs mountpoint /mnt/data/fil-one/ingot/blobs
  zfs_set blobcache/blobs mounted yes
  zfs_set blobcache/blobs recordsize "$EXPECT_BLOBS_RECORDSIZE"

  echo enabled >"$STATE/enabled-zfs-load-key-data.service"
  write_key_unit
  echo /etc/systemd/system/docker.service.d/10-zfs-mounted.conf >"$STATE/docker-dropins"
  write_docker_dropin
  # As systemctl show prints a command: its argv joined by spaces.
  printf '%s\n' "{ path=/bin/sh ; argv[]=/bin/sh -c $GUARD ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }" \
    >"$STATE/docker-execstartpre"
  write_key_execstart "$LOAD_KEY" "$LOAD_CACHE_KEY"

  write_ufw_status "22/tcp                     ALLOW       $JUMP"
  ROOT_BEFORE="$(root_tree)"
}

# The key unit as the storage record gives it, or with the given contents
# instead.
write_key_unit() { # write_key_unit [contents]
  local dir="$ROOT/etc/systemd/system"
  mkdir -p "$dir"
  if [ $# -gt 0 ]; then
    printf '%s' "$1" >"$dir/zfs-load-key-data.service"
    return
  fi
  cat >"$dir/zfs-load-key-data.service" <<'INI'
[Unit]
Description=Load the ZFS encryption keys for the data and blobcache pools
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus blobcache | grep -qx available || zfs load-key blobcache'

[Install]
WantedBy=zfs-mount.service
INI
}

# The commands the key unit runs to load each pool's key.
LOAD_KEY='zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'
LOAD_CACHE_KEY='zfs get -H -o value keystatus blobcache | grep -qx available || zfs load-key blobcache'

# The key unit's ExecStart as systemctl show prints it: one line per command,
# each its argv joined by spaces, here running the given commands.
write_key_execstart() { # write_key_execstart <command>...
  local command
  for command in "$@"; do
    printf '%s\n' "{ path=/bin/sh ; argv[]=/bin/sh -c $command ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }"
  done >"$STATE/key-execstart"
}

# The mount guard the drop-in runs before Docker starts.
GUARD='zfs list -H -o name data blobcache/blobs >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data blobcache/blobs | grep -vqx yes'

# The Docker drop-in as the storage record gives it, or with the given
# contents instead.
write_docker_dropin() { # write_docker_dropin [contents]
  local dir="$ROOT/etc/systemd/system/docker.service.d"
  mkdir -p "$dir"
  if [ $# -gt 0 ]; then
    printf '%s' "$1" >"$dir/10-zfs-mounted.conf"
    return
  fi
  cat >"$dir/10-zfs-mounted.conf" <<'INI'
[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c 'zfs list -H -o name data blobcache/blobs >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data blobcache/blobs | grep -vqx yes'
INI
}
case_count=0

# zpool status for the state pool, data, with one mirror of the given members.
# A member is a name, name:STATE for one that is not ONLINE, or
# name:STATE:CKSUM for one that counts checksum errors. $POOL_DATA_ERRORS, when
# set, replaces the final "No known data errors". $POOL_EXTRA, when set, is
# appended after the pool's own tree, as a logs or cache section would be.
# The status and scan lines carry tab-indented continuations, as real output
# does, which the script must not take for the config.
write_pool_status() { # write_pool_status <member>...
  write_status data "${VDEV_ROW_COUNTS:-0     0     0}" "$@"
}

# zpool status for the cache pool, blobcache, with the given devices as its
# top-level vdevs: a stripe. Each is written as a member is above, and
# $POOL_ROW_COUNTS, $POOL_DATA_ERRORS and $POOL_EXTRA apply the same way.
write_cache_status() { # write_cache_status <device>...
  write_status blobcache "" "$@"
}

# zpool status for a pool: a mirror of the devices when vdev counts are given,
# or a stripe of them when they are empty.
write_status() { # write_status <pool> <mirror-0 counts, or empty> <device>...
  local pool="$1" counts="$2" member name state cksum indent='  '
  shift 2
  mkdir -p "$STATE/zpool/$pool"
  {
    printf '  pool: %s\n state: ONLINE\n' "$pool"
    printf 'status: Some supported and requested features are not enabled on the pool.\n'
    printf '\tThe pool can still be used, but some features are unavailable.\n'
    printf '  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Nov  8 00:24:02 2026\n'
    printf 'config:\n\n'
    printf '\tNAME                    STATE     READ WRITE CKSUM\n'
    printf '\t%-22s  ONLINE       %s\n' "$pool" "${POOL_ROW_COUNTS:-0     0     0}"
    if [ -n "$counts" ]; then
      printf '\t  mirror-0              ONLINE       %s\n' "$counts"
      indent='    '
    fi
    for member in "$@"; do
      name="${member%%:*}"
      state=ONLINE
      cksum=0
      [ "$name" = "$member" ] || state="${member#*:}"
      case "$state" in *:*) cksum="${state#*:}" state="${state%%:*}" ;; esac
      printf '\t%s%-20s  %s       0     0     %s\n' "$indent" "$name" "$state" "$cksum"
    done
    [ -z "${POOL_EXTRA:-}" ] || printf '%b' "$POOL_EXTRA"
    printf '\nerrors: %s\n' "${POOL_DATA_ERRORS:-No known data errors}"
  } >"$STATE/zpool/$pool/status"
}

write_ufw_status() { # write_ufw_status <rule line>...
  local line
  {
    printf 'Status: active\n\n'
    printf 'To                         Action      From\n'
    printf -- '--                         ------      ----\n'
    for line in "$@"; do printf '%s\n' "$line"; done
    printf '80/tcp                     ALLOW       Anywhere\n'
  } >"$STATE/ufw-status"
}

# node.conf as bootstrap writes it for the given machine, or without a
# FILONE_MACHINE line when it is empty. Refreshes ROOT_BEFORE.
write_node_conf() { # write_node_conf <machine>
  mkdir -p "$ROOT/etc/fil-one"
  {
    echo FILONE_NODE=prod/us-east-2
    [ -z "$1" ] || echo "FILONE_MACHINE=$1"
    echo FILONE_CHECKOUT=/opt/fil-one/infra-nodes
    echo FILONE_GIT_REF=main
  } >"$ROOT/etc/fil-one/node.conf"
  ROOT_BEFORE="$(root_tree)"
}

run_bootstrap() { # run_bootstrap [argument...]
  # The address the script reads, or -u to run it with none.
  local jump=("JUMP_HOST_ADDRESS=${JUMP_ADDRESS:-$JUMP}")
  [ -z "${JUMP_HOST_ADDRESS_UNSET:-}" ] || jump=(-u JUMP_HOST_ADDRESS)
  # The script's arguments: machine a unless others are given, none at all
  # when NO_ARGUMENTS is set.
  local args=(a)
  [ "$#" -eq 0 ] || args=("$@")
  [ -z "${NO_ARGUMENTS:-}" ] || args=()
  set +e
  env "${jump[@]}" PATH="$BIN:$PATH" \
    STUB_STATE="$STATE" STUB_ROOT="$ROOT" TMPDIR="$CASE/tmp" \
    STUB_RUNNING_FROM="$(cd "$HERE/../../.." && pwd -P)" \
    REAL_CMP="$REAL_CMP" REAL_DIFF="$REAL_DIFF" REAL_RM="$REAL_RM" \
    bash "$SCRIPT" "${args[@]}" >"$CASE/stdout" 2>"$CASE/stderr"
  status=$?
  set -e
}

# --- Assertions --------------------------------------------------------------

called() { grep -qE "$1" "$STATE/calls"; }
not_called() { ! called "$1"; }
failed() { [ "$status" -ne 0 ]; }
succeeded() {
  [ "$status" -eq 0 ] || { sed 's/^/       /' "$CASE/stderr"; return 1; }
}
said() { grep -qF -- "$1" "$CASE/stderr"; }
printed() { grep -qF -- "$1" "$CASE/stdout"; }
prop_is() { # prop_is <dataset> <property> <value>
  [ "$(cat "$STATE/zfs/$(printf '%s' "$1" | tr / %)/$2" 2>/dev/null)" = "$3" ]
}
tmp_empty() { [ -z "$(ls -A "$CASE/tmp")" ]; }

# Every file under the case's root with its checksum.
root_files() { (cd "$ROOT" && find . -type f -exec cksum {} + | sort); }
# Every path under the case's root, then every file with its checksum.
root_tree() { (cd "$ROOT" && find . | sort) && root_files; }
# Whether the case's root is as new_case left it.
root_unchanged() { [ "$(root_tree)" = "$ROOT_BEFORE" ]; }

# Anything that would change the host. Only calls the stubs saw count, so a
# write the stubs did not absorb would show up in root_unchanged instead. A
# file install is `install -m`; `install -d` on a directory that exists
# changes nothing, and root_unchanged catches one that does not.
CHANGES='^(zfs (create|set|destroy|inherit|rename)|zpool (set|export|import)|docker network (create|rm)|systemctl (restart|start|stop|enable|disable|daemon-reload)|install -m|rm .*/etc/|update-initramfs)'
changed_nothing() { not_called "$CHANGES" && root_unchanged; }

# The script must never change a firewall rule: only `ufw status` is allowed.
only_ufw_status() { ! grep -E '^ufw ' "$STATE/calls" | grep -qvx 'ufw status'; }

# A verify failure: dies, names its check, and changes nothing.
expect_check_failure() { # expect_check_failure <check name> [argument...]
  local name="$1"
  shift
  run_bootstrap "$@"
  check "exits non-zero" failed
  check "names the check '$name'" said "check '$name' failed"
  check "changes nothing" changed_nothing
  check "calls ufw only to read its status" only_ufw_status
}

# A run the checks let through.
expect_success() {
  run_bootstrap
  check "succeeds" succeeded
  check "calls ufw only to read its status" only_ufw_status
}

# Ends a test file: exits non-zero if any check failed.
finish() {
  echo
  if [ "$failures" -ne 0 ]; then
    echo "$failures check(s) failed"
    exit 1
  fi
  echo "all checks passed"
}
