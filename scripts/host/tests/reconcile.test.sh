#!/usr/bin/env bash
# Tests for scripts/host/reconcile.sh, run from any machine:
#
#   scripts/host/tests/reconcile.test.sh
#
# Covers what a pass deploys: the platform and the apps, the Bucket
# Intelligence and import service retries, the import service's firewall, an
# unhealthy import replica restarted alone, and that a failed apps deploy or an
# unreachable OpenBao fails the pass. Also the Postgres WAL report every pass
# writes, which no failure of its own fails the pass with, and which a failed
# fetch, token renewal or deploy does not skip. And a node with machines: a
# machine without Postgres deploys no apps, and a commit to one machine's own
# files deploys that machine's platform alone.
#
# reconcile.sh and lib.sh run as root against /etc/fil-one, /run/fil-one and
# /mnt/fil-one. Each case copies them into a temporary directory with those
# paths, and /etc/systemd, moved under the case's own root, and runs the copy.
# Stub docker, id, stat, install, mktemp, mv, flock and systemctl commands come
# first on PATH; the docker stub answers `bao` and `psql` calls from files and
# appends every call to a log. The checkout is a real git clone of a local origin, and its deploy
# scripts are stubs that record that they ran. Nothing outside the temporary
# directory changes, even on a host with FilOne installed.
#
# Plain bash 4.4 or later, plus git and jq, which reconcile.sh needs itself.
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
REAL_MKTEMP="$(command -v mktemp)"
REAL_MV="$(command -v mv)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/reconcile-test.XXXXXX")"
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

  # OpenBao's KV store is a directory per path under $STUB_STATE/bao, with a
  # file per field. A file bao-down makes every bao call fail, the way a sealed
  # or unreachable OpenBao does.
  cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
[ "$1" != stop ] || [ ! -e "$STUB_STATE/docker-stop-fails" ] || exit 1
# A file docker-no-container makes Docker say no container exists, and
# docker-not-answering makes it fail as a daemon it cannot reach does. The
# import service's container exists only with a file import-container, and its
# load balancer's only with a file import-lb-container.
if [ "$1" = inspect ]; then
  [ ! -e "$STUB_STATE/docker-no-container" ] || { echo "Error: No such container: ${*: -1}" >&2; exit 1; }
  [ ! -e "$STUB_STATE/docker-not-answering" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
  if [ "${*: -1}" = filone-import-service ] && [ ! -e "$STUB_STATE/import-container" ]; then
    echo "Error: No such container: filone-import-service" >&2
    exit 1
  fi
  if [ "${*: -1}" = filone-import-lb ] && [ ! -e "$STUB_STATE/import-lb-container" ]; then
    echo "Error: No such container: filone-import-lb" >&2
    exit 1
  fi
fi
# The import service's containers, listed by compose label, are the ids in a
# file import-replicas, and those also in a file unhealthy report unhealthy.
# A file docker-restart-fails makes `docker restart` fail.
if [ "$1" = ps ] && [[ " $* " == *" label=com.docker.compose.service=import-service "* ]]; then
  cat "$STUB_STATE/import-replicas" 2>/dev/null || true
  exit 0
fi
if [ "$1" = inspect ] && [[ " $* " == *"{{.State.Health.Status}}"* ]]; then
  if grep -qx -- "${*: -1}" "$STUB_STATE/unhealthy" 2>/dev/null; then
    echo "running unhealthy"
  else
    echo "running healthy"
  fi
  exit 0
fi
[ "$1" != restart ] || [ ! -e "$STUB_STATE/docker-restart-fails" ] || exit 1
# Every container that exists is running, OpenBao's included, so a pass renews
# its tokens. The projects define no service and `docker ps` lists nothing, so
# no service counts as stopped.
if [ "$1" = inspect ] && [[ " $* " == *" -f {{.State.Running}} "* ]]; then
  echo true
  exit 0
fi
if [ "$1" = compose ] && [[ " $* " == *" config "*"--format json"* ]]; then
  echo '{"services": {}}'
  exit 0
fi
# The platform's Postgres is pg-container while a file postgres-running exists,
# and listing it fails while docker-ps-fails does. psql in it prints
# psql-answer, or fails with psql-error's text and the status in psql-status,
# 2 by default, when psql-error exists. docker-ps-hangs and docker-exec-hangs
# make the listing and the exec hang, as a Docker daemon that has stopped
# answering does; exec, so that the deadline's kill reaches the sleep itself.
if [ "$1" = ps ] && [[ " $* " == *" label=com.docker.compose.service=postgres "* ]]; then
  [ ! -e "$STUB_STATE/docker-ps-fails" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
  [ ! -e "$STUB_STATE/docker-ps-hangs" ] || exec sleep 30
  [ ! -e "$STUB_STATE/postgres-running" ] || echo pg-container
  exit 0
fi
if [ "$1" = exec ] && [[ " $* " == *" pg-container "* ]]; then
  [ ! -e "$STUB_STATE/docker-exec-hangs" ] || exec sleep 30
  if [ -e "$STUB_STATE/psql-error" ]; then
    cat "$STUB_STATE/psql-error" >&2
    exit "$(cat "$STUB_STATE/psql-status" 2>/dev/null || echo 2)"
  fi
  cat "$STUB_STATE/psql-answer"
  exit 0
fi
[ "$1" = exec ] || exit 0
while [ "$#" -gt 0 ] && [ "$1" != bao ]; do shift; done
shift
[ -e "$STUB_STATE/bao-down" ] && exit 2
case "$1 $2" in
  "token renew") exit 0 ;;
  "kv get")
    field="" path=""
    for arg in "${@:3}"; do
      case "$arg" in
        -field=*) field="${arg#-field=}" ;;
        -*) ;;
        *) path="$arg" ;;
      esac
    done
    [ -d "$STUB_STATE/bao/$path" ] || exit 2
    [ -n "$field" ] || exit 0
    [ -f "$STUB_STATE/bao/$path/$field" ] || exit 1
    cat "$STUB_STATE/bao/$path/$field" ;;
  *) exit 0 ;;
esac
STUB

  printf '#!/usr/bin/env bash\necho 0\n' >"$bin/id"
  printf '#!/usr/bin/env bash\nexit 0\n' >"$bin/flock"

  # is_mounted compares a directory's device with the root's.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB

  # Nothing is enabled, so no snapshot is ever requested.
  cat >"$bin/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
exit 1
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

  # The real mktemp, which fails for the Postgres report while a file
  # mktemp-fails exists, as it does on a full or read-only metrics directory.
  cat >"$bin/mktemp" <<STUB
#!/usr/bin/env bash
case "\$*" in
  *.postgres.*) [ ! -e "\$STUB_STATE/mktemp-fails" ] || { echo "mktemp: No space left on device" >&2; exit 1; } ;;
esac
exec "$REAL_MKTEMP" "\$@"
STUB

  # The real mv, which fails to put the Postgres report in place while a file
  # mv-fails exists.
  cat >"$bin/mv" <<STUB
#!/usr/bin/env bash
case "\${*: -1}" in
  */postgres.prom) [ ! -e "\$STUB_STATE/mv-fails" ] || { echo "mv: Input/output error" >&2; exit 1; } ;;
esac
exec "$REAL_MV" "\$@"
STUB

  chmod +x "$bin"/*
}

# Every case runs the same stubs, so the file writes them once. On macOS a
# newly written executable takes about 30 ms longer to start the first time.
BIN="$WORK/bin"
mkdir -p "$BIN"
write_stubs "$BIN"

# A deploy script in the checkout that records it ran and succeeds, unless a
# file fail-<name> is in the stub state. The apps deploy fails, as the real
# one does, when OpenBao holds no hilt proof.
write_deploy_stub() {
  local name="$1"
  {
    echo '#!/usr/bin/env bash'
    if [ "$name" = import-firewall.sh ]; then
      # `loaded` answers whether the table is in force, from a file.
      # shellcheck disable=SC2016 # expanded by the stub, not here
      echo 'if [ "${1:-}" = loaded ]; then echo "import-firewall.sh loaded" >>"$STUB_STATE/deploys"; [ -e "$STUB_STATE/firewall-loaded" ]; exit; fi'
    fi
    # shellcheck disable=SC2016 # expanded by the stub, not here
    printf 'echo %s >>"$STUB_STATE/deploys"\n' "$name"
    # shellcheck disable=SC2016 # expanded by the stub, not here
    printf '[ ! -e "$STUB_STATE/fail-%s" ] || exit 1\n' "$name"
    if [ "$name" = deploy-apps.sh ]; then
      # shellcheck disable=SC2016 # expanded by the stub, not here
      echo '[ -f "$STUB_STATE/bao/ingot/hilt_proof" ] ||
  { echo "ERROR: OpenBao has no hilt-to-ingot delegation" >&2; exit 1; }'
    fi
  } >"$ORIGIN_WORK/scripts/host/$name"
  chmod +x "$ORIGIN_WORK/scripts/host/$name"
}

# --- Cases -------------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  STUB_STATE="$CASE/state"
  SRC="$CASE/src"
  COPY="$CASE/copy"
  ORIGIN="$CASE/origin.git"
  ORIGIN_WORK="$CASE/origin-work"
  CHECKOUT="$ROOT/opt/fil-one"
  mkdir -p "$ROOT/etc/fil-one" "$ROOT/etc/systemd/system" "$ROOT/run/fil-one" \
    "$ROOT/mnt/fil-one/control" "$ROOT/mnt/fil-one/data" "$STUB_STATE" "$SRC"
  : >"$STUB_STATE/calls"
  : >"$STUB_STATE/deploys"

  # The node's repository: the node's configuration, both projects and stub
  # deploy scripts, committed to an origin the checkout tracks.
  mkdir -p "$ORIGIN_WORK/nodes/$NODE/apps" "$ORIGIN_WORK/nodes/$NODE/platform" \
    "$ORIGIN_WORK/scripts/host" "$ORIGIN_WORK/systemd"
  cat >"$ORIGIN_WORK/nodes/$NODE/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_TAKES_BACKUPS=false
IMPORT_SERVICE_REPLICAS=${CASE_REPLICAS:-}
ENV
  echo "services: {}" >"$ORIGIN_WORK/nodes/$NODE/apps/compose.yml"
  echo "services: {}" >"$ORIGIN_WORK/nodes/$NODE/platform/compose.yml"
  write_deploy_stub deploy-platform.sh
  write_deploy_stub deploy-apps.sh
  write_deploy_stub deploy-rag.sh
  write_deploy_stub deploy-import.sh
  write_deploy_stub import-firewall.sh
  touch "$ORIGIN_WORK/systemd/.keep"
  git -C "$ORIGIN_WORK" init --quiet -b main
  git -C "$ORIGIN_WORK" add -A
  # No signing: a developer whose git signs every commit has no key for this
  # identity.
  git -C "$ORIGIN_WORK" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false \
    commit --quiet -m "node"
  git clone --quiet --bare "$ORIGIN_WORK" "$ORIGIN"
  git clone --quiet "$ORIGIN" "$CHECKOUT"

  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
CONF
  echo host-token >"$ROOT/etc/fil-one/bao-token"

  # A provisioned node: Ingot has its identity and its region-key token.
  bao_put ingot identity_pem pem
  bao_put ingot regionkey_token token

  # The code under test, with its absolute paths moved under the case root.
  cp -R "$SCRIPTS/reconcile.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/reconcile.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/etc/systemd#$ROOT/etc/systemd#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/fil-one#$ROOT/mnt/fil-one#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

bao_put() { # bao_put <path> <field> <value>
  mkdir -p "$STUB_STATE/bao/$1"
  printf '%s' "$3" >"$STUB_STATE/bao/$1/$2"
}

run_reconcile() {
  status=0
  # A fresh copy each pass: reconcile.sh removes the one it ran from on exit.
  rm -rf "$COPY"
  cp -R "$SRC" "$COPY"
  : >"$STUB_STATE/deploys"
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" FILONE_RECONCILE_COPY="$COPY" \
    bash "$COPY/reconcile.sh" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
not_said() { ! said "$1"; }
deployed() { grep -qx "$1" "$STUB_STATE/deploys"; }
not_deployed() { ! deployed "$1"; }
no_deploys() { [ ! -s "$STUB_STATE/deploys" ]; }
only_deployed() { [ "$(cat "$STUB_STATE/deploys")" = "$1" ]; }
stamped() { [ -f "$ROOT/mnt/fil-one/control/state/deploys/$1" ]; }
stopped() { grep -qx "docker stop $1" "$STUB_STATE/calls"; }
restarted() { grep -qx "docker restart $1" "$STUB_STATE/calls"; }
restarted_none() { ! grep -q '^docker restart' "$STUB_STATE/calls"; }
not_stopped() { ! grep -q '^docker stop' "$STUB_STATE/calls"; }

show_output_on_failure() {
  local before="$1"
  [ "$failures" -eq "$before" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

new_case "onboarded"
bao_put ingot hilt_proof proof
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the platform" deployed deploy-platform.sh
check "deploys the apps" deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "not onboarded"
# No hilt proof, so the apps deploy refuses. The pass has to fail rather than
# go green with the apps down.
before=$failures
run_reconcile
check "exits non-zero" failed
check "attempts the apps deploy" deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "OpenBao sealed or unreachable"
touch "$STUB_STATE/bao-down"
before=$failures
run_reconcile
check "exits non-zero" failed
check "deploys nothing" not_deployed deploy-platform.sh
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# A node whose platform and apps are deployed at HEAD since boot, so a pass has
# nothing to deploy unless a retry marker asks for one.
deployed_at_head() {
  local state="$ROOT/mnt/fil-one/control/state"
  bao_put ingot hilt_proof proof
  mkdir -p "$state/revisions"
  git -C "$CHECKOUT" rev-parse HEAD >"$state/revisions/platform"
  git -C "$CHECKOUT" rev-parse HEAD >"$state/revisions/apps"
  touch "$ROOT/run/fil-one/apps-deployed"
}

new_case "deployed, nothing to retry"
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "deployed, an import service deploy to retry"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retries the import service" deployed deploy-import.sh
check "and nothing else" only_deployed deploy-import.sh
check "says so" said "the import service has a deploy to retry"
show_output_on_failure "$before"

current="deployed, the import service retry fails"
touch "$STUB_STATE/fail-deploy-import.sh"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retried it" deployed deploy-import.sh
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, the import service deployed before"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256"
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed, the import service deployed before, its firewall fails with the table loaded"
touch "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/firewall-loaded"
before=$failures
run_reconcile
check "exits zero" succeeded
check "tried the firewall" deployed import-firewall.sh
check "warns" said "WARNING: the import service's firewall"
check "says the loaded table stays" said "the loaded table stays in force as it is"
check "leaves the service running" not_stopped
check "asks for no retry" test ! -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, the import service deployed before, its firewall fails with no table"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "asks whether the table is loaded" deployed "import-firewall.sh loaded"
check "warns" said "stopping the import service so its port is not open to every address"
check "stops the service" stopped filone-import-service
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

current="deployed, the import service's firewall fails with no table, the next pass"
rm -f "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "runs the service's deploy, which loads the table and starts it" deployed deploy-import.sh
check "stops nothing" not_stopped
show_output_on_failure "$before"

# A deploy that rendered a changed file forgot the hash, then failed before it
# recreated the service, so the old container still runs with no hash.
new_case "deployed, an old import service container left without the recorded hash"
deployed_at_head
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed, an old import service container left without the recorded hash, its firewall fails with no table"
touch "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "stopping the import service so its port is not open to every address"
check "stops the service" stopped filone-import-service
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
show_output_on_failure "$before"

# With IMPORT_SERVICE_REPLICAS set, the load balancer publishes the port, and
# the replicas, which Compose names itself, publish nothing.
new_case "deployed with replicas, the import service's firewall fails with no table"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
touch "$STUB_STATE/import-lb-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "stops the load balancer" stopped filone-import-lb
check "says there is no single process to stop" said "filone-import-service does not exist"
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
show_output_on_failure "$before"

new_case "deployed with replicas, a load balancer left without the recorded hash"
deployed_at_head
touch "$STUB_STATE/import-lb-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed with replicas, a load balancer left without the recorded hash, its firewall fails with no table"
touch "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "stops the load balancer" stopped filone-import-lb
show_output_on_failure "$before"

new_case "deployed, no import service container, no recorded hash and Docker does not answer"
deployed_at_head
touch "$STUB_STATE/docker-not-answering"
before=$failures
run_reconcile
check "exits zero" succeeded
check "leaves the import service's firewall alone" not_deployed import-firewall.sh
show_output_on_failure "$before"

new_case "deployed, the import service's firewall fails with no table and it cannot be stopped"
deployed_at_head
touch "$STUB_STATE/import-container"
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-stop-fails"
before=$failures
run_reconcile
check "exits non-zero" failed
check "says why" said "could not stop filone-import-service"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# What a node set back to placeholders leaves: deploy-import.sh removed the
# container and kept the configuration hash.
new_case "deployed, the import service's firewall fails with no table and no container"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-no-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "says there is nothing to stop" said "filone-import-service does not exist"
check "stops nothing" not_stopped
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, the import service's firewall fails with no table and Docker does not answer"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-not-answering"
before=$failures
run_reconcile
check "exits non-zero" failed
check "says why" said "could not ask Docker whether filone-import-service exists"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# The marker is a link into a directory that does not exist, so it cannot be
# written.
new_case "deployed, the import service's firewall fails with no table and the retry cannot be written"
deployed_at_head
touch "$STUB_STATE/import-container"
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
ln -s "$CASE/nowhere/import-retry" "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "stops the service first" stopped filone-import-service
check "exits non-zero" failed
check "says why" said "could not write $ROOT/mnt/fil-one/control/state/import-retry"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# A replica whose healthcheck fails keeps running, and Docker's restart policy
# acts only on one that exits, so each pass restarts it, alone.
CASE_REPLICAS=2
new_case "deployed with replicas, one replica unhealthy"
deployed_at_head
printf 'id-1\nid-2\n' >"$STUB_STATE/import-replicas"
echo id-2 >"$STUB_STATE/unhealthy"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts the unhealthy replica" restarted id-2
check "leaves the healthy one" eval '! restarted id-1'
check "says so" said "import-service: container id-2 is unhealthy; restarting it alone"
check "deploys nothing" no_deploys
show_output_on_failure "$before"

current="deployed with replicas, one replica unhealthy, the restart fails"
touch "$STUB_STATE/docker-restart-fails"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: could not restart the import service's unhealthy replicas"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed with replicas, every replica healthy"
deployed_at_head
printf 'id-1\nid-2\n' >"$STUB_STATE/import-replicas"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts nothing" restarted_none
show_output_on_failure "$before"
CASE_REPLICAS=

# One process carries the same compose label. Its deploy recreates it when it
# is unhealthy; a pass leaves it alone.
new_case "deployed as one process, unhealthy"
deployed_at_head
echo id-1 >"$STUB_STATE/import-replicas"
echo id-1 >"$STUB_STATE/unhealthy"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts nothing" restarted_none
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "deployed, both retries"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/import-retry" "$ROOT/mnt/fil-one/control/state/rag-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retries Bucket Intelligence" deployed deploy-rag.sh
check "retries the import service" deployed deploy-import.sh
check "deploys no app" not_deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "an apps deploy with an import retry pending"
bao_put ingot hilt_proof proof
touch_state="$ROOT/mnt/fil-one/control/state"
mkdir -p "$touch_state"
touch "$touch_state/import-retry"
before=$failures
run_reconcile
check "deploys the apps" deployed deploy-apps.sh
check "leaves the import service to the apps deploy" not_deployed deploy-import.sh
show_output_on_failure "$before"

# --- The Postgres WAL report -----------------------------------------------

postgres_report() { echo "$ROOT/mnt/fil-one/control/state/metrics/postgres.prom"; }
reported() { [ -f "$(postgres_report)" ]; }
not_reported() { [ ! -e "$(postgres_report)" ]; }
reports() { grep -qxF -- "$1" "$(postgres_report)"; }
no_temp_report() { [ -z "$(find "$ROOT/mnt/fil-one/control/state/metrics" -name '.postgres.*')" ]; }
postgres_running() { # postgres_running <psql answer>
  touch "$STUB_STATE/postgres-running"
  printf '%s\n' "$1" >"$STUB_STATE/psql-answer"
}

new_case "Postgres running"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits zero" succeeded
check "reports the WAL position" reports "postgres_wal_position_bytes 123456789"
check "as a counter" reports "# TYPE postgres_wal_position_bytes counter"
check "and the databases' size" reports "postgres_databases_size_bytes 987654"
check "as a gauge" reports "# TYPE postgres_databases_size_bytes gauge"
check "readable by Alloy" test "$(find "$(postgres_report)" -perm -0644 | wc -l)" -eq 1
check "leaves no file half-written" no_temp_report
check "gives psql a time limit" grep -qF " pg-container timeout 10 psql " "$STUB_STATE/calls"
check "and its query one on the server" \
  grep -qF "docker exec -e PGOPTIONS=-c statement_timeout=8s pg-container " "$STUB_STATE/calls"
check "warns of nothing" not_said "WARNING"
show_output_on_failure "$before"

current="Postgres running, then stopped"
rm "$STUB_STATE/postgres-running"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: Postgres is not running"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres not answering"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
echo 'psql: error: the database system is starting up' >"$STUB_STATE/psql-error"
run_reconcile
check "exits zero" succeeded
check "warns with psql's answer" said "the database system is starting up"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

# timeout stops psql without a word, with status 124 from GNU's on Debian and
# 143 from BusyBox's on Alpine.
new_case "Postgres not answering in time on Debian"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
: >"$STUB_STATE/psql-error"
echo 124 >"$STUB_STATE/psql-status"
run_reconcile
check "exits zero" succeeded
check "warns that it timed out" said "no WAL position (status 124): no answer in time (psql has 10s, Docker 20s)"
check "removes the last report" not_reported
show_output_on_failure "$before"

current="Postgres not answering in time on Alpine"
rm "$STUB_STATE/psql-error"
before=$failures
run_reconcile
check "reports on the pass before" reported
: >"$STUB_STATE/psql-error"
echo 143 >"$STUB_STATE/psql-status"
run_reconcile
check "exits zero" succeeded
check "warns that it timed out" said "no WAL position (status 143): no answer in time (psql has 10s, Docker 20s)"
check "removes the last report" not_reported
show_output_on_failure "$before"

new_case "Docker not listing the Postgres container"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-ps-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: Docker did not list the Postgres container"
check "removes the last report" not_reported
show_output_on_failure "$before"

# A Docker call that runs past its deadline is killed, so the pass goes on with
# the deploy lock rather than waiting out the unit's start timeout. Each case
# shortens the deadline to a second; the stub would hang for thirty.
quick() { [ $((SECONDS - started)) -lt 15 ]; }

new_case "Docker not listing the Postgres container in time"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-ps-hangs"
export FILONE_POSTGRES_WAL_DOCKER_WAIT=1
started=$SECONDS
run_reconcile
unset FILONE_POSTGRES_WAL_DOCKER_WAIT
check "exits zero" succeeded
check "goes on at the deadline" quick
check "warns" said "WARNING: Docker did not list the Postgres container within 1s"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Docker not answering the exec in time"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-exec-hangs"
export FILONE_POSTGRES_WAL_DOCKER_WAIT=1
started=$SECONDS
run_reconcile
unset FILONE_POSTGRES_WAL_DOCKER_WAIT
check "exits zero" succeeded
check "goes on at the deadline" quick
check "warns" said "no answer in time (psql has 10s, Docker 1s)"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres answering with one number"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
postgres_running "123456789"
run_reconcile
check "exits zero" succeeded
check "warns" said "Postgres gave no WAL position (status 0): 123456789"
check "removes the last report" not_reported
show_output_on_failure "$before"

new_case "Postgres running, the report cannot be written"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/mktemp-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "could not create a file in"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres running, the report cannot be put in place"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/mv-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "could not write $ROOT/mnt/fil-one/control/state/metrics/postgres.prom"
check "removes the last report" not_reported
check "leaves no file half-written" no_temp_report
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres running, the fetch fails"
postgres_running "123456789 987654"
mv "$ORIGIN" "$ORIGIN.gone"
before=$failures
run_reconcile
check "exits non-zero" failed
check "deploys nothing" no_deploys
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

new_case "Postgres running, the apps deploy fails"
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

new_case "Postgres running, OpenBao sealed or unreachable"
touch "$STUB_STATE/bao-down"
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

echo "==> the machines of a node"

# Commit <content> to <path> in the node's repository and push it to origin,
# where the next pass fetches it.
push_change() { # push_change <path> <content>
  mkdir -p "$(dirname "$ORIGIN_WORK/$1")"
  printf '%s\n' "$2" >"$ORIGIN_WORK/$1"
  git -C "$ORIGIN_WORK" add -A
  git -C "$ORIGIN_WORK" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false \
    commit --quiet -m "change $1"
  git -C "$ORIGIN_WORK" push --quiet "$ORIGIN" main
}

# The node gains machines a and b, and this box is <machine>, with Postgres or
# without it. Both machines keep their state where the case's root has it.
as_machine() { # as_machine <letter> <FILONE_POSTGRES>
  local letter
  for letter in a b; do
    push_change "nodes/$NODE/machines/$letter/machine.env" \
      "FILONE_CONTROL_DIR=$ROOT/mnt/fil-one/control"
  done
  git -C "$CHECKOUT" pull --quiet
  printf 'FILONE_MACHINE=%s\nFILONE_POSTGRES=%s\n' "$1" "$2" >>"$ROOT/etc/fil-one/node.conf"
}

new_case "machine b without Postgres, never deployed"
as_machine b false
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the platform" deployed deploy-platform.sh
check "deploys no apps" not_deployed deploy-apps.sh
check "says it runs no apps" said "this machine runs without Postgres, so it runs no apps"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "machine b without Postgres, deployed, with retries left from before"
as_machine b false
deployed_at_head
rm "$ROOT/run/fil-one/apps-deployed"
touch "$ROOT/mnt/fil-one/control/state/rag-retry" "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing, though no apps deploy ran since boot" no_deploys
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "machine b without Postgres, a Postgres report left from before"
as_machine b false
deployed_at_head
mkdir -p "$ROOT/mnt/fil-one/control/state/metrics"
echo "postgres_wal_position_bytes 1" >"$(postgres_report)"
before=$failures
run_reconcile
check "exits zero" succeeded
check "removes the report" not_reported
# shellcheck disable=SC2016 # expanded by eval
check "does not ask Docker for Postgres" \
  eval '! grep -q "label=com.docker.compose.service=postgres" "$STUB_STATE/calls"'
check "does not warn that Postgres is not running" not_said "Postgres is not running"
show_output_on_failure "$before"

new_case "machine b, a commit to b's own files"
as_machine b false
deployed_at_head
push_change "nodes/$NODE/machines/b/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys b's platform" deployed deploy-platform.sh
show_output_on_failure "$before"

new_case "machine a, a commit to b's own files"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/b/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "machine a, a commit to a's own files"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/a/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys a's platform" deployed deploy-platform.sh
check "and not the apps" not_deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "a node with machines, FILONE_MACHINE left out"
as_machine "" true
before=$failures
run_reconcile
check "exits non-zero" failed
check "says which setting is missing" said "does not say which one this box is"
check "deploys nothing" no_deploys
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
