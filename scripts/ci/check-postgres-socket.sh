#!/usr/bin/env bash
# Fail on a compose project that opens Postgres's unix socket to anyone but
# root and Postgres itself.
#
# Usage:
#   docker compose ... config --format json | scripts/ci/check-postgres-socket.sh
#
# Whoever connects to the socket in /run/fil-one/postgres is admin without a
# password. So the platform's Postgres has to create it with
# unix_socket_permissions=0700, and no other service may bind it, its directory
# or a directory above that, as a bind, as a volume over a host directory, or by
# taking the mounts of Postgres or of a container named outside the project. The one exception is a bind of the whole host,
# which Alloy has beside Docker's own socket: that is root's reach already.
set -euo pipefail

bad="$(jq -r '
  "/run/fil-one/postgres" as $dir
  # Whether a host path is the directory, in it or above it. /var/run is a link
  # to /run on the hosts.
  | def exposes: sub("/+$"; "") | sub("^/var/run(?=/|$)"; "/run") as $path
      | ($path + "/" | startswith($dir + "/")) or ($dir | startswith($path + "/"));
  ((.volumes // {} | to_entries[] | select(.value.driver_opts.device // "" | . != "" and exposes)
    | "volume \(.key): is \(.value.driver_opts.device), which holds the Postgres socket"),
  (.name as $project
  | .services // {} | to_entries[] | .key as $service | .value
  | ($project == "filone-platform" and $service == "postgres") as $is_postgres
  | (.volumes // []) as $volumes
  | (.command // []) as $command
  | if $is_postgres then
      ([range(1; $command | length)
        | select($command[. - 1] == "-c" and ($command[.] | startswith("unix_socket_permissions=")))
        | $command[.]] | last) as $permissions
      | (if $permissions != "unix_socket_permissions=0700" then
          "\($service): needs -c unix_socket_permissions=0700, or every user it runs beside is admin"
        else empty end),
        (if any($volumes[]; .source == $dir and .target == "/var/run/postgresql") then empty
        else "\($service): needs a bind of \($dir) at /var/run/postgresql" end)
    else
      ($volumes[] | select(.type == "bind") | .source as $source
        | select($source != "/" and ($source | exposes))
        | "binds \($source)"),
      ((.volumes_from // [])[] | select(startswith("container:") or split(":")[0] == "postgres") | "takes the mounts of \(.)")
      | "\($service): \(.), which gives it the Postgres socket"
    end))
')"

[ -z "$bad" ] && exit 0
while read -r line; do
  echo "  $line" >&2
done <<<"$bad"
exit 1
