#!/usr/bin/env bash
# Fail on a bind mount of appliance data that Docker would create when missing.
#
# Usage:
#   docker compose ... config --format json | scripts/ci/check-bind-mounts.sh
#
# The rendering must be interpolated. A source such as
# ${FILONE_CONTROL_DIR}/openbao starts with neither prefix below until its
# variable is resolved, so a source still holding a variable fails here rather
# than pass unchecked. scripts/ci/render-compose.sh renders each machine with
# its own env files.
#
# Data lives under /mnt (the control, data and Piri volumes) and /var/lib/fil-one.
# Each bind from there needs create_host_path: false, so that when the volume
# did not mount, Docker refuses to start the container, at boot included,
# instead of creating an empty directory on the root disk and running on it.
set -euo pipefail

bad="$(jq -r '
  .services | to_entries[] | .key as $service
  | .value.volumes // [] | .[]
  | select(.type == "bind")
  | if (.source | contains("$")) then
      "\($service): \(.source) holds a variable; check a rendering made with the env files"
    elif (.source | startswith("/mnt/") or startswith("/var/lib/fil-one/"))
      and .bind.create_host_path != false then
      "\($service): \(.source) needs the long syntax with bind: create_host_path: false"
    else empty end
')"

[ -z "$bad" ] && exit 0
while read -r line; do
  echo "  $line" >&2
done <<<"$bad"
exit 1
