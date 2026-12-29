#!/usr/bin/env bash
# Whether the running containers of the compatibility server and the import
# service run the images their deploy units pin.
#
# Sourced by lib.sh, never on its own. The functions here use lib.sh's
# variables, which filone_init has set by the time reconcile.sh calls them.
#
# A deploy unit is a directory nodes/<node>/<unit> with a compose.yml, run as
# the compose project filone-<unit>, and its versions.env pins each image as
# <image>:<tag>@sha256:<digest>. Nothing on the node notices a container left
# on another image, as after a manual pull, a deploy that recreated some
# containers and failed, or a part of a deploy that only warns, such as the
# import service's. scripts/ci/smoke-test.sh compares Piri's and Ingot's
# digests from CI; this covers the containers FILONE_PINNED_IMAGES_SCOPE names,
# from the node.

# shellcheck shell=bash
# SC2154: filone_init sets FILONE_NODE, FILONE_CHECKOUT and the state paths.
# shellcheck disable=SC2154

# How long each Docker call waits, in seconds, so a Docker daemon that has
# stopped answering does not hold the pass up ahead of its checkout update. A
# test shortens it.
FILONE_PINNED_IMAGES_DOCKER_WAIT="${FILONE_PINNED_IMAGES_DOCKER_WAIT:-20}"

# The containers the report covers, each word a unit (every service of it) or
# <unit>/<service>: the compatibility server's project, and the import service
# of the apps project. A node that runs none of them reports no series. Widen
# the report by adding a word here.
FILONE_PINNED_IMAGES_SCOPE="compat apps/import-service apps/import-lb apps/import-pgbouncer"

# Report to Alloy's textfile collector, in pinned_images.prom:
#
#   compose_container_pin_match{project, service, container}
#       1 when the container's image carries the digest its unit pins for its
#       service, else 0. project is the unit (apps, compat), as
#       deploy_last_success_timestamp names it; container is the container's
#       name, so replicas and each Piri are told apart.
#
# The pins are the ones the unit was last deployed from: the files compose
# reads for it (node.env, the machine's machine.env, the unit's versions.env
# and, for the platform, the machine's platform-versions.env), as they were at
# the revision in state/revisions/<unit>. That is what scripts/ci/smoke-test.sh
# compares with as well, so a pin merged and not yet deployed is no mismatch.
# A unit with no recorded revision is compared with the checkout's files.
#
# The running digest is read off the container, as publish_node_status reads
# it: the container's image, then that image's repository digests. Only the
# digest is compared, since Docker lists an image from Docker Hub under a short
# name (haproxy@sha256:...).
#
# Only running containers in FILONE_PINNED_IMAGES_SCOPE are read, and no
# one-off containers. A container whose unit pins no digest for it has no
# series and a line in the output saying why: a project with no unit
# directory, a service whose image variable is unset, or a pin that is only a
# tag, as staging's OpenBao is.
#
# reconcile.sh calls it on every pass, under the deploy lock and before the
# checkout update, so it never reads a deploy halfway through. It only reads,
# and it never fails or holds up the pass: each Docker call gets
# FILONE_PINNED_IMAGES_DOCKER_WAIT, and every failure is a warning that
# removes pinned_images.prom, so the series stop rather than keep a value that
# no longer moves.
stamp_pinned_images() {
  local work
  if ! work="$(mktemp -d "${TMPDIR:-/tmp}/pinned-images.XXXXXX")"; then
    pinned_images_unreported "could not create a temporary directory"
    return 0
  fi
  pinned_images_write "$work" || true
  rm -rf "$work"
}

# The body of stamp_pinned_images, in <work>. Warns and returns 1 on any
# failure. Every command's status is checked here by hand: called on the left
# of ||, a function runs with set -e off.
pinned_images_write() { # pinned_images_write <work>
  local work="$1" deadline="$FILONE_PINNED_IMAGES_DOCKER_WAIT" ids image_ids units unit dir tmp
  local status=0 args=()

  ids="$(timeout -s KILL "$deadline" docker ps -q --no-trunc \
    --filter label=com.docker.compose.project \
    --filter label=com.docker.compose.oneoff=False)" || status=$?
  if [ "$status" -ne 0 ]; then
    pinned_images_unreported "Docker did not list the running containers (status $status; ${deadline}s allowed)"
    return 1
  fi

  echo '[]' >"$work/containers.json"
  echo '[]' >"$work/images.json"
  units=""
  if [ -n "$ids" ]; then
    # shellcheck disable=SC2086 # one id per word
    if ! timeout -s KILL "$deadline" docker container inspect $ids >"$work/all.json"; then
      pinned_images_unreported "Docker did not describe the running containers (${deadline}s allowed)"
      return 1
    fi
    # Only the containers in scope, from here on.
    if ! jq --arg scope "$FILONE_PINNED_IMAGES_SCOPE" '
        ($scope | split(" ") | map(select(. != ""))) as $scope
        | map(select(
            (.Config.Labels["com.docker.compose.project"] // "") as $project
            | (.Config.Labels["com.docker.compose.service"] // "") as $service
            | ($project | startswith("filone-"))
              and (($project | ltrimstr("filone-")) as $unit
                | $scope | any(. == $unit or . == "\($unit)/\($service)"))))' \
      "$work/all.json" >"$work/containers.json" ||
      ! image_ids="$(jq -r '[.[].Image] | unique | .[]' "$work/containers.json")" ||
      ! units="$(jq -r '[.[].Config.Labels["com.docker.compose.project"] // empty
          | select(startswith("filone-")) | ltrimstr("filone-")] | unique | .[]' \
        "$work/containers.json")"; then
      pinned_images_unreported "could not read Docker's description of the running containers"
      return 1
    fi
    # shellcheck disable=SC2086 # one id per word
    if [ -n "$image_ids" ] &&
      ! timeout -s KILL "$deadline" docker image inspect $image_ids >"$work/images.json"; then
      pinned_images_unreported "Docker did not describe the running containers' images (${deadline}s allowed)"
      return 1
    fi
  fi

  # Each unit's services as compose.yml defines them, uninterpolated, which
  # resolves YAML anchors such as Piri's and needs no env file. Every service
  # is listed whatever its profiles, which is fine: only the services of
  # running containers are looked up.
  for unit in $units; do
    [[ "$unit" =~ ^[a-z0-9][a-z0-9_-]*$ ]] || continue
    dir="$FILONE_NODE_DIR/$unit"
    [ -f "$dir/compose.yml" ] || continue
    if ! timeout -s KILL "$deadline" docker compose --project-directory "$dir" -p "filone-$unit" \
      -f "$dir/compose.yml" config --no-interpolate --format json >"$work/$unit.json"; then
      pinned_images_unreported "could not read nodes/$FILONE_NODE/$unit/compose.yml"
      return 1
    fi
    pinned_images_pins "$unit" >"$work/$unit.env"
    args+=("$unit" "$work/$unit.json" "$work/$unit.env")
  done

  # Written aside and moved, as deploy.prom is, so a scrape never reads half a
  # file. The family is declared here and in no other file.
  if ! tmp="$(mktemp "$FILONE_METRICS_DIR/.pinned-images.XXXXXX")"; then
    pinned_images_unreported "could not create a file in $FILONE_METRICS_DIR"
    return 1
  fi
  if ! python3 -c '
import json, re, sys

containers = json.load(open(sys.argv[1]))
digests = {image["Id"]: image.get("RepoDigests") or [] for image in json.load(open(sys.argv[2]))}

# Per unit: its services, and the last assignment of each variable across its
# env files, read as compose reads them.
units = {}
rest = sys.argv[3:]
for unit, definition, envs in zip(rest[0::3], rest[1::3], rest[2::3]):
    pins = {}
    for line in open(envs):
        match = re.match(r"\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$", line)
        if not match:
            continue
        # As compose reads a value: a quoted one up to its closing quote, an
        # unquoted one up to a " #" that starts a comment.
        value = match.group(2).strip()
        if value[:1] in ("\"", "\x27") and value.find(value[0], 1) > 0:
            value = value[1:value.find(value[0], 1)]
        else:
            value = re.split(r"\s+#", value, 1)[0].strip()
        pins[match.group(1)] = value
    units[unit] = (json.load(open(definition)).get("services") or {}, pins)

def pin(unit, service):
    """The pinned digest, or None and why there is none."""
    if unit not in units:
        return None, "its project has no compose.yml in the node directory"
    services, pins = units[unit]
    image = (services.get(service) or {}).get("image") or ""
    if not image:
        return None, "compose.yml gives service %s no image" % service
    var = re.fullmatch(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?:[:?+-][^}]*)?\}|\$([A-Za-z_][A-Za-z0-9_]*)", image)
    if var:
        name = var.group(1) or var.group(2)
        image = pins.get(name, "")
        if not image:
            return None, "%s is not set in the files the %s unit was deployed from" % (name, unit)
    digest = re.search(r"@(sha256:[0-9a-f]{64})$", image)
    if not digest:
        return None, "it is pinned by tag, as %s" % image
    return digest.group(1), None

rows = []
for container in containers:
    labels = (container.get("Config") or {}).get("Labels") or {}
    project = labels.get("com.docker.compose.project", "")
    if not project.startswith("filone-"):
        continue
    unit = project[len("filone-"):]
    service = labels.get("com.docker.compose.service", "")
    name = container.get("Name", "").lstrip("/")
    want, why = pin(unit, service)
    if want is None:
        print("  %s: not compared; %s" % (name, why), file=sys.stderr)
        continue
    running = sorted({d.split("@", 1)[1] for d in digests.get(container.get("Image"), []) if "@" in d})
    match = want in running
    if not match:
        print("  %s runs %s; the %s unit pins %s" % (
            name, " ".join(running) or "an image with no registry digest", unit, want), file=sys.stderr)
    rows.append((unit, service, name, int(match)))

print("# HELP compose_container_pin_match Whether the container runs the image digest its deploy unit pins for its service.")
print("# TYPE compose_container_pin_match gauge")
for unit, service, name, match in sorted(rows):
    print("compose_container_pin_match{project=\"%s\",service=\"%s\",container=\"%s\"} %d" % (unit, service, name, match))
' "$work/containers.json" "$work/images.json" ${args[@]+"${args[@]}"} >"$tmp"; then
    rm -f "$tmp" || true
    pinned_images_unreported "could not compare the running images with their pins"
    return 1
  fi
  if ! chmod 0644 "$tmp" || ! mv "$tmp" "$FILONE_METRICS_DIR/pinned_images.prom"; then
    rm -f "$tmp" || true
    pinned_images_unreported "could not write $FILONE_METRICS_DIR/pinned_images.prom"
    return 1
  fi
}

# The env files compose reads for <unit>, in its order, as they were at the
# revision the unit was last deployed from, or in the checkout when none is
# recorded. A file missing at that revision is left out.
pinned_images_pins() { # pinned_images_pins <unit>
  local unit="$1" revision="" node="nodes/$FILONE_NODE" file files=()
  files=("$node/node.env")
  [ -z "$FILONE_MACHINE_DIR" ] || files+=("$node/machines/$FILONE_MACHINE/machine.env")
  files+=("$node/$unit/versions.env")
  if [ "$unit" = platform ] && [ -n "$FILONE_MACHINE_DIR" ]; then
    files+=("$node/machines/$FILONE_MACHINE/platform-versions.env")
  fi

  [ ! -f "$FILONE_REVISIONS_DIR/$unit" ] || revision="$(cat "$FILONE_REVISIONS_DIR/$unit" 2>/dev/null || true)"
  if [ -n "$revision" ] && ! git -C "$FILONE_CHECKOUT" cat-file -e "$revision^{commit}" 2>/dev/null; then
    echo "WARNING: $unit was last deployed from $revision, which the checkout does not have; comparing its containers with the checkout's pins" >&2
    revision=""
  fi
  for file in "${files[@]}"; do
    if [ -n "$revision" ]; then
      git -C "$FILONE_CHECKOUT" show "$revision:$file" 2>/dev/null || true
    elif [ -f "$FILONE_CHECKOUT/$file" ]; then
      cat "$FILONE_CHECKOUT/$file"
    fi
    # A file without a final newline must not run into the next.
    echo
  done
}

# Warn that this pass reports no pins, and remove the last report.
pinned_images_unreported() {
  echo "WARNING: $1; the running images go unchecked against their pins this pass" >&2
  rm -f "$FILONE_METRICS_DIR/pinned_images.prom" ||
    echo "WARNING: could not remove $FILONE_METRICS_DIR/pinned_images.prom, which keeps its last values" >&2
}
