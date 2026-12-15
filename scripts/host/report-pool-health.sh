#!/usr/bin/env bash
# Report the node's ZFS pools' scrub results and error counts to Alloy's
# textfile collector.
#
# The pool's state (online, degraded, faulted and so on) does not come from
# here: Alloy's zfs collector reads it from the kernel on every scrape, as
# node_zfs_zpool_state. What the kernel does not publish is what the last scrub
# found and the error counters `zpool status` prints, so this reads them from
# `zpool status` and writes zfs_pool.prom:
#
#   zfs_pool_scan_errors{zpool, function}         errors the latest scrub or
#                                                 resilver could not repair
#   zfs_pool_scan_end_timestamp{zpool, function}  when it ended; 0 while it runs
#   zfs_pool_data_errors{zpool}                   files with permanent errors
#   zfs_pool_vdev_errors{zpool, vdev, type}       read, write and checksum
#                                                 errors per vdev since the
#                                                 pool was imported (at boot)
#                                                 or last cleared
#
# A pool that has never been scrubbed or resilvered has no scan series.
#
# OpenZFS 2.3 and later print the status as JSON, `zpool status -j
# --json-int`, which prod/us-east-2's ZFS 2.4 does. Older releases have no -j,
# and staging's machine A runs Ubuntu 24.04's ZFS 2.2, so there this reads the
# text `zpool status -p` prints, in the C locale and UTC, into the same shape.
# The text gives no error count for a scan that is running or was canceled, so
# on those releases such a scan reports its end time and no
# zfs_pool_scan_errors.
#
# Runs from filone-pool-health.timer every five minutes on a node whose state
# is on ZFS; the runbook enables the timer there. Run it by hand, as root, to
# report now. It reads the pool and changes nothing but its own file, so it
# takes no lock. When zpool fails, the last report stays in place and the run
# fails: node_textfile_mtime_seconds for the file then stops moving, which is
# what central's not-reporting alert reads.
#
# Usage:
#   scripts/host/report-pool-health.sh
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  "") ;;
  -h|--help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "unknown option: $1" ;;
esac

# --- Helpers -----------------------------------------------------------------

# True on OpenZFS 2.3 or later. `zpool version` prints the userland release
# first, as zfs-2.2.2-0ubuntu9.4 or zfs-2.4.0-1; the kernel module's follows.
zpool_has_json() {
  local version major minor
  version="$(zpool version)" || die "zpool version failed; see its error above"
  version="${version%%$'\n'*}"
  [[ "$version" =~ ^zfs-([0-9]+)\.([0-9]+) ]] ||
    die "could not read the OpenZFS release from zpool version: $version"
  major="${BASH_REMATCH[1]}"
  minor="${BASH_REMATCH[2]}"
  ((major > 2 || (major == 2 && minor >= 3)))
}

# Turns `zpool status -p` text, as OpenZFS 2.1 and 2.2 print it in the C
# locale, into the parts of `zpool status -j --json-int` the report reads:
#   pools.<pool>.scan_stats  function, state, end_time and, for a finished
#                            scan, errors
#   pools.<pool>.vdevs       every row of the config table, flat
#   pools.<pool>.error_count from the "errors:" line
# awk splits the text into tab-separated records and jq builds the JSON, which
# parses the scan's end time, a ctime() date in UTC, with strptime. A scan line
# it does not know, a pool with no vdev rows or no "errors:" line fails the
# run, rather than leaving series out of the report.
status_text_to_json() {
  awk -v OFS='\t' '
    /^ *pool: / { pool = $2; print "pool", pool; in_config = 0; next }
    pool == "" { next }
    /^ *scan: / {
      line = $0
      sub(/^ *scan: /, "", line)
      if (match(line, /^scrub repaired .* with [0-9]+ errors on /)) {
        n = split(substr(line, 1, RLENGTH), words, " ")
        print "scan", "SCRUB", "FINISHED", words[n - 2], substr(line, RLENGTH + 1)
      } else if (match(line, /^resilvered .* with [0-9]+ errors on /)) {
        n = split(substr(line, 1, RLENGTH), words, " ")
        print "scan", "RESILVER", "FINISHED", words[n - 2], substr(line, RLENGTH + 1)
      } else if (match(line, /^(scrub|resilver) canceled on /)) {
        split(line, words, " ")
        print "scan", toupper(words[1]), "CANCELED", "", substr(line, RLENGTH + 1)
      } else if (line ~ /^(scrub|resilver) (in progress|paused) since /) {
        split(line, words, " ")
        print "scan", toupper(words[1]), "SCANNING", "", ""
      } else if (line != "none requested") {
        print "unknown-scan", line
      }
      next
    }
    /^[ \t]*NAME[ \t]+STATE[ \t]+READ[ \t]+WRITE[ \t]+CKSUM/ { in_config = 1; next }
    /^errors: No known data errors/ { print "errors", 0; in_config = 0; next }
    /^errors: [0-9]+ data errors/ { print "errors", $2; in_config = 0; next }
    /^errors: / { in_config = 0; next }
    in_config && NF >= 5 && $3 ~ /^[0-9]+$/ && $4 ~ /^[0-9]+$/ && $5 ~ /^[0-9]+$/ {
      print "vdev", $1, $3, $4, $5
    }
  ' | LC_ALL=C jq -R -n '
    def ctime_to_unix: gsub(" +"; " ") | strptime("%a %b %d %H:%M:%S %Y") | mktime;
    reduce (inputs | split("\t")) as $record ({pools: {}, pool: null};
      if $record[0] == "pool" then
        .pool = $record[1] | .pools[.pool] = {name: .pool, vdevs: {}}
      elif $record[0] == "scan" then
        .pools[.pool].scan_stats = (
          {function: $record[1], state: $record[2],
           end_time: (if $record[4] == "" then 0 else $record[4] | ctime_to_unix end)}
          + if $record[3] == "" then {} else {errors: ($record[3] | tonumber)} end)
      elif $record[0] == "vdev" then
        .pools[.pool].vdevs[$record[1]] = {name: $record[1],
          read_errors: ($record[2] | tonumber), write_errors: ($record[3] | tonumber),
          checksum_errors: ($record[4] | tonumber)}
      elif $record[0] == "errors" then
        .pools[.pool].error_count = ($record[1] | tonumber)
      elif $record[0] == "unknown-scan" then
        error("unknown scan line in pool \(.pool): \($record[1])")
      else . end)
    | if .pools == {} then error("no pool in the zpool status output") else . end
    | .pools[] |= if .vdevs == {} then error("no vdev rows for pool \(.name)")
                  elif .error_count == null then error("no errors: line for pool \(.name)")
                  else . end
    | {pools}
  '
}

# --- Report ------------------------------------------------------------------

filone_init

if zpool_has_json; then
  status="$(zpool status -j --json-int)" || die "zpool status failed; see its error above"
else
  text="$(LC_ALL=C TZ=UTC zpool status -p)" || die "zpool status failed; see its error above"
  status="$(status_text_to_json <<<"$text")" || die "could not read zpool status output as text"
fi

# Written aside and moved, as deploy.prom is, so a scrape never reads half a
# file. Every family is declared once, here, and in no other file.
tmp="$(mktemp "$FILONE_METRICS_DIR/.zfs-pool.XXXXXX")"
trap 'rm -f "$tmp"' EXIT

jq -r '
  def esc: tostring | gsub("\\\\"; "\\\\") | gsub("\""; "\\\"") | gsub("\n"; "\\n");
  def family($name; $help): "# HELP \($name) \($help)", "# TYPE \($name) gauge";
  [.pools // {} | to_entries[] | .key as $pool | .value | {pool: $pool, item: .}] as $pools
  | ($pools | map(select(.item.scan_stats.function // "NONE" | IN("SCRUB", "RESILVER")))) as $scanned
  | family("zfs_pool_scan_errors"; "Errors the latest scrub or resilver of the pool could not repair."),
    ($scanned[] | select(.item.scan_stats.errors != null) | "zfs_pool_scan_errors{zpool=\"\(.pool | esc)\",function=\"\(.item.scan_stats.function | ascii_downcase)\"} \(.item.scan_stats.errors)"),
    family("zfs_pool_scan_end_timestamp"; "Unix time the latest scrub or resilver of the pool ended, 0 while it runs."),
    ($scanned[] | "zfs_pool_scan_end_timestamp{zpool=\"\(.pool | esc)\",function=\"\(.item.scan_stats.function | ascii_downcase)\"} \(.item.scan_stats.end_time)"),
    family("zfs_pool_data_errors"; "Files in the pool with permanent errors."),
    ($pools[] | select(.item.error_count != null) | "zfs_pool_data_errors{zpool=\"\(.pool | esc)\"} \(.item.error_count)"),
    family("zfs_pool_vdev_errors"; "Read, write and checksum errors on a vdev of the pool since it was imported or last cleared."),
    ($pools[] | .pool as $pool | .item.vdevs // {} | .. | objects | select(has("checksum_errors"))
      | . as $vdev | ("read", "write", "checksum")
      | "zfs_pool_vdev_errors{zpool=\"\($pool | esc)\",vdev=\"\($vdev.name | esc)\",type=\"\(.)\"} \($vdev[. + "_errors"])")
' <<<"$status" >"$tmp" || die "could not read zpool status output as JSON"

chmod 0644 "$tmp"
mv "$tmp" "$FILONE_METRICS_DIR/zfs_pool.prom"
