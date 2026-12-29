#!/usr/bin/env bash
# Tests for the pinned image report, scripts/host/lib/pinned-images.sh, run
# from any machine:
#
#   scripts/host/tests/pinned-images.test.sh
#
# Covers containers on their pins, a drifted container, an import replica
# whose image has no registry digest, pins with a trailing comment, and
# containers with no pin (a tag pin,
# an unset variable, a project with no unit directory), all in one report; a
# pin merged and not yet deployed, which is no mismatch; a machine's platform
# override; a recorded revision the checkout does not have; a Docker daemon
# that fails or stops answering, which removes the report and does not fail;
# and a machine with no containers.
#
# lib.sh is sourced into this shell, and each case runs stamp_pinned_images in
# a subshell against a directory of its own, with a git checkout whose commits
# are the pins as deployed and as merged. A stub docker comes first on PATH
# and answers ps, container inspect, image inspect and compose config from
# files in the case's directory. Nothing outside the temporary directory
# changes, and nothing needs root.
#
# Plain bash 4.4 or later, plus git, jq and python3, which the report needs
# itself.

# SC2034: the variables the cases assign are lib.sh's, read by the function
# each case calls.
# shellcheck disable=SC2034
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/pinned-images-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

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

BIN="$WORK/bin"
mkdir -p "$BIN"
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
# A Docker daemon that fails, or has stopped answering.
[ ! -e "$STUB_STATE/docker-fails" ] || exit 1
[ ! -e "$STUB_STATE/docker-hangs" ] || exec sleep 30
case "$1 $2" in
  "ps "*) cat "$STUB_STATE/ids" 2>/dev/null || true ;;
  "container inspect") cat "$STUB_STATE/containers.json" ;;
  "image inspect") cat "$STUB_STATE/images.json" ;;
  "compose "*)
    while [ "$#" -gt 0 ] && [ "$1" != -p ]; do shift; done
    cat "$STUB_STATE/definition-${2#filone-}.json" ;;
  *) exit 2 ;;
esac
STUB
chmod +x "$BIN"/*
export PATH="$BIN:$PATH"

# shellcheck source=../lib.sh
. "$SCRIPTS/lib.sh"

# --- Fixtures ----------------------------------------------------------------

digest() { printf 'sha256:%064d' "$1"; }
D1="$(digest 1)"
D2="$(digest 2)"
D3="$(digest 3)"
D4="$(digest 4)"
D5="$(digest 5)"
D6="$(digest 6)"
D9="$(digest 9)"

case_count=0
# A node test/zone-1 whose apps were deployed from a commit pinning Piri at
# D1, Ingot at D2 and the import service at D3, with a later commit, merged
# and not deployed, that pins Piri at D5. The platform pins Caddy at D4 and
# OpenBao by tag, and has no recorded revision.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE
  FILONE_NODE=test/zone-1
  FILONE_CHECKOUT="$STUB_STATE/checkout"
  FILONE_NODE_DIR="$FILONE_CHECKOUT/nodes/$FILONE_NODE"
  FILONE_MACHINE=""
  FILONE_MACHINE_DIR=""
  FILONE_METRICS_DIR="$STUB_STATE/state/metrics"
  FILONE_REVISIONS_DIR="$STUB_STATE/state/revisions"
  FILONE_PINNED_IMAGES_DOCKER_WAIT=20
  PROM="$FILONE_METRICS_DIR/pinned_images.prom"
  mkdir -p "$FILONE_NODE_DIR/apps" "$FILONE_NODE_DIR/platform" "$FILONE_METRICS_DIR" \
    "$FILONE_REVISIONS_DIR"
  : >"$STUB_STATE/calls"
  : >"$STUB_STATE/containers"
  : >"$STUB_STATE/images"
  : >"$FILONE_NODE_DIR/apps/compose.yml"
  : >"$FILONE_NODE_DIR/platform/compose.yml"
  echo "STAGE=test" >"$FILONE_NODE_DIR/node.env"
  printf '# Pinned images.\n\nPIRI_IMAGE=ghcr.io/fil-forge/piri:main@%s\n\nINGOT_IMAGE=ghcr.io/fil-forge/ingot:main@%s\n\nIMPORT_SERVICE_IMAGE=ghcr.io/fil-one/import:v1@%s # from the release notes' \
    "$D1" "$D2" "$D3" >"$FILONE_NODE_DIR/apps/versions.env"
  printf 'OPENBAO_IMAGE=openbao/openbao:2.7.3\nCADDY_IMAGE="caddy:2.11@%s" # by hand\n' "$D4" \
    >"$FILONE_NODE_DIR/platform/versions.env"
  cat >"$STUB_STATE/definition-apps.json" <<'JSON'
{"services": {
  "piri-0": {"image": "${PIRI_IMAGE}"},
  "ingot": {"image": "${INGOT_IMAGE:?pin INGOT_IMAGE in versions.env}"},
  "import-service": {"image": "$IMPORT_SERVICE_IMAGE"}
}}
JSON
  cat >"$STUB_STATE/definition-platform.json" <<'JSON'
{"services": {
  "openbao": {"image": "${OPENBAO_IMAGE}"},
  "caddy": {"image": "${CADDY_IMAGE}"},
  "alloy": {"image": "${ALLOY_IMAGE}"}
}}
JSON
  git -C "$FILONE_CHECKOUT" init -q
  commit "deployed"
  git -C "$FILONE_CHECKOUT" rev-parse HEAD >"$FILONE_REVISIONS_DIR/apps"
  sed -i "s/^PIRI_IMAGE=.*/PIRI_IMAGE=ghcr.io\/fil-forge\/piri:main@$D5/" "$FILONE_NODE_DIR/apps/versions.env"
  commit "merged, not deployed"
}

commit() {
  git -C "$FILONE_CHECKOUT" add -A
  git -C "$FILONE_CHECKOUT" -c user.name=test -c user.email=test@example.invalid \
    commit -q -m "$1"
}

# container <name> <project> <service> <image id>: a running container.
container() {
  printf '{"Name": "/%s", "Image": "%s", "Config": {"Labels": {"com.docker.compose.project": "%s", "com.docker.compose.service": "%s", "com.docker.compose.oneoff": "False"}}}\n' \
    "$1" "$4" "$2" "$3" >>"$STUB_STATE/containers"
}

# image <image id> [repo digest...]: an image and the digests Docker lists it
# under.
image() {
  local id="$1"
  shift
  jq -cn --arg id "$id" '{Id: $id, RepoDigests: $ARGS.positional}' --args "$@" >>"$STUB_STATE/images"
}

# What the stub answers, from the containers and images the case declared.
docker_answers() {
  jq -s . "$STUB_STATE/containers" >"$STUB_STATE/containers.json"
  jq -s . "$STUB_STATE/images" >"$STUB_STATE/images.json"
  jq -r '.[].Name' "$STUB_STATE/containers.json" | tr -d / >"$STUB_STATE/ids"
}

run_stamp() {
  docker_answers
  status=0
  (stamp_pinned_images) >"$STUB_STATE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
not_said() { ! grep -qF -- "$1" "$STUB_STATE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
samples() { [ "$(grep -vc '^#' "$PROM")" -eq "$1" ]; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$FILONE_METRICS_DIR" -name '.*' -type f)" ]; }
match() { # match <project> <service> <container> <value>
  has_line "compose_container_pin_match{project=\"$1\",service=\"$2\",container=\"$3\"} $4"
}

# One HELP and one TYPE line before the samples, each sample a 0 or a 1. A
# family declared twice would take every textfile metric on the node down.
well_formed() {
  [ -f "$PROM" ] || return 1
  awk '
    /^# HELP / { help[$3]++; next }
    /^# TYPE / { if ($4 != "gauge" || !help[$3]) bad = 1; type[$3]++; next }
    { name = $1; sub(/\{.*/, "", name); if (!type[name] || $2 !~ /^[01]$/) bad = 1 }
    END { for (n in help) if (help[n] != 1 || type[n] != 1) bad = 1; exit bad }' "$PROM"
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$STUB_STATE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

# --- Cases -------------------------------------------------------------------

before=$failures
setup "every unit's running containers"
container filone-piri-0 filone-apps piri-0 sha256:piri
image sha256:piri "ghcr.io/fil-forge/piri@$D1"
container filone-ingot filone-apps ingot sha256:ingot-old
image sha256:ingot-old "ghcr.io/fil-forge/ingot@$D9"
container filone-apps-import-service-1 filone-apps import-service sha256:import
container filone-apps-import-service-2 filone-apps import-service sha256:import-local
image sha256:import "ghcr.io/fil-one/import@$D3"
image sha256:import-local
container filone-platform-caddy-1 filone-platform caddy sha256:caddy
image sha256:caddy "caddy@$D4" "registry.example/caddy@$D6"
container filone-openbao filone-platform openbao sha256:openbao
image sha256:openbao "openbao/openbao@$D6"
container filone-platform-alloy-1 filone-platform alloy sha256:alloy
image sha256:alloy "grafana/alloy@$D6"
container filone-gone-thing-1 filone-gone thing sha256:alloy
container tenant-web-1 tenant web sha256:alloy
run_stamp
check "succeeds" succeeded
check "writes pinned_images.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses" well_formed
check "Piri matches the pin its unit was deployed from, not the one merged since" \
  match apps piri-0 filone-piri-0 1
check "Ingot, on another image, does not" match apps ingot filone-ingot 0
check "and the run names both digests" said "filone-ingot runs $D9; the apps unit pins $D2"
check "an import replica on its pin matches, the pin read up to its comment" \
  match apps import-service filone-apps-import-service-1 1
check "one whose image has no registry digest does not" \
  match apps import-service filone-apps-import-service-2 0
check "Caddy matches under the short name Docker lists it by, its quoted pin read up to the quote" \
  match platform caddy filone-platform-caddy-1 1
check "reports nothing for the rest" samples 5
check "says OpenBao is pinned by tag" said "filone-openbao: not compared; it is pinned by tag"
check "says Alloy's variable is unset" said "filone-platform-alloy-1: not compared; ALLOY_IMAGE is not set"
check "says a project with no unit directory has no pin" \
  said "filone-gone-thing-1: not compared; its project has no compose.yml"
check "leaves another tenant's container alone" not_said tenant-web-1
check "reads only compose containers, no one-off" \
  grep -qF "docker ps -q --no-trunc --filter label=com.docker.compose.project --filter label=com.docker.compose.oneoff=False" "$STUB_STATE/calls"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
setup "a machine's own platform pin"
mkdir -p "$FILONE_NODE_DIR/machines/b"
echo "FILONE_MACHINE=b" >"$FILONE_NODE_DIR/machines/b/machine.env"
printf 'CADDY_IMAGE=caddy:2.12@%s\n' "$D6" >"$FILONE_NODE_DIR/machines/b/platform-versions.env"
commit "machine b takes the new Caddy first"
git -C "$FILONE_CHECKOUT" rev-parse HEAD >"$FILONE_REVISIONS_DIR/platform"
FILONE_MACHINE=b
FILONE_MACHINE_DIR="$FILONE_NODE_DIR/machines/b"
container filone-platform-caddy-1 filone-platform caddy sha256:caddy
image sha256:caddy "caddy@$D6"
run_stamp
check "succeeds" succeeded
check "Caddy matches the machine's pin" match platform caddy filone-platform-caddy-1 1
show_output_on_failure "$before"

before=$failures
setup "a recorded revision the checkout does not have"
echo 0123456789abcdef0123456789abcdef01234567 >"$FILONE_REVISIONS_DIR/apps"
container filone-piri-0 filone-apps piri-0 sha256:piri
image sha256:piri "ghcr.io/fil-forge/piri@$D1"
run_stamp
check "succeeds" succeeded
check "warns" said "which the checkout does not have"
check "compares with the checkout's pins instead" match apps piri-0 filone-piri-0 0
show_output_on_failure "$before"

before=$failures
setup "Docker failing"
container filone-piri-0 filone-apps piri-0 sha256:piri
echo stale >"$PROM"
: >"$STUB_STATE/docker-fails"
run_stamp
check "does not fail" succeeded
check "warns" said "WARNING: Docker did not list the running containers"
check "removes the last report" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
setup "a Docker daemon that has stopped answering"
container filone-piri-0 filone-apps piri-0 sha256:piri
echo stale >"$PROM"
: >"$STUB_STATE/docker-hangs"
FILONE_PINNED_IMAGES_DOCKER_WAIT=1
run_stamp
check "does not fail" succeeded
check "warns with the wait it allowed" said "1s allowed"
check "removes the last report" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
setup "no running containers"
run_stamp
check "succeeds" succeeded
check "writes the family with no samples" samples 0
check "the file parses" well_formed
check "asks nothing more of Docker" test "$(wc -l <"$STUB_STATE/calls")" -eq 1
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
