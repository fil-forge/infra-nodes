#!/usr/bin/env bash
# Render every compose project of every node as the node's machines run it,
# with `docker compose config`, which resolves every interpolation and so
# catches a variable a compose file expects and no env file supplies.
#
# Usage:
#   scripts/ci/render-compose.sh                   render, print a header each
#   scripts/ci/render-compose.sh <command> [arg...]
#                                                  pipe each rendering, as
#                                                  JSON, into the command
#
# `make check-compose` runs the first form. `make check-bind-mounts` and
# `make check-postgres-socket` run the second, each with the script of its name
# in scripts/ci as the command.
#
# A node is a directory with a node.env, at nodes/<stage> or one level deeper.
# A node with a machines/ directory is rendered once per machine, with the env
# files scripts/host/lib.sh gives that machine: node.env, its machine.env,
# versions.env and its platform-versions.env. Its platform is rendered with
# every profile, and once more with without-postgres.yml and the alloy and
# caddy profiles when the node has that file, as a machine without Postgres
# runs it.
# A node without machines/ is one machine, rendered as machine a.
# A node's apps/import-replicas.yml, which deploy-import.sh adds when
# IMPORT_SERVICE_REPLICAS is set, is rendered merged over its compose.yml too.
# A node's compat project, the IST-1 compatibility server, is rendered when it
# has one.
#
# Every node's platform must also be refused without FILONE_MACHINE, since
# Alloy's config reads it with sys.env, which gives "" for an unset variable,
# and Alloy then drops the filone_machine label without a word. The first form
# checks that.
#
# The secrets come from a file of placeholder values, since no secret is
# needed to resolve a definition.
set -euo pipefail

secrets="$(mktemp "${TMPDIR:-/tmp}/filone-render-compose.XXXXXX")"
trap 'rm -f "$secrets"' EXIT
printf '%s\n' \
  SEAL_TOKEN=x \
  POSTGRES_ADMIN_PASSWORD=x \
  PIRI_POSTGRES_PASSWORD=x \
  INGOT_POSTGRES_PASSWORD=x \
  REPLICATION_POSTGRES_PASSWORD=x \
  CHAIN_RPC_TOKEN=x \
  GRAFANA_PUSH_TOKEN=x >"$secrets"

consumer=("$@")
status=0

# render <label> <docker compose argument...>
render() {
  local label="$1"
  shift
  echo "==> $label"
  if [ "${#consumer[@]}" -eq 0 ]; then
    docker compose "$@" config >/dev/null || status=1
  else
    docker compose "$@" config --format json | "${consumer[@]}" || status=1
  fi
}

# render_node <node dir> <machine letter>
render_node() {
  local node="$1" machine="$2" label="${1%/}" envs project args
  envs=(--env-file "${node}node.env")
  if [ -d "${node}machines" ]; then
    label+=" machine $machine"
    envs+=(--env-file "${node}machines/$machine/machine.env")
  fi

  local projects=(platform apps)
  [ ! -f "${node}compat/compose.yml" ] || projects+=(compat)
  for project in "${projects[@]}"; do
    args=(--project-directory "${node}$project" -f "${node}$project/compose.yml"
      "${envs[@]}" --env-file "${node}$project/versions.env")
    if [ "$project" = platform ] && [ -d "${node}machines" ] &&
      [ -f "${node}machines/$machine/platform-versions.env" ]; then
      args+=(--env-file "${node}machines/$machine/platform-versions.env")
    fi
    args+=(--env-file "$secrets")

    if [ "$project" = platform ]; then
      FILONE_MACHINE="$machine" render "$label platform" "${args[@]}" --profile '*'
      if [ -f "${node}platform/without-postgres.yml" ]; then
        FILONE_MACHINE="$machine" render "$label platform without Postgres" \
          "${args[@]}" -f "${node}platform/without-postgres.yml" --profile alloy --profile caddy
      fi
    elif [ "$project" = compat ]; then
      FILONE_MACHINE="$machine" render "$label compat" "${args[@]}"
    else
      FILONE_MACHINE="$machine" render "$label apps" "${args[@]}"
      if [ -f "${node}apps/import-replicas.yml" ]; then
        FILONE_MACHINE="$machine" IMPORT_SERVICE_REPLICAS=2 render "$label apps with import-replicas.yml" \
          "${args[@]}" -f "${node}apps/import-replicas.yml"
      fi
    fi
  done

  if [ "${#consumer[@]}" -eq 0 ]; then
    echo "==> $label platform without FILONE_MACHINE"
    if env -u FILONE_MACHINE docker compose --project-directory "${node}platform" \
      -f "${node}platform/compose.yml" "${envs[@]}" \
      --env-file "${node}platform/versions.env" --env-file "$secrets" \
      config >/dev/null 2>&1; then
      echo "compose accepted ${node}platform without FILONE_MACHINE" >&2
      status=1
    fi
  fi
}

shopt -s nullglob
for env in nodes/*/node.env nodes/*/*/node.env; do
  node="${env%node.env}"
  if [ -d "${node}machines" ]; then
    machines=("${node}"machines/*/machine.env)
    if [ "${#machines[@]}" -eq 0 ]; then
      echo "${node}machines has no machine with a machine.env" >&2
      status=1
    fi
    for machine_env in "${machines[@]}"; do
      machine="${machine_env%/machine.env}"
      render_node "$node" "${machine##*/}"
    done
  else
    render_node "$node" a
  fi
done

exit "$status"
