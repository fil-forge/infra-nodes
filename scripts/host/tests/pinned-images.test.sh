#!/usr/bin/env bash
# Tests for the pinned image report, scripts/host/lib/pinned-images.sh, run
# from any machine:
#
#   scripts/host/tests/pinned-images.test.sh
#
# Covers containers on their pins, a drifted container, an import replica
# whose image has no registry digest, pins with a trailing comment, containers
# with no pin (a tag pin, an unset variable) and containers out of scope, all
# in one report; a pin merged and not yet deployed, which is no mismatch; a
# node that runs nothing in scope; a machine's platform override, with the
# scope widened; a recorded revision the checkout does not have; a Docker
# daemon that fails or stops answering, which removes the report and does not
# fail; and a machine with no containers.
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
SCOPE="$FILONE_PINNED_IMAGES_SCOPE"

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
# D1, the import service at D3, its load balancer at D2 and its pgbouncer at
# D6, with a later commit, merged and not deployed, that pins the import
# service at D5. The compat unit pins its server at D4 and its pgbouncer by
# tag, leaves its router's variable unset, and has no recorded revision. The
# platform pins Caddy at D4.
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
  FILONE_PINNED_IMAGES_SCOPE="$SCOPE"
  PROM="$FILONE_METRICS_DIR/pinned_images.prom"
  mkdir -p "$FILONE_NODE_DIR/apps" "$FILONE_NODE_DIR/compat" "$FILONE_NODE_DIR/platform" \
    "$FILONE_METRICS_DIR" "$FILONE_REVISIONS_DIR"
  : >"$STUB_STATE/calls"
  : >"$STUB_STATE/containers"
  : >"$STUB_STATE/images"
  : >"$FILONE_NODE_DIR/apps/compose.yml"
  : >"$FILONE_NODE_DIR/compat/compose.yml"
  : >"$FILONE_NODE_DIR/platform/compose.yml"
  echo "STAGE=test" >"$FILONE_NODE_DIR/node.env"
  printf '# Pinned images.\n\nPIRI_IMAGE=ghcr.io/fil-forge/piri:main@%s\n\nIMPORT_SERVICE_IMAGE=ghcr.io/fil-one/import:v1@%s # from the release notes\nIMPORT_LB_IMAGE=haproxy:3.2@%s\nIMPORT_PGBOUNCER_IMAGE=edoburu/pgbouncer:v1.24@%s' \
    "$D1" "$D3" "$D2" "$D6" >"$FILONE_NODE_DIR/apps/versions.env"
  printf 'COMPAT_SERVER_IMAGE="ghcr.io/fil-one/compat:v1@%s" # by hand\nCOMPAT_PGBOUNCER_IMAGE=edoburu/pgbouncer:v1.24\n' \
    "$D4" >"$FILONE_NODE_DIR/compat/versions.env"
  printf 'CADDY_IMAGE=caddy:2.11@%s\n' "$D4" >"$FILONE_NODE_DIR/platform/versions.env"
  cat >"$STUB_STATE/definition-apps.json" <<'JSON'
{"services": {
  "piri-0": {"image": "${PIRI_IMAGE}"},
  "import-service": {"image": "$IMPORT_SERVICE_IMAGE"},
  "import-lb": {"image": "${IMPORT_LB_IMAGE:?pin IMPORT_LB_IMAGE in versions.env}"},
  "import-pgbouncer": {"image": "${IMPORT_PGBOUNCER_IMAGE}"}
}}
JSON
  cat >"$STUB_STATE/definition-compat.json" <<'JSON'
{"services": {
  "compat-server": {"image": "${COMPAT_SERVER_IMAGE}"},
  "compat-router-fetch": {"image": "${COMPAT_ROUTER_IMAGE}"},
  "compat-pgbouncer": {"image": "${COMPAT_PGBOUNCER_IMAGE}"}
}}
JSON
  cat >"$STUB_STATE/definition-platform.json" <<'JSON'
{"services": {"caddy": {"image": "${CADDY_IMAGE}"}}}
JSON
  git -C "$FILONE_CHECKOUT" init -q
  commit "deployed"
  git -C "$FILONE_CHECKOUT" rev-parse HEAD >"$FILONE_REVISIONS_DIR/apps"
  sed -i "s/^IMPORT_SERVICE_IMAGE=.*/IMPORT_SERVICE_IMAGE=ghcr.io\/fil-one\/import:v2@$D5/" \
    "$FILONE_NODE_DIR/apps/versions.env"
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
setup "the running containers in scope"
container filone-apps-import-service-1 filone-apps import-service sha256:import
container filone-apps-import-service-2 filone-apps import-service sha256:import-local
image sha256:import "ghcr.io/fil-one/import@$D3"
image sha256:import-local
container filone-apps-import-lb-1 filone-apps import-lb sha256:haproxy
image sha256:haproxy "haproxy@$D2" "registry.example/haproxy@$D9"
container filone-apps-import-pgbouncer-1 filone-apps import-pgbouncer sha256:pgbouncer-old
image sha256:pgbouncer-old "edoburu/pgbouncer@$D9"
container filone-compat-server-1 filone-compat compat-server sha256:compat
image sha256:compat "ghcr.io/fil-one/compat@$D4"
container filone-compat-router-fetch-1 filone-compat compat-router-fetch sha256:router
image sha256:router "ghcr.io/fil-one/router@$D6"
container filone-compat-pgbouncer-1 filone-compat compat-pgbouncer sha256:pgbouncer-new
image sha256:pgbouncer-new "edoburu/pgbouncer@$D6"
container filone-piri-0 filone-apps piri-0 sha256:piri-old
image sha256:piri-old "ghcr.io/fil-forge/piri@$D9"
container filone-platform-caddy-1 filone-platform caddy sha256:piri-old
container tenant-web-1 tenant web sha256:piri-old
run_stamp
check "succeeds" succeeded
check "writes pinned_images.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses" well_formed
check "an import replica matches the pin its unit was deployed from, read up to its comment" \
  match apps import-service filone-apps-import-service-1 1
check "one whose image has no registry digest does not" \
  match apps import-service filone-apps-import-service-2 0
check "the load balancer matches under the short name Docker lists it by" \
  match apps import-lb filone-apps-import-lb-1 1
check "the import pgbouncer, on another image, does not" \
  match apps import-pgbouncer filone-apps-import-pgbouncer-1 0
check "and the run names both digests" \
  said "filone-apps-import-pgbouncer-1 runs $D9; the apps unit pins $D6"
check "the compat server matches its quoted pin, read up to the quote" \
  match compat compat-server filone-compat-server-1 1
check "reports nothing for the rest" samples 5
check "says the compat pgbouncer is pinned by tag" \
  said "filone-compat-pgbouncer-1: not compared; it is pinned by tag"
check "says the router's variable is unset" \
  said "filone-compat-router-fetch-1: not compared; COMPAT_ROUTER_IMAGE is not set"
check "leaves Piri, the platform and another tenant out, on another image or not" \
  bash -c '! grep -qE "filone-piri-0|caddy|tenant-web-1" "$1" "$2"' _ "$STUB_STATE/output" "$PROM"
check "reads only compose containers, no one-off" \
  grep -qF "docker ps -q --no-trunc --filter label=com.docker.compose.project --filter label=com.docker.compose.oneoff=False" "$STUB_STATE/calls"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
setup "a node that runs nothing in scope"
container filone-piri-0 filone-apps piri-0 sha256:piri-old
image sha256:piri-old "ghcr.io/fil-forge/piri@$D9"
container filone-platform-caddy-1 filone-platform caddy sha256:caddy
run_stamp
check "succeeds" succeeded
check "writes the family with no samples" samples 0
check "and says nothing" test ! -s "$STUB_STATE/output"
show_output_on_failure "$before"

before=$failures
setup "a machine's own platform pin, with the scope widened to the platform"
FILONE_PINNED_IMAGES_SCOPE="$SCOPE platform"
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
container filone-apps-import-service-1 filone-apps import-service sha256:import
image sha256:import "ghcr.io/fil-one/import@$D3"
run_stamp
check "succeeds" succeeded
check "warns" said "which the checkout does not have"
check "compares with the checkout's pins instead" \
  match apps import-service filone-apps-import-service-1 0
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
