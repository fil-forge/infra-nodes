#!/bin/sh
# Postgres's archive_command: push one WAL segment to the backup bucket with
# WAL-G, under the config rendered for this cluster.
#
# Usage: filone-wal-push <segment path>
#
# scripts/host/lib/walg.sh renders, in the directory bound here as /etc/wal-g:
#
#   <system identifier>.json  each cluster's config, its archive named for the
#                             same identifier
#   wal-g-version             the WAL-G version to run, from node.env's pin
#   discard-wal               the off switch, set by hand
#
# Choosing the config by the identifier this cluster reports, for every
# segment, means no config rendered for another cluster is ever used. A
# cluster initialised again, before a pass has rendered its own, finds none:
# the push fails, Postgres keeps the segment and retries, and the archive
# alert watches. Otherwise its first segments would go up under the earlier
# cluster's prefix, in front of that cluster's archive.
#
# Exits 1, which Postgres counts and retries, for anything missing here. An
# exit above 125 would take the archiver down, uncounted, and Postgres would
# restart it.
set -eu

segment="$1"

if [ -e /etc/wal-g/discard-wal ]; then
  echo "filone-wal-push: /etc/wal-g/discard-wal is set, so $segment is discarded, not archived" >&2
  exit 0
fi

version="$(cat /etc/wal-g/wal-g-version 2>/dev/null || true)"
case "$version" in
  v[0-9]*) ;;
  *)
    echo "filone-wal-push: no WAL-G version at /etc/wal-g/wal-g-version yet" >&2
    exit 1 ;;
esac
walg="/opt/wal-g/$version/wal-g"
if [ ! -x "$walg" ]; then
  echo "filone-wal-push: WAL-G $version is not installed at $walg" >&2
  exit 1
fi

# Postgres runs archive_command in the data directory. LC_ALL=C keeps the
# label the sed matches in English.
sysid="$(LC_ALL=C pg_controldata -D . | sed -n 's/^Database system identifier: *//p')"
if [ -z "$sysid" ]; then
  echo "filone-wal-push: could not read this cluster's system identifier" >&2
  exit 1
fi
config="/etc/wal-g/$sysid.json"
if [ ! -r "$config" ]; then
  echo "filone-wal-push: no WAL-G config for cluster $sysid at $config yet" >&2
  exit 1
fi

# One upload at a time. With more, WAL-G uploads the segments after this one
# in the background, and while this one is a timeline history file, which it
# checks for an earlier copy by reading that back, it checks those segments
# the same way, and the backup key may not read them.
WALG_UPLOAD_CONCURRENCY=1 exec "$walg" --config "$config" wal-push "$segment"
