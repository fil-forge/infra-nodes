# shellcheck shell=bash
# Stubs and helpers shared by the tests for scripts/host/reconcile.sh, the
# reconcile.*.test.sh files next to this one. Each sources this file, runs its
# cases and ends with finish. Each runs from any machine:
#
#   scripts/host/tests/reconcile.test.sh
#
# reconcile.sh and lib.sh run as root against /etc/fil-one, /run/fil-one and
# /mnt/fil-one. Each case copies them into a temporary directory with those
# paths, /etc/systemd and /root/.ssh, moved under the case's own root, and runs the copy.
# Stub docker, id, stat, install, mktemp, mv, flock and systemctl commands come
# first on PATH; the docker stub answers `bao` and `psql` calls from files and
# appends every call to a log. The checkout is a real git clone of a local origin, and its deploy
# scripts are stubs that record that they ran. Nothing outside the temporary
# directory changes, even on a host with FilOne installed.
#
# Plain bash 4.4 or later, plus git and jq, which reconcile.sh needs itself.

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
# The compat project's containers, listed by compose label, are the ids in a
# file compat-containers.
if [ "$1" = ps ] && [[ " $* " == *" label=com.docker.compose.project=filone-compat "* ]]; then
  cat "$STUB_STATE/compat-containers" 2>/dev/null || true
  exit 0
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
# its tokens, unless a file openbao-stopped exists. The projects define no service and `docker ps` lists nothing, so
# no service counts as stopped.
if [ "$1" = inspect ] && [[ " $* " == *" -f {{.State.Running}} "* ]]; then
  if [ "${*: -1}" = filone-openbao ] && [ -e "$STUB_STATE/openbao-stopped" ]; then echo false; else echo true; fi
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
  "read -format=json") cat "$STUB_STATE/raft" 2>/dev/null ;;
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

  cat >"$bin/appliancectl" <<'STUB'
#!/usr/bin/env bash
echo "appliancectl $*" >>"$STUB_STATE/calls"
[ "$1" != --help ] || cat "$STUB_STATE/help"
[ ! -e "$STUB_STATE/fail-appliancectl" ]
STUB
  printf '#!/usr/bin/env bash\nexit 0\n' >"$bin/flock"

  # is_mounted compares a directory's device with the root's.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB

  # Nothing is enabled, so no snapshot is ever requested, but for the standby
  # check's timer, which is enabled while a file standby-check-enabled exists
  # and runs while standby-check-running does. Starting or disabling that one
  # fails with a file standby-check-fails. No target runs
  # unless a file target-running exists. Enabling a unit succeeds, and the first
  # start of filone-gates.service, which --now or a Docker restart brings on,
  # deletes the gates as the unit does.
  cat >"$bin/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$*" in
  "is-active --quiet filone-active.target") [ -e "$STUB_STATE/target-running" ] ;;
  "is-enabled --quiet filone-standby-check.timer") [ -e "$STUB_STATE/standby-check-enabled" ] ;;
  "is-active --quiet filone-standby-check.timer") [ -e "$STUB_STATE/standby-check-running" ] ;;
  "enable --now filone-standby-check.timer")
    # systemd enables a unit whose start then fails.
    touch "$STUB_STATE/standby-check-enabled"
    [ ! -e "$STUB_STATE/standby-check-fails" ] || exit 1
    touch "$STUB_STATE/standby-check-running" ;;
  "disable --now filone-standby-check.timer") [ ! -e "$STUB_STATE/standby-check-fails" ] ;;
  "enable --quiet --now filone-gates.service")
    [ -e "$STUB_STATE/gates-unit-ran" ] || rm -rf "$GATE_DIR"
    touch "$STUB_STATE/gates-unit-ran" ;;
  enable*) ;;
  *) exit 1 ;;
esac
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
    if [ "$name" = active-role.sh ]; then
      # reclaim takes the role while a file takes-role exists.
      # shellcheck disable=SC2016 # expanded by the stub, not here
      echo '[ ! -e "$STUB_STATE/takes-role" ] || touch "$STUB_STATE/target-running"'
    fi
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
  # What the installed appliancectl prints for --help.
  cp "$SCRIPTS/../../appliancectl/help.txt" "$STUB_STATE/help"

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
COMPAT_ENABLED=${CASE_COMPAT_ENABLED:-}
ENV
  echo "services: {}" >"$ORIGIN_WORK/nodes/$NODE/apps/compose.yml"
  echo "services: {}" >"$ORIGIN_WORK/nodes/$NODE/platform/compose.yml"
  # A compat project, the IST-1 compatibility server, when CASE_COMPAT is set.
  if [ -n "${CASE_COMPAT:-}" ]; then
    mkdir -p "$ORIGIN_WORK/nodes/$NODE/compat"
    echo "services: {}" >"$ORIGIN_WORK/nodes/$NODE/compat/compose.yml"
    echo "COMPAT_SERVER_IMAGE=registry.example/fork-server:v1@sha256:$(printf '0%.0s' {1..64})" \
      >"$ORIGIN_WORK/nodes/$NODE/compat/versions.env"
    cat >>"$ORIGIN_WORK/nodes/$NODE/node.env" <<ENV
COMPAT_DATA_CENTER_NAME=${CASE_COMPAT_DC_NAME-test-dc}
COMPAT_PACK_S3_BUCKET=test-bucket
COMPAT_SUBNET=10.9.0.0/24
IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=00
ENV
  fi
  write_deploy_stub deploy-platform.sh
  write_deploy_stub deploy-apps.sh
  write_deploy_stub deploy-rag.sh
  write_deploy_stub deploy-import.sh
  write_deploy_stub deploy-compat.sh
  write_deploy_stub import-firewall.sh
  write_deploy_stub setup-legacy-db-link.sh
  write_deploy_stub openbao-firewall.sh
  write_deploy_stub openbao-peer-cert.sh
  write_deploy_stub active-role.sh
  # Every pass runs it, so it is recorded apart from the deploys, with how many
  # of those came before it.
  cat >"$ORIGIN_WORK/scripts/host/install-appliancectl.sh" <<'STUB'
#!/usr/bin/env bash
wc -l <"$STUB_STATE/deploys" | tr -d ' ' >>"$STUB_STATE/appliancectl"
[ ! -e "$STUB_STATE/fail-install-appliancectl.sh" ]
STUB
  chmod +x "$ORIGIN_WORK/scripts/host/install-appliancectl.sh"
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
      -e "s#/root/\.ssh#$ROOT/root/.ssh#g" \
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
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" GATE_DIR="$ROOT/run/fil-one/gate" FILONE_RECONCILE_COPY="$COPY" \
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

# A node whose platform and apps are deployed at HEAD since boot, so a pass has
# nothing to deploy unless a retry marker asks for one.
deployed_at_head() {
  local state="$ROOT/mnt/fil-one/control/state"
  bao_put ingot hilt_proof proof
  mkdir -p "$state/revisions"
  git -C "$CHECKOUT" rev-parse HEAD >"$state/revisions/platform"
  git -C "$CHECKOUT" rev-parse HEAD >"$state/revisions/apps"
  [ ! -d "$CHECKOUT/nodes/$NODE/compat" ] ||
    git -C "$CHECKOUT" rev-parse HEAD >"$state/revisions/compat"
  touch "$ROOT/run/fil-one/apps-deployed"
}

# The Postgres WAL report every pass writes.
postgres_report() { echo "$ROOT/mnt/fil-one/control/state/metrics/postgres.prom"; }
reported() { [ -f "$(postgres_report)" ]; }
not_reported() { [ ! -e "$(postgres_report)" ]; }
reports() { grep -qxF -- "$1" "$(postgres_report)"; }
no_temp_report() { [ -z "$(find "$ROOT/mnt/fil-one/control/state/metrics" -name '.postgres.*')" ]; }

# Ends a test file: exits non-zero if any check failed.
finish() {
  echo
  if [ "$failures" -ne 0 ]; then
    echo "$failures check(s) failed"
    exit 1
  fi
  echo "all checks passed"
}
