#!/usr/bin/env bash
# Tests for scripts/host/report-pool-health.sh, run from any machine:
#
#   scripts/host/tests/report-pool-health.test.sh
#
# The script runs as root and reads the pool through `zpool status`. Here a
# stub zpool answers from files in the case's state directory and appends every
# call to a log: `zpool version` with the release in zpool-version, 2.4.0 by
# default, `zpool status -j --json-int` with status.json, in the shape OpenZFS
# 2.4 prints, and `zpool status -p` with status.txt, in the shape OpenZFS 2.2
# prints in the C locale. The script and lib.sh are copied into a temporary directory
# with /etc/fil-one, /run/fil-one and /mnt moved under the case's own root, and
# stub id, stat and install commands stand in for root, a mounted control
# volume and root ownership. Nothing outside the temporary directory changes.
#
# Plain bash 4.4 or later, plus jq, which the script needs itself.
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
SCRIPTS="$(cd "$HERE/.." && pwd)"
REAL_INSTALL="$(command -v install)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/report-pool-health-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=testnode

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
  local bin="$1"

  # A file zpool-fails makes `zpool status` fail, as it does when the module
  # is not loaded or the option is unknown to an older release.
  cat >"$bin/zpool" <<'STUB'
#!/usr/bin/env bash
echo "zpool $*" >>"$STUB_STATE/calls"
if [ "$1" = version ]; then
  version=2.4.0
  [ -e "$STUB_STATE/zpool-version" ] && read -r version <"$STUB_STATE/zpool-version"
  printf 'zfs-%s-1\nzfs-kmod-%s-1\n' "$version" "$version"
  exit 0
fi
[ -e "$STUB_STATE/zpool-fails" ] && { echo "zpool stub: failing" >&2; exit 1; }
if [ "$2" = -p ]; then
  echo "LC_ALL=$LC_ALL TZ=$TZ" >>"$STUB_STATE/calls"
  cat "$STUB_STATE/status.txt"
else
  cat "$STUB_STATE/status.json"
fi
STUB

  printf '#!/usr/bin/env bash\necho 0\n' >"$bin/id"

  # is_mounted compares a directory's device with the root's. A file
  # control-unmounted puts the control volume on the root's device.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && { echo 1; exit 0; }
[ -e "$STUB_STATE/control-unmounted" ] && echo 1 || echo 2
STUB

  # The real install, without the root ownership a test run cannot set.
  cat >"$bin/install" <<STUB
#!/usr/bin/env bash
args=()
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o | -g) shift 2 ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "\${args[@]}"
STUB

  chmod +x "$bin"/*
}

# Every case runs the same stubs, so the file writes them once. On macOS a
# newly written executable takes about 30 ms longer to start the first time.
BIN="$WORK/bin"
mkdir -p "$BIN"
write_stubs "$BIN"

# --- Fixtures ----------------------------------------------------------------

# One pool as `zpool status -j --json-int <pool>` reports it: the vdev tree
# nested under "vdevs", the latest scan under "scan_stats", and the count of
# permanent data errors as "error_count".
#   pool_json <name> <state> <scan function> <scan state> <end> <scan errors>
#             <data errors> <checksum errors on the second disk>
pool_json() {
  local scan=""
  if [ "$3" != - ]; then
    scan=$(printf ',"scan_stats":{"function":"%s","state":"%s","start_time":1699990000,"end_time":%s,"to_examine":1000,"examined":1000,"skipped":0,"processed":0,"errors":%s,"bytes_per_scan":0,"pass_start":1699990000,"scrub_pause":0,"scrub_spent_paused":0,"issued_bytes_per_scan":0,"issued":1000}' \
      "$3" "$4" "$5" "$6")
  fi
  cat <<JSON
"$1": {
  "name": "$1", "type": "POOL", "state": "$2", "guid": 1, "txg": 1,
  "spa_version": 5000, "zpl_version": 5,
  "vdevs": {
    "$1": {
      "name": "$1", "vdev_type": "root", "guid": 2, "state": "$2",
      "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
      "vdevs": {
        "mirror-0": {
          "name": "mirror-0", "vdev_type": "mirror", "guid": 3, "state": "$2",
          "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
          "vdevs": {
            "disk-a": {
              "name": "disk-a", "vdev_type": "disk", "guid": 4, "state": "ONLINE",
              "read_errors": 0, "write_errors": 0, "checksum_errors": 0, "slow_ios": 0
            },
            "disk-b": {
              "name": "disk-b", "vdev_type": "disk", "guid": 5, "state": "ONLINE",
              "read_errors": 1, "write_errors": 2, "checksum_errors": $8, "slow_ios": 0
            }
          }
        }
      }
    }
  },
  "error_count": $7$scan
}
JSON
}

write_status() { # write_status <pool_json output>...
  {
    echo '{"output_version": {"command": "zpool status", "vers_major": 0, "vers_minor": 1}, "pools": {'
    local first=1 pool
    for pool in "$@"; do
      [ "$first" -eq 1 ] || echo ','
      first=0
      printf '%s\n' "$pool"
    done
    echo '}}'
  } >"$STUB_STATE/status.json"
}

# One pool as OpenZFS 2.2's `zpool status -p` prints it, the scan line given
# whole, and the read, write and checksum errors on the second disk.
#   pool_text <name> <state> <scan line or -> <errors line> <read> <write> <cksum>
pool_text() {
  printf '  pool: %s\n state: %s\n' "$1" "$2"
  [ "$3" = - ] || printf '  scan: %s\n' "$3"
  printf 'config:\n\n'
  printf '\tNAME        STATE     READ WRITE CKSUM\n'
  printf '\t%-11s %-8s %5d %5d %5d\n' "$1" "$2" 0 0 0
  printf '\t  mirror-0  %-8s %5d %5d %5d\n' "$2" 0 0 0
  printf '\t    sda     ONLINE   %5d %5d %5d\n' 0 0 0
  printf '\t    sdb     ONLINE   %5d %5d %5d\n' "$5" "$6" "$7"
  printf '\nerrors: %s\n' "$4"
}

write_text() { # write_text <pool_text output>...
  local pool
  for pool in "$@"; do printf '%s\n\n' "$pool"; done >"$STUB_STATE/status.txt"
  echo 2.2.2 >"$STUB_STATE/zpool-version"
}

# --- Cases -------------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  STUB_STATE="$CASE/state"
  SRC="$CASE/src"
  CHECKOUT="$ROOT/opt/fil-one"
  CONTROL="$ROOT/mnt/data/fil-one/control"
  METRICS="$CONTROL/state/metrics"
  PROM="$METRICS/zfs_pool.prom"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/run/fil-one" "$CONTROL" "$STUB_STATE" "$SRC" \
    "$CHECKOUT/nodes/$NODE"
  : >"$STUB_STATE/calls"

  cat >"$CHECKOUT/nodes/$NODE/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/data/fil-one/control
ENV
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
CONF

  # The code under test, with its absolute paths moved under the case root.
  # node.env is read from the checkout, so its control path moves too.
  cp -R "$SCRIPTS/report-pool-health.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/report-pool-health.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$CHECKOUT/nodes/$NODE/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_report() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/report-pool-health.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
lacks_metric() { [ -f "$PROM" ] && ! grep -q "^$1[{ ]" "$PROM"; }
called() { grep -qxF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }

# Every sample's family has exactly one HELP and one TYPE line, which is what
# the textfile collector needs to parse the file. A family declared twice would
# take every textfile metric on the node down with it.
well_formed() {
  local family
  [ -f "$PROM" ] || return 1
  while read -r family; do
    [ "$(grep -c "^# HELP $family " "$PROM")" -eq 1 ] || return 1
    [ "$(grep -c "^# TYPE $family gauge$" "$PROM")" -eq 1 ] || return 1
  done < <(grep -v "^#" "$PROM" | sed -e "s/[{ ].*//" | sort -u)
  awk '!/^#/ && !/^[a-z_]+\{[^}]*\} [0-9]+$/ { bad = 1 } END { exit bad }' "$PROM"
}

show_output_on_failure() {
  local before="$1"
  [ "$failures" -eq "$before" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

before=$failures
new_case "healthy mirror, last scrub clean"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
run_report
check "succeeds" succeeded
check "asks zpool for every pool as JSON with integers" called "zpool status -j --json-int"
check "on 2.4, does not read the text" not_called "zpool status -p"
check "writes zfs_pool.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses as one family per name" well_formed
check "reports the scrub's errors" has_line 'zfs_pool_scan_errors{zpool="data",function="scrub"} 0'
check "reports when the scrub ended" has_line 'zfs_pool_scan_end_timestamp{zpool="data",function="scrub"} 1700000000'
check "reports the pool's data errors" has_line 'zfs_pool_data_errors{zpool="data"} 0'
check "reports the root vdev" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="data",type="checksum"} 0'
check "reports the mirror" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="mirror-0",type="read"} 0'
check "reports each disk's read errors" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="read"} 1'
check "reports each disk's write errors" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="write"} 2'
check "reports each disk's checksum errors" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 0'
check "leaves no temporary file behind" no_temp_files
check "leaves the pool state to the zfs collector" lacks_metric zfs_pool_state
show_output_on_failure "$before"

before=$failures
new_case "scrub found errors"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 3 2 7)"
run_report
check "succeeds" succeeded
check "reports the scrub's errors" has_line 'zfs_pool_scan_errors{zpool="data",function="scrub"} 3'
check "reports the permanent data errors" has_line 'zfs_pool_data_errors{zpool="data"} 2'
check "reports the disk's checksum errors" has_line 'zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 7'
show_output_on_failure "$before"

before=$failures
new_case "resilver in progress"
write_status "$(pool_json data DEGRADED RESILVER SCANNING 0 0 0 0)"
run_report
check "succeeds" succeeded
check "labels the scan a resilver" has_line 'zfs_pool_scan_errors{zpool="data",function="resilver"} 0'
check "reports no end time while it runs" has_line 'zfs_pool_scan_end_timestamp{zpool="data",function="resilver"} 0'
check "reports no scrub" lacks_metric 'zfs_pool_scan_errors{zpool="data",function="scrub"}'
show_output_on_failure "$before"

before=$failures
new_case "never scanned"
write_status "$(pool_json data ONLINE NONE NONE 0 0 0 0)"
run_report
check "succeeds" succeeded
check "reports no scan" lacks_metric zfs_pool_scan_errors
check "reports no scan end" lacks_metric zfs_pool_scan_end_timestamp
check "still reports the data errors" has_line 'zfs_pool_data_errors{zpool="data"} 0'
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "no scan stats at all"
write_status "$(pool_json data ONLINE - - - - 0 0)"
run_report
check "succeeds" succeeded
check "reports no scan" lacks_metric zfs_pool_scan_errors
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "two pools"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)" \
  "$(pool_json spare ONLINE SCRUB FINISHED 1700000500 1 0 0)"
run_report
check "succeeds" succeeded
check "reports the first pool" has_line 'zfs_pool_scan_errors{zpool="data",function="scrub"} 0'
check "reports the second pool" has_line 'zfs_pool_scan_errors{zpool="spare",function="scrub"} 1'
check "keeps each pool's vdevs apart" has_line 'zfs_pool_vdev_errors{zpool="spare",vdev="disk-b",type="read"} 1'
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "zpool fails"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
run_report
cp "$PROM" "$CASE/previous.prom" 2>/dev/null || echo "no first report" >"$CASE/previous.prom"
touch "$STUB_STATE/zpool-fails"
run_report
check "exits non-zero" failed
check "says zpool status failed" said "zpool status"
check "leaves the last report in place" cmp -s "$PROM" "$CASE/previous.prom"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "zpool prints something other than JSON"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
run_report
cp "$PROM" "$CASE/previous.prom" 2>/dev/null || echo "no first report" >"$CASE/previous.prom"
echo "no pools available" >"$STUB_STATE/status.json"
run_report
check "exits non-zero" failed
check "leaves the last report in place" cmp -s "$PROM" "$CASE/previous.prom"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, last scrub clean"
write_text "$(pool_text sp-pool ONLINE \
  'scrub repaired 0B in 01:02:03 with 0 errors on Thu Dec  4 01:26:04 2025' \
  'No known data errors' 1 2 3)"
run_report
check "succeeds" succeeded
check "reads the text, with exact numbers" called "zpool status -p"
check "in the C locale and UTC" called "LC_ALL=C TZ=UTC"
check "does not ask for JSON" not_called "zpool status -j --json-int"
check "the file parses as one family per name" well_formed
check "reports the scrub's errors" has_line 'zfs_pool_scan_errors{zpool="sp-pool",function="scrub"} 0'
check "reports when the scrub ended" has_line 'zfs_pool_scan_end_timestamp{zpool="sp-pool",function="scrub"} 1764811564'
check "reports the pool's data errors" has_line 'zfs_pool_data_errors{zpool="sp-pool"} 0'
check "reports the root vdev" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="sp-pool",type="read"} 0'
check "reports the mirror" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="mirror-0",type="write"} 0'
check "reports each disk's read errors" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="sdb",type="read"} 1'
check "reports each disk's write errors" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="sdb",type="write"} 2'
check "reports each disk's checksum errors" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="sdb",type="checksum"} 3'
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

# Staging's machine A, as its ZFS 2.2.2 printed it, cut to three of the
# raidz2's 24 disks: a status and action note across several lines above the
# scan, and disks named by id.
before=$failures
new_case "ZFS 2.2, sp-pool as machine A prints it"
cat >"$STUB_STATE/status.txt" <<'TEXT'
  pool: sp-pool
 state: ONLINE
status: Some supported and requested features are not enabled on the pool.
	The pool can still be used, but some features are unavailable.
action: Enable all features using 'zpool upgrade'. Once this is done,
	the pool may no longer be accessible by software that does not support
	the features. See zpool-features(7) for details.
  scan: scrub repaired 0B in 00:50:00 with 0 errors on Sun Dec 13 01:14:02 2026
config:

	NAME                        STATE     READ WRITE CKSUM
	sp-pool                     ONLINE       0     0     0
	  raidz2-0                  ONLINE       0     0     0
	    scsi-35000cca2c7f2b3f5  ONLINE       0     0     0
	    sdd                     ONLINE       0     0     0
	    sde                     ONLINE       0     0     0

errors: No known data errors
TEXT
echo 2.2.2-0ubuntu9.5 >"$STUB_STATE/zpool-version"
run_report
check "succeeds" succeeded
check "reports when the scrub ended" has_line 'zfs_pool_scan_end_timestamp{zpool="sp-pool",function="scrub"} 1797124442'
check "reports the raidz2 vdev" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="raidz2-0",type="checksum"} 0'
check "reports a disk named by id" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="scsi-35000cca2c7f2b3f5",type="read"} 0'
check "reports no vdev from the status note" lacks_metric 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="The"'
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, scrub found errors, two pools"
write_text "$(pool_text sp-pool ONLINE \
  'scrub repaired 4096B in 1 days 02:03:04 with 3 errors on Sun Dec 14 03:00:10 2025' \
  "2 data errors, use '-v' for a list" 0 0 7)" \
  "$(pool_text spare ONLINE 'resilvered 1048576B in 00:10:00 with 0 errors on Mon Dec 15 09:12:00 2025' \
  'No known data errors' 0 0 0)"
run_report
check "succeeds" succeeded
check "reports the scrub's errors" has_line 'zfs_pool_scan_errors{zpool="sp-pool",function="scrub"} 3'
check "reads a scrub that took over a day" has_line 'zfs_pool_scan_end_timestamp{zpool="sp-pool",function="scrub"} 1765681210'
check "reports the permanent data errors" has_line 'zfs_pool_data_errors{zpool="sp-pool"} 2'
check "reports the disk's checksum errors" has_line 'zfs_pool_vdev_errors{zpool="sp-pool",vdev="sdb",type="checksum"} 7'
check "reports the second pool's resilver" has_line 'zfs_pool_scan_end_timestamp{zpool="spare",function="resilver"} 1765789920'
check "keeps each pool's vdevs apart" has_line 'zfs_pool_vdev_errors{zpool="spare",vdev="sdb",type="checksum"} 0'
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, resilver in progress"
write_text "$(pool_text sp-pool DEGRADED 'resilver in progress since Mon Dec 15 09:12:00 2025' \
  'No known data errors' 0 0 0)"
run_report
check "succeeds" succeeded
check "reports no end time while it runs" has_line 'zfs_pool_scan_end_timestamp{zpool="sp-pool",function="resilver"} 0'
check "reports no scan errors, which the text does not give" lacks_metric zfs_pool_scan_errors
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, scrub canceled"
write_text "$(pool_text sp-pool ONLINE 'scrub canceled on Sun Dec 14 03:00:10 2025' \
  'No known data errors' 0 0 0)"
run_report
check "succeeds" succeeded
check "reports when it was canceled" has_line 'zfs_pool_scan_end_timestamp{zpool="sp-pool",function="scrub"} 1765681210'
check "reports no scan errors, which the text does not give" lacks_metric zfs_pool_scan_errors
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, never scanned"
write_text "$(pool_text sp-pool ONLINE 'none requested' 'No known data errors' 0 0 0)"
run_report
check "succeeds" succeeded
check "reports no scan" lacks_metric zfs_pool_scan_end_timestamp
check "still reports the data errors" has_line 'zfs_pool_data_errors{zpool="sp-pool"} 0'
check "the file parses as one family per name" well_formed
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.2, text with no pool in it"
write_text "$(pool_text sp-pool ONLINE 'none requested' 'No known data errors' 0 0 0)"
run_report
cp "$PROM" "$CASE/previous.prom" 2>/dev/null || echo "no first report" >"$CASE/previous.prom"
echo "no pools available" >"$STUB_STATE/status.txt"
run_report
check "exits non-zero" failed
check "says it could not read the text" said "could not read zpool status output as text"
check "leaves the last report in place" cmp -s "$PROM" "$CASE/previous.prom"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

malformed_text_cases=(
  "an unknown scan line|error scrub in progress since Sun Dec 14 03:00:10 2025|No known data errors|unknown scan line in pool sp-pool"
  "no errors: line|none requested||no errors: line for pool sp-pool"
)
for malformed in "${malformed_text_cases[@]}"; do
  IFS='|' read -r description scan errors message <<<"$malformed"
  before=$failures
  new_case "ZFS 2.2, text with $description"
  write_text "$(pool_text sp-pool ONLINE "$scan" "${errors:-No known data errors}" 0 0 0)"
  [ -n "$errors" ] || sed -i.bak '/^errors:/d' "$STUB_STATE/status.txt"
  run_report
  check "fails, saying $message" said "$message"
  show_output_on_failure "$before"
done

before=$failures
new_case "ZFS 2.2, pool with no vdev rows"
printf '  pool: sp-pool\n state: ONLINE\nconfig:\n\n\tNAME        STATE     READ WRITE CKSUM\n\nerrors: No known data errors\n' \
  >"$STUB_STATE/status.txt"
echo 2.2.2 >"$STUB_STATE/zpool-version"
run_report
check "fails, naming the pool" said "no vdev rows for pool sp-pool"
check "writes nothing" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "ZFS 2.3.0, the first release with JSON"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
echo 2.3.0 >"$STUB_STATE/zpool-version"
run_report
check "asks for JSON" called "zpool status -j --json-int"
check "reports from it" has_line 'zfs_pool_scan_errors{zpool="data",function="scrub"} 0'
show_output_on_failure "$before"

before=$failures
new_case "zpool version unreadable"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
echo "" >"$STUB_STATE/zpool-version"
run_report
check "exits non-zero" failed
check "says what it could not read" said "could not read the OpenZFS release"
check "writes nothing" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "control volume not mounted"
write_status "$(pool_json data ONLINE SCRUB FINISHED 1700000000 0 0 0)"
touch "$STUB_STATE/control-unmounted"
run_report
check "exits non-zero" failed
check "says the control volume is not mounted" said "control volume is not mounted"
check "writes nothing" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "help and unknown options"
run_report --help
check "help succeeds" succeeded
check "help prints the header" said "Usage:"
run_report --bogus
check "an unknown option fails" failed
check "and names it" said "unknown option: --bogus"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
