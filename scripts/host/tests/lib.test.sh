#!/usr/bin/env bash
# Tests for helpers in scripts/host/lib.sh and lib/openbao.sh, run from any
# machine:
#
#   scripts/host/tests/lib.test.sh
#
# Starts with the check filone_init makes before it creates the state
# directory, on a node whose node.env says it is a mount point of its own.
#
# Covers moving OpenBao's store aside and back, on a node where the raft
# directory shares its parent's filesystem (staging) and on one where it
# is a mount point of its own (prod/us-east-2's control/openbao dataset); the
# node.env values provision-apps.sh and deploy-apps.sh require for the
# apps, and the secrets they need in OpenBao; the
# node.env placeholders deploy-apps.sh and deploy-platform.sh refuse; and the
# import service's helpers: its placeholders, address, password file, DSN
# check and site secret file, the hash a changed render forgets, the container
# removed when a setting is a placeholder again, and the key source its compose
# definition gives it; and the check that holds staging's move to PostgreSQL 18
# until the apps are reset; and the public status document, which leaves the
# compatibility server out.
#
# No real mount is made. Stub stat, mv, cp and install come first on PATH: stat
# reports a directory named in $STUB_STATE/mounts as on a device of its own,
# and mv refuses to rename one, with EBUSY's message, as Linux does. Every call
# is appended to $STUB_STATE/calls.
#
# Plain bash 4.4 or later.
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
NODES="$(cd "$HERE/../../../nodes" && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/lib-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

REAL_MV="$(command -v mv)"
REAL_CP="$(command -v cp)"
REAL_MKDIR="$(command -v mkdir)"
REAL_CHMOD="$(command -v chmod)"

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
"$REAL_MKDIR" -p "$BIN"
export STUB_STATE REAL_MV REAL_CP REAL_MKDIR REAL_CHMOD

cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
# stat -c <format> <path>: %d is 2 for a path in $STUB_STATE/mounts, else 1.
echo "stat $*" >>"$STUB_STATE/calls"
[ "$1" = -c ] || exit 2
format="$2" path="$3"
[ -e "$path" ] || { echo "stat: cannot statx '$path': No such file or directory" >&2; exit 1; }
case "$format" in
  %d) if grep -qxF "$path" "$STUB_STATE/mounts" 2>/dev/null; then echo 2; else echo 1; fi ;;
  "%u %g %a") echo "0 0 700" ;;
  *) exit 2 ;;
esac
STUB

cat >"$BIN/mv" <<'STUB'
#!/usr/bin/env bash
echo "mv $*" >>"$STUB_STATE/calls"
args=()
for arg in "$@"; do [ "$arg" = -T ] || args+=("$arg"); done
if grep -qxF "${args[0]}" "$STUB_STATE/mounts" 2>/dev/null; then
  echo "mv: cannot move '${args[0]}' to '${args[1]}': Device or resource busy" >&2
  exit 1
fi
exec "$REAL_MV" "${args[@]}"
STUB

cat >"$BIN/cp" <<'STUB'
#!/usr/bin/env bash
echo "cp $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/cp-fails" ] || { echo "cp: No space left on device" >&2; exit 1; }
exec "$REAL_CP" "$@"
STUB

cat >"$BIN/install" <<'STUB'
#!/usr/bin/env bash
# install -d [-o uid] [-g gid] [-m mode] <dir>: owner ignored.
echo "install $*" >>"$STUB_STATE/calls"
mode=""
while [ "$#" -gt 1 ]; do
  case "$1" in
    -d) ;;
    -m) mode="$2"; shift ;;
    -o|-g) shift ;;
  esac
  shift
done
"$REAL_MKDIR" -p "$1"
[ -z "$mode" ] || "$REAL_CHMOD" "$mode" "$1"
STUB

cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
# docker inspect -f '{{.State.Running}}' <container>: true while
# $STUB_STATE/bao-running exists, else no such container.
# docker compose ... config: $STUB_STATE/compose.json.
# docker ps -a ...: $STUB_STATE/ps, one `<service> <state>` per line.
echo "docker $*" >>"$STUB_STATE/calls"
case "$1" in
  inspect)
    # Postgres's container: its bind sources, one per line, from
    # $STUB_STATE/postgres-mounts, no such container without that file, and
    # no answer while $STUB_STATE/docker-down exists.
    if [ "${*: -1}" = filone-platform-postgres-1 ]; then
      [ ! -e "$STUB_STATE/docker-down" ] ||
        { echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock" >&2; exit 1; }
      [ -e "$STUB_STATE/postgres-mounts" ] ||
        { echo "Error: No such container: filone-platform-postgres-1" >&2; exit 1; }
      [ "$2" != -f ] || cat "$STUB_STATE/postgres-mounts"
      exit 0
    fi
    [ -e "$STUB_STATE/bao-running" ] || { echo "Error: No such object: ${*: -1}" >&2; exit 1; }
    echo true
    ;;
  compose) cat "$STUB_STATE/compose.json" ;;
  ps) cat "$STUB_STATE/ps" 2>/dev/null || true ;;
  *) exit 2 ;;
esac
STUB

"$REAL_CHMOD" +x "$BIN"/*
PATH="$BIN:$PATH"

# shellcheck source=../lib.sh
. "$SCRIPTS/lib.sh"

# --- Cases -------------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case$((++case_count))"
  STUB_STATE="$CASE/state"
  CONTROL="$CASE/control"
  "$REAL_MKDIR" -p "$STUB_STATE" "$CONTROL/openbao/raft"
  : >"$STUB_STATE/calls"
  echo store >"$CONTROL/openbao/vault.db"
  echo log >"$CONTROL/openbao/raft/raft.db"
}
case_count=0

as_mount() { echo "$CONTROL/openbao" >>"$STUB_STATE/mounts"; }
called() { grep -qE "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
holds_store() { # holds_store <dir> [vault.db contents]
  [ "$(cat "$1/vault.db" 2>/dev/null)" = "${2:-store}" ] &&
    [ "$(cat "$1/raft/raft.db" 2>/dev/null)" = log ]
}
is_empty_dir() { [ -d "$1" ] && [ -z "$(ls -A "$1")" ]; }

# Run a helper in a subshell, since die exits; status and stderr are kept.
run() {
  status=0
  (FILONE_CONTROL_DIR="$CONTROL" "$@") 2>"$CASE/stderr" || status=$?
}
said() { grep -qF -- "$1" "$CASE/stderr"; }

echo "==> moving the store aside"

new_case "raft directory on its parent's filesystem"
run move_bao_store_aside "$CONTROL/openbao.damaged-1"
check "succeeds" test "$status" -eq 0
check "renames the store" called "^mv -T $CONTROL/openbao $CONTROL/openbao.damaged-1\$"
check "copies nothing" not_called '^cp '
check "the destination holds the store" holds_store "$CONTROL/openbao.damaged-1"
check "leaves an empty raft directory" is_empty_dir "$CONTROL/openbao"
check "with the store's mode" test -n "$(find "$CONTROL/openbao" -maxdepth 0 -perm 700)"

new_case "raft directory that is a mount point"
as_mount
run move_bao_store_aside "$CONTROL/openbao.damaged-1"
check "succeeds" test "$status" -eq 0
check "does not rename the mount point" not_called "^mv .*$CONTROL/openbao "
check "the destination holds the store" holds_store "$CONTROL/openbao.damaged-1"
check "leaves the mount point empty" is_empty_dir "$CONTROL/openbao"

new_case "raft directory that is a mount point, copy fails"
as_mount
touch "$STUB_STATE/cp-fails"
run move_bao_store_aside "$CONTROL/openbao.damaged-1"
check "fails" test "$status" -ne 0
check "says the store is unchanged" said "is unchanged"
check "leaves the store where it was" holds_store "$CONTROL/openbao"
check "leaves no partial destination" test ! -e "$CONTROL/openbao.damaged-1"

new_case "destination already there"
as_mount
"$REAL_MKDIR" "$CONTROL/openbao.damaged-1"
run move_bao_store_aside "$CONTROL/openbao.damaged-1"
check "fails" test "$status" -ne 0
check "leaves the store where it was" holds_store "$CONTROL/openbao"

new_case "OpenBao still running"
as_mount
touch "$STUB_STATE/bao-running"
run move_bao_store_aside "$CONTROL/openbao.damaged-1"
check "fails" test "$status" -ne 0
check "says OpenBao is running" said "filone-openbao is running"
check "copies nothing" not_called '^cp '
check "leaves the store where it was" holds_store "$CONTROL/openbao"
check "leaves no destination" test ! -e "$CONTROL/openbao.damaged-1"

echo "==> a drill's rollback"

# The drill moves the store into its directory, a restore fills the raft
# directory with another, and the rollback puts the original back.
drill_then_restore() {
  "$REAL_MKDIR" -p "$CONTROL/drill"
  (FILONE_CONTROL_DIR="$CONTROL" move_bao_store_aside "$CONTROL/drill/openbao") 2>/dev/null
  echo restored >"$CONTROL/openbao/vault.db"
  "$REAL_MKDIR" -p "$CONTROL/openbao/raft"
  echo log >"$CONTROL/openbao/raft/raft.db"
}

new_case "rollback, raft directory on its parent's filesystem"
drill_then_restore
: >"$STUB_STATE/calls"
run move_dir_back "$CONTROL/openbao" "$CONTROL/drill/openbao" "$CONTROL/drill/openbao.restored"
check "succeeds" test "$status" -eq 0
check "renames the restored store aside" \
  called "^mv -T $CONTROL/openbao $CONTROL/drill/openbao.restored\$"
check "renames the original back" called "^mv -T $CONTROL/drill/openbao $CONTROL/openbao\$"
check "the original store is back" holds_store "$CONTROL/openbao"
check "the restored store is kept" holds_store "$CONTROL/drill/openbao.restored" restored

new_case "rollback, raft directory that is a mount point"
as_mount
drill_then_restore
run move_dir_back "$CONTROL/openbao" "$CONTROL/drill/openbao" "$CONTROL/drill/openbao.restored"
check "succeeds" test "$status" -eq 0
check "does not rename the mount point" not_called "^mv .*$CONTROL/openbao "
check "the original store is back" holds_store "$CONTROL/openbao"
check "the restored store is kept" holds_store "$CONTROL/drill/openbao.restored" restored
check "the copy moved aside is kept under another name" \
  holds_store "$CONTROL/drill/openbao.rolled-back"
check "a second run finds nothing to put back" test ! -e "$CONTROL/drill/openbao"

# The rollback script simulate-openbao-loss.sh writes calls the helper above.
current="simulate-openbao-loss.sh"
# shellcheck disable=SC2016 # the literal line the heredoc holds
check "its rollback script puts the store back with move_dir_back" \
  grep -qF 'move_dir_back $raft_dir $drill_dir/openbao $drill_dir/openbao.restored' \
  "$SCRIPTS/simulate-openbao-loss.sh"

echo "==> containers that should be running"

# A project with two long-running services and a one-shot, as the platform
# project's postgres and postgres-init are.
compose_json='{"services": {
  "caddy": {"restart": "unless-stopped"},
  "postgres": {"restart": "unless-stopped"},
  "postgres-init": {"restart": "no"},
  "unset-restart": {}
}}'

# description | the containers Docker lists, `service state` separated by
# commas, or - for none | the services passed to check, or - for every one |
# what stopped_services prints, `service state` separated by commas, or - for
# nothing
while IFS='|' read -r description containers services expected; do
  new_case "stopped_services, $description"
  printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
  [ "$containers" = - ] || tr ',' '\n' <<<"$containers" >"$STUB_STATE/ps"
  [ "$services" != - ] || services=""
  [ "$expected" != - ] || expected=""
  # shellcheck disable=SC2086 # one service name per word
  output="$(FILONE_NODE_DIR=nodes/test stopped_services platform $services 2>"$CASE/stderr")" ||
    output="failed: $(cat "$CASE/stderr")"
  check "prints '${expected}'" test "$(tr '\n' ',' <<<"$output" | sed 's/,$//')" = "$expected"
done <<'CASES'
all running|caddy running,postgres running,postgres-init exited|-|-
one stopped by hand|caddy exited,postgres running,postgres-init exited|-|caddy exited
one removed|postgres running|-|caddy missing
no container at all|-|-|caddy missing,postgres missing
one restarting|caddy restarting,postgres running|-|-
one created and never started|caddy created,postgres running|-|caddy created
a stopped copy next to a running one|caddy exited,caddy running,postgres running|-|-
only the services asked about|caddy exited,postgres exited|postgres|postgres exited
CASES

new_case "stopped_services, a service the project does not define"
printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
run stopped_services platform ingot
check "fails" test "$status" -ne 0

new_case "stopped_services, the containers it lists"
printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
FILONE_NODE_DIR=nodes/test stopped_services apps >/dev/null
check "are the project's, by its compose label" \
  called "^docker ps -a --filter label=com.docker.compose.project=filone-apps "
check "leave out one-off containers" called " --filter label=com.docker.compose.oneoff=False "

current="reconcile.sh"
# shellcheck disable=SC2016 # the literal line grep looks for
check "checks the platform's containers" \
  grep -qx '  stopped="$(stopped_services platform)"' "$SCRIPTS/reconcile.sh"
# shellcheck disable=SC2016 # the literal line grep looks for
check "checks the Piris' and Ingot's containers" \
  grep -qx '  stopped="$(stopped_services apps $core_services)"' "$SCRIPTS/reconcile.sh"
# shellcheck disable=SC2016 # the literal line grep looks for
check "leaves token renewal to the platform deploy while OpenBao is down" \
  grep -qx 'if container_running "$FILONE_BAO_CONTAINER"; then' "$SCRIPTS/reconcile.sh"
# shellcheck disable=SC2016 # the literal line grep looks for
check "deploys the apps after a failed platform deploy" \
  grep -qx '  if ! "$FILONE_CHECKOUT/scripts/host/deploy-platform.sh"; then' "$SCRIPTS/reconcile.sh"
current="reset-apps.sh"
# Before the apps are stopped, so no pass can start them again.
check "disables the reconcile timer before it stops the apps" \
  test "$(grep -n 'systemctl disable --now filone-reconcile.timer' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)" \
  -lt "$(grep -n '^if ! stop_apps' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)"
check "stops a reconcile timer that is active but not enabled, before it stops the apps" \
  test "$(grep -n 'systemctl stop filone-reconcile.timer' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)" \
  -lt "$(grep -n '^if ! stop_apps' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)"
check "refuses the prod stage without --production" \
  grep -q "refusing to reset the apps on stage 'prod' without --production" "$SCRIPTS/reset-apps.sh"
check "always asks for the confirmation on prod" \
  grep -q -- '--yes is refused with --production' "$SCRIPTS/reset-apps.sh"
# Before the apps are stopped, so a catalog log the reset cannot empty stops it
# with nothing changed.
check "looks at Ingot's own catalog log filesystem before it stops the apps" \
  test "$(grep -n 'Destination "/data/segments"' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)" \
  -lt "$(grep -n '^if ! stop_apps' "$SCRIPTS/reset-apps.sh" | cut -d: -f1)"

current="is_app_data_dir"
refuses() { ! "$@"; }
for dir in /mnt/fil-one/piri /mnt/fil-one/piri-0 /mnt/data/fil-one/piri/piri-12 \
  /var/lib/fil-one/ingot /mnt/data/fil-one/ingot/blobs; do
  check "accepts $dir" is_app_data_dir "$dir"
done
for dir in /mnt/data/fil-one/control /mnt/data/fil-one/ingot/segments /mnt/data/fil-one/blobs \
  /mnt/data/fil-one/piri/blobs /mnt/fil-one/piri-x /mnt/fil-one; do
  check "refuses $dir" refuses is_app_data_dir "$dir"
done

# reset-apps.sh's check on a directory it is about to empty, on a machine whose
# data and control directories are outside the fixed roots. Resolved paths,
# since the check compares what readlink -f prints.
checked_dir() { # checked_dir <path under the case directory>
  local root
  root="$(cd "$CASE" && pwd -P)"
  "$REAL_MKDIR" -p "$root/$1"
  status=0
  (
    eval "$(sed -n '/^checked_data_dir() {/,/^}/p' "$SCRIPTS/reset-apps.sh")"
    FILONE_CONTROL_DIR="$root/data/control" FILONE_DATA_DIR="$root/data"
    test "$(checked_data_dir filone-piri-0 "$root/$1")" = "$root/$1"
  ) 2>"$CASE/stderr" || status=$?
}
new_case "checked_data_dir"
checked_dir data/piri-0
check "accepts a Piri's directory under this machine's data directory" test "$status" -eq 0
checked_dir elsewhere/piri-0
# shellcheck disable=SC2016 # expanded by eval
check "refuses one outside it" eval '[ "$status" -ne 0 ] && said "refusing to empty it"'
checked_dir data-other/piri-0
# shellcheck disable=SC2016 # expanded by eval
check "refuses one beside it with the same prefix" \
  eval '[ "$status" -ne 0 ] && said "refusing to empty it"'
checked_dir data/rag-embed
# shellcheck disable=SC2016 # expanded by eval
check "refuses one under it that is not named for an app" \
  eval '[ "$status" -ne 0 ] && said "not named for an app"'
checked_dir data/control/piri-0
# shellcheck disable=SC2016 # expanded by eval
check "refuses one on the control volume" \
  eval '[ "$status" -ne 0 ] && said "on the control volume"'

echo "==> node.env values the apps need"

FILONE_NODE_DIR=nodes/test
bao_has() { [ -e "$STUB_STATE/bao/$1/$2" ]; }
# set_inputs <budget> <endpoint> <path>: an endpoint of - leaves both object
# storage settings unset, as on a node whose Piris keep their blobs locally.
set_inputs() {
  # SC2034: read by require_apps_inputs.
  # shellcheck disable=SC2034
  INGOT_LOCAL_BLOB_MAX_BYTES="$1"
  if [ "$2" = - ]; then
    unset PIRI_S3_ENDPOINT PIRI_S3_PATH
  else
    # shellcheck disable=SC2034
    PIRI_S3_ENDPOINT="$2" PIRI_S3_PATH="$3"
  fi
}

# description | budget | endpoint | path | the name the refusal gives, or -
# for a pass
while IFS='|' read -r description budget endpoint path refused; do
  new_case "require_apps_inputs, $description"
  set_inputs "$budget" "$endpoint" "$path"
  run require_apps_inputs
  if [ "$refused" = - ]; then
    check "passes" test "$status" -eq 0
  else
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, naming $refused" eval '[ "$status" -ne 0 ] && said "$refused"'
  fi
done <<'CASES'
budget 0|0|-||INGOT_LOCAL_BLOB_MAX_BYTES
budget empty||-||INGOT_LOCAL_BLOB_MAX_BYTES
budget with a unit|5GiB|-||INGOT_LOCAL_BLOB_MAX_BYTES
budget negative|-1|-||INGOT_LOCAL_BLOB_MAX_BYTES
budget set, no object storage|1000|-||-
endpoint empty|1000||bucket/piri-0/|PIRI_S3_ENDPOINT
path empty|1000|https://objects.example||PIRI_S3_PATH
object storage configured|1000|https://objects.example|bucket/piri-0/|-
CASES

new_case "node.env without object storage"
(unset PIRI_S3_ENDPOINT; ! piri_uses_s3) && status=0 || status=1
check "is not a node whose Piris use it" test "$status" -eq 0

new_case "object storage settings present but empty"
set_inputs 1000 "" ""
check "is a node whose Piris use it" piri_uses_s3

# description | object storage, yes or no | the external fields OpenBao holds,
# or - | the field the refusal names, or - for a pass
while IFS='|' read -r description object_storage stored refused; do
  new_case "require_apps_secrets, $description"
  if [ "$object_storage" = yes ]; then
    set_inputs 1000 https://objects.example bucket/piri-0/
  else
    set_inputs 1000 -
  fi
  "$REAL_MKDIR" -p "$STUB_STATE/bao/external"
  if [ "$stored" != - ]; then
    for field in $stored; do : >"$STUB_STATE/bao/external/$field"; done
  fi
  run require_apps_secrets
  if [ "$refused" = - ]; then
    check "passes" test "$status" -eq 0
  else
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, naming $refused" eval '[ "$status" -ne 0 ] && said "external#$refused"'
  fi
done <<'CASES'
no object storage, nothing stored|no|-|chain_rpc_token
no object storage, chain.love token stored|no|chain_rpc_token|-
object storage, access key id missing|yes|chain_rpc_token piri_s3_secret_access_key|piri_s3_access_key_id
object storage, secret key missing|yes|chain_rpc_token piri_s3_access_key_id|piri_s3_secret_access_key
object storage, chain.love token missing|yes|piri_s3_access_key_id piri_s3_secret_access_key|chain_rpc_token
object storage, all three stored|yes|chain_rpc_token piri_s3_access_key_id piri_s3_secret_access_key|-
CASES

for node in staging/eu-central-3 prod/us-east-2; do
  current="$node"
  # shellcheck disable=SC1090
  check "passes require_apps_inputs" \
    bash -c "set -a; . '$NODES/$node/node.env'; set +a; . '$SCRIPTS/lib.sh'; require_apps_inputs"
done

current="provision-apps.sh"
# Before its first step, ahead of every prompt and the deploy.
check "checks the apps' inputs before it asks for anything" \
  test "$(grep -nx 'require_apps_inputs' "$SCRIPTS/provision-apps.sh" | cut -d: -f1)" \
  -lt "$(grep -n '^# --- 1\. ' "$SCRIPTS/provision-apps.sh" | cut -d: -f1)"
current="provision-platform.sh"
check "leaves the apps' inputs and secrets to provision-apps.sh" \
  bash -c "! grep -q 'require_apps_inputs\|piri_s3_\|chain_rpc_token' '$SCRIPTS/provision-platform.sh'"
current="deploy-apps.sh"
check "checks the apps' inputs" grep -qx 'require_apps_inputs' "$SCRIPTS/deploy-apps.sh"
check "refuses a deploy without the apps' secrets" \
  grep -qx 'require_apps_secrets' "$SCRIPTS/deploy-apps.sh"
current="prod/us-east-2"
# shellcheck disable=SC1091
check "is a node whose Piris use object storage" \
  bash -c ". '$NODES/prod/us-east-2/node.env'; [ -n \"\${PIRI_S3_ENDPOINT+set}\" ]"
template="$NODES/prod/us-east-2/apps/config/piri/piri-base-config.toml.tpl"
for name in PIRI_S3_ENDPOINT PIRI_S3_PATH PIRI_S3_ACCESS_KEY_ID PIRI_S3_SECRET_ACCESS_KEY; do
  check "its Piri base config renders $name" grep -qF "\${$name}" "$template"
done

echo "==> filone_init"

# The real function, with /etc/fil-one and /run/fil-one moved under the case.
new_case "filone_init, on a machine whose /run/fil-one Docker made"
"$REAL_MKDIR" -p "$CASE/etc/fil-one" "$CASE/run/fil-one" "$CASE/checkout/nodes/test/node" "$CASE/control"
"$REAL_CHMOD" 0755 "$CASE/run/fil-one"
printf '%s\n' FILONE_NODE=test/node "FILONE_CHECKOUT=$CASE/checkout" >"$CASE/etc/fil-one/node.conf"
printf '%s\n' FILONE_NODE=test/node REGION_LABEL=any "FILONE_CONTROL_DIR=$CASE/control" \
  >"$CASE/checkout/nodes/test/node/node.env"
sed -e "s#/etc/fil-one#$CASE/etc/fil-one#g" -e "s#/run/fil-one#$CASE/run/fil-one#g" \
  "$SCRIPTS/lib.sh" >"$CASE/lib.sh"
cp -R "$SCRIPTS/lib" "$CASE/lib"
status=0
(
  # shellcheck disable=SC1091
  . "$CASE/lib.sh"
  id() { echo 0; }
  is_mounted() { return 0; }
  require_state_mount() { :; }
  filone_init
) >"$CASE/stdout" 2>"$CASE/stderr" || status=$?
check "succeeds" test "$status" -eq 0
# shellcheck disable=SC2012 # one directory whose name this chose
mode_of() { ls -ld "$1" | cut -c1-10; }
check "keeps /run/fil-one to root" test "$(mode_of "$CASE/run/fil-one")" = drwx------
check "and Postgres's socket below it to Postgres" test "$(mode_of "$CASE/run/fil-one/postgres")" = drwx------
check "in that order" test "$(grep -n -m1 -- "-o root -g root $CASE/run/fil-one\$" "$STUB_STATE/calls" | cut -d: -f1)" \
  -lt "$(grep -n -m1 -- "-o 999 -g 999 $CASE/run/fil-one/postgres\$" "$STUB_STATE/calls" | cut -d: -f1)"

echo "==> the machines of a node"

# A node directory with machines a and b, b's machine.env setting its own
# control directory, and the given extra lines in b's files.
# machine_node <machine.env extra line> <platform-versions.env contents>
machine_node() {
  NODE_DIR="$CASE/node"
  "$REAL_MKDIR" -p "$NODE_DIR/machines/a" "$NODE_DIR/machines/b"
  echo 'FILONE_CONTROL_DIR=/mnt/a/control' >"$NODE_DIR/machines/a/machine.env"
  printf '%s\n' 'FILONE_CONTROL_DIR=/mnt/b/control' "$1" >"$NODE_DIR/machines/b/machine.env"
  [ -z "$2" ] || printf '%s\n' "$2" >"$NODE_DIR/machines/b/platform-versions.env"
}
# Run load_machine_env as filone_init does, then print what it set.
load_machine() { # load_machine <FILONE_MACHINE, or - for unset>
  status=0
  (
    FILONE_NODE=test/node FILONE_NODE_DIR="$NODE_DIR" FILONE_CONTROL_DIR=/mnt/node/control
    if [ "$1" = - ]; then unset FILONE_MACHINE; else FILONE_MACHINE="$1"; fi
    load_machine_env
    printf '%s|%s\n' "${FILONE_MACHINE_DIR#"$NODE_DIR/"}" "$FILONE_CONTROL_DIR"
  ) >"$CASE/stdout" 2>"$CASE/stderr" || status=$?
}
printed() { [ "$(cat "$CASE/stdout")" = "$1" ]; }

new_case "load_machine_env, a node without machines"
NODE_DIR="$CASE/node"
"$REAL_MKDIR" -p "$NODE_DIR"
load_machine a
check "keeps node.env's paths and loads no machine" printed "|/mnt/node/control"

new_case "load_machine_env, machine b"
machine_node "" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
load_machine b
check "loads b's machine.env over node.env" printed "machines/b|/mnt/b/control"

# description | FILONE_MACHINE, or - for unset | the extra machine.env line |
# platform-versions.env | what the refusal says
while IFS='|' read -r description machine extra versions refused; do
  new_case "load_machine_env, $description"
  machine_node "$extra" "$versions"
  load_machine "$machine"
  # shellcheck disable=SC2016 # expanded by eval
  check "refuses, saying '$refused'" eval '[ "$status" -ne 0 ] && said "$refused"'
done <<'CASES'
FILONE_MACHINE unset|-|||does not say which one this box is
FILONE_MACHINE not a letter|bb|||not a single lowercase letter
a machine the node does not have|c|||there is no
machine.env renaming the node|b|FILONE_NODE=other/node||are the only statements of those
machine.env renaming the machine|b|FILONE_MACHINE=a||are the only statements of those
platform-versions.env setting more than an image|b||POSTGRES_ARCHIVE_MODE=off|may only pin images
CASES

# description | FILONE_POSTGRES, or - for unset | the status, or die
while IFS='|' read -r description setting expected; do
  new_case "machine_runs_postgres, $description"
  status=0
  (
    if [ "$setting" = - ]; then unset FILONE_POSTGRES; else FILONE_POSTGRES="$setting"; fi
    machine_runs_postgres
  ) 2>"$CASE/stderr" || status=$?
  if [ "$expected" = die ]; then
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, saying it must be true or false" \
      eval '[ "$status" -ne 0 ] && said "must be true or false"'
  else
    check "returns $expected" test "$status" -eq "$expected"
  fi
done <<'CASES'
left out|-|0
true|true|0
false|false|1
anything else|no|die
CASES

new_case "require_postgres_machine, FILONE_POSTGRES=false"
status=0
(FILONE_POSTGRES=false require_postgres_machine) 2>"$CASE/stderr" || status=$?
# shellcheck disable=SC2016 # literal text for the case, expanded by it
check "refuses, saying the machine runs no apps" \
  eval '[ "$status" -ne 0 ] && said "so it runs no apps"'

for script in deploy-apps.sh provision-apps.sh; do
  current="$script"
  check "refuses a machine without Postgres before anything else" \
    test "$(grep -nx 'require_postgres_machine' "$SCRIPTS/$script" | cut -d: -f1)" \
    -eq "$(($(grep -nx 'filone_init' "$SCRIPTS/$script" | cut -d: -f1) + 1))"
  check "then a machine without the active role" \
    test "$(grep -nx 'require_active_machine' "$SCRIPTS/$script" | cut -d: -f1)" \
    -eq "$(($(grep -nx 'require_postgres_machine' "$SCRIPTS/$script" | cut -d: -f1) + 1))"
done

# description | FILONE_ACTIVE_ROLE, or - for unset | the status, or die
while IFS='|' read -r description setting expected; do
  new_case "is_active_role_enforced, $description"
  status=0
  (
    if [ "$setting" = - ]; then unset FILONE_ACTIVE_ROLE; else FILONE_ACTIVE_ROLE="$setting"; fi
    is_active_role_enforced
  ) 2>"$CASE/stderr" || status=$?
  if [ "$expected" = die ]; then
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, saying it must be true or false" \
      eval '[ "$status" -ne 0 ] && said "must be true or false"'
  else
    check "returns $expected" test "$status" -eq "$expected"
  fi
done <<'CASES'
left out|-|1
true|true|0
false|false|1
anything else|yes|die
CASES

# description | FILONE_ACTIVE_ROLE | FILONE_POSTGRES | whether filone-active.target runs | the status
while IFS='|' read -r description role postgres running expected; do
  new_case "machine_is_active, $description"
  status=0
  (
    FILONE_ACTIVE_ROLE="$role" FILONE_POSTGRES="$postgres"
    systemctl() { [ "$*" = "is-active --quiet filone-active.target" ] && [ "$running" = yes ]; }
    machine_is_active
  ) || status=$?
  check "returns $expected" test "$status" -eq "$expected"
done <<'CASES'
the role off, with Postgres|false|true|no|0
the role off, without Postgres|false|false|yes|1
the role on, the target running|true|true|yes|0
the role on, the target stopped|true|true|no|1
CASES

new_case "require_active_machine, the target stopped"
status=0
(
  FILONE_ACTIVE_ROLE=true
  systemctl() { return 3; }
  require_active_machine
) 2>"$CASE/stderr" || status=$?
# shellcheck disable=SC2016 # literal text for the case, expanded by it
check "refuses, saying the machine does not hold the active role" \
  eval '[ "$status" -ne 0 ] && said "does not hold the active role"'

# description | FILONE_ACTIVE_ROLE | what the target answers, one word a call | whether the gate is open after
while IFS='|' read -r description role answers expected; do
  new_case "ensure_apps_gate, $description"
  # shellcheck disable=SC2030,SC2031 # each case sets them for its own subshell
  (
    FILONE_ACTIVE_ROLE="$role" FILONE_POSTGRES=true
    FILONE_GATE_DIR="$CASE/gate" FILONE_APPS_GATE="$CASE/gate/apps"
    systemctl() {
      local answer="${answers%% *}"
      answers="${answers#* }"
      [ "$answer" = active ]
    }
    ensure_apps_gate >/dev/null
  )
  if [ "$expected" = open ]; then
    check "leaves the gate open" test -e "$CASE/gate/apps"
  else
    check "leaves the gate closed" test ! -e "$CASE/gate/apps"
  fi
done <<'CASES'
the target running|true|active active|open
the target stopped|true|inactive inactive|closed
the target stopped while the gate opens|true|active inactive|closed
the role off|false|active active|closed
CASES

# The Raft configuration of a node whose machine b is this box.
raft_config() { # raft_config <voter of b> [<voter of a>]
  printf '{"data":{"config":{"servers":[{"node_id":"id-a","voter":%s},{"node_id":"id-b","voter":%s}]}}}' \
    "${2:-true}" "$1"
}
# Run a permit helper as machine b on the peer link, with its OpenBao running.
# RAFT is what the configuration read prints, and fails without it.
# shellcheck disable=SC2034,SC2329 # read and called by the helper under test
with_openbao() { # with_openbao <command...>
  (
    FILONE_CONTROL_DIR="$CASE" FILONE_MACHINE_DIR=/m OPENBAO_ADDRESS=192.0.2.2 OPENBAO_NODE_ID=id-b
    container_running() { [ "${RUNNING:-yes}" = yes ]; }
    raft_configuration() { [ -n "${RAFT:-}" ] && printf '%s' "$RAFT"; }
    sync() { :; }
    "$@"
  )
}

# description | permit before | voter of this machine, or - when unreadable | OpenBao running | permit after
while IFS='|' read -r description had voter running has; do
  new_case "sync_openbao_permit, $description"
  [ "$had" = no ] || touch "$CASE/openbao-non-voter"
  RAFT=""
  [ "$voter" = - ] || RAFT="$(raft_config "$voter")"
  RUNNING="$running" RAFT="$RAFT" with_openbao sync_openbao_permit >/dev/null
  if [ "$has" = yes ]; then
    check "the permit exists" test -s "$CASE/openbao-non-voter" -o "$had" = yes -a -e "$CASE/openbao-non-voter"
  else
    check "there is no permit" test ! -e "$CASE/openbao-non-voter"
  fi
done <<'CASES'
a non-voter without one|no|false|yes|yes
a voter that still has one|yes|true|yes|no
a voter without one|no|true|yes|no
a configuration that cannot be read, with one|yes|-|yes|yes
a configuration that cannot be read, without one|no|-|yes|no
a stopped OpenBao, with one|yes|true|no|yes
a stopped OpenBao, without one|no|false|no|no
CASES

# Run sync_openbao_snapshot_timer as machine b. The file timer-on is the timer,
# enabled and running, and fail-systemctl makes a change to it fail.
# shellcheck disable=SC2034,SC2329 # read and called by the helper under test
sync_snapshot_timer() {
  (
    FILONE_STATE_DIR="$STUB_STATE" FILONE_METRICS_DIR="$STUB_STATE" FILONE_BAO_MOUNT=filone REGION_LABEL=test-1
    FILONE_TAKES_BACKUPS="${BACKUPS:-true}"
    bao_has() { [ -e "$STUB_STATE/backup-key" ]; }
    bao_get() {
      case "$2" in
        key_prefix) echo test-1/ ;;
        access_key_id) echo ID ;;
        *) echo value ;;
      esac
    }
    systemctl() {
      case "$1" in
        is-enabled | is-active) [ -e "$STUB_STATE/timer-on" ]; return ;;
      esac
      echo "systemctl $*" >>"$STUB_STATE/calls"
      [ ! -e "$STUB_STATE/fail-systemctl" ] || return 1
      case "$1" in
        enable) touch "$STUB_STATE/timer-on" ;;
        disable) rm "$STUB_STATE/timer-on" ;;
      esac
    }
    with_openbao sync_openbao_snapshot_timer
  ) >"$CASE/stdout" 2>"$CASE/stderr"
}

# description | votes of b and a, or - when unreadable | OpenBao running | takes backups | timer before | timer after
while IFS='|' read -r description votes running backups had has; do
  new_case "sync_openbao_snapshot_timer, $description"
  touch "$STUB_STATE/backup-key"
  [ "$had" = off ] || touch "$STUB_STATE/timer-on"
  RAFT=""
  # shellcheck disable=SC2086 # one vote per word
  [ "$votes" = - ] || RAFT="$(raft_config $votes)"
  status=0
  RUNNING="$running" BACKUPS="$backups" RAFT="$RAFT" sync_snapshot_timer || status=$?
  check "succeeds" test "$status" -eq 0
  check "leaves the timer $has" test "$([ -e "$STUB_STATE/timer-on" ] && echo on || echo off)" = "$has"
  check "$([ "$had" = "$has" ] && echo "changes no unit" || echo "changes the timer once")" \
    test "$(grep -c '^systemctl' "$STUB_STATE/calls")" -eq "$([ "$had" = "$has" ] && echo 0 || echo 1)"
done <<'CASES'
the leader, its timer off|true false|yes|true|off|on
the leader, its timer on|true false|yes|true|on|on
a non-voter, its timer on|false true|yes|true|on|off
a non-voter, its timer off|false true|yes|true|off|off
two voters, its timer off|true true|yes|true|off|off
two voters, its timer on|true true|yes|true|on|on
a configuration that cannot be read, its timer on|-|yes|true|on|on
a configuration that cannot be read, its timer off|-|yes|true|off|off
a stopped OpenBao, its timer on|false true|no|true|on|on
a node that takes no backups|true false|yes|false|off|off
CASES

new_case "sync_openbao_snapshot_timer, a machine off the peer link"
touch "$STUB_STATE/timer-on"
(
  # shellcheck disable=SC2329 # called by the helper under test
  openbao_peer_link() { return 1; }
  RAFT="$(raft_config false)" sync_snapshot_timer
)
check "leaves its timer on" test -e "$STUB_STATE/timer-on"

new_case "sync_openbao_snapshot_timer, a leader that takes over"
touch "$STUB_STATE/backup-key"
RAFT="$(raft_config true false)" sync_snapshot_timer
check "asks for a snapshot now, without waiting for the daily run" test -e "$STUB_STATE/openbao-snapshot-pending"
rm "$STUB_STATE/openbao-snapshot-pending"
RAFT="$(raft_config true false)" sync_snapshot_timer
check "asks for none on the next pass" test ! -e "$STUB_STATE/openbao-snapshot-pending"

new_case "sync_openbao_snapshot_timer, a leader without a backup key"
for pass in first second; do
  RAFT="$(raft_config true false)" sync_snapshot_timer
  check "leaves the timer off on the $pass pass" test ! -e "$STUB_STATE/timer-on"
  check "warns that it can take no snapshot on the $pass pass" said "WARNING: this machine's OpenBao leads"
  check "names the command that fixes it on the $pass pass" said "scripts/host/provision-backups.sh"
done

new_case "sync_openbao_snapshot_timer, a standby that led before"
touch "$STUB_STATE/openbao-snapshot.prom"
RAFT="$(raft_config false)" sync_snapshot_timer
check "removes its snapshot stamp, which only ages" test ! -e "$STUB_STATE/openbao-snapshot.prom"

for change in enable disable; do
  new_case "sync_openbao_snapshot_timer, systemd refuses to $change the timer"
  touch "$STUB_STATE/backup-key" "$STUB_STATE/fail-systemctl"
  RAFT="$(raft_config true false)"
  if [ "$change" = disable ]; then
    touch "$STUB_STATE/timer-on"
    RAFT="$(raft_config false)"
  fi
  status=0
  RAFT="$RAFT" sync_snapshot_timer || status=$?
  check "does not fail the pass" test "$status" -eq 0
  check "warns" said "WARNING: could not $change filone-openbao-snapshot.timer"
done

# A pass in flight still holds the lock when the timers are paused, and it can
# enable the snapshot timer until it ends.
new_case "pause_node_timers, a reconcile pass in flight that enables the snapshot timer"
touch "$STUB_STATE/filone-reconcile.timer" "$STUB_STATE/filone-seal-token-renew.timer"
# shellcheck disable=SC2329 # called by the helper under test
(
  systemctl() {
    case "$1" in
      is-enabled) [ -e "$STUB_STATE/$3" ] ;;
      disable) rm "$STUB_STATE/$3" ;;
    esac
  }
  take_deploy_lock() { touch "$STUB_STATE/filone-openbao-snapshot.timer"; }
  pause_node_timers
  echo "paused: $PAUSED_TIMERS"
) >"$CASE/stdout" 2>"$CASE/stderr"
check "leaves no timer enabled" test -z "$(find "$STUB_STATE" -name '*.timer')"
check "names all three" grep -qxF \
  "paused: filone-reconcile.timer filone-openbao-snapshot.timer filone-seal-token-renew.timer" "$CASE/stdout"

# description | FILONE_ACTIVE_ROLE | permit | the target | OpenBao running | may run
while IFS='|' read -r description role permit target running may; do
  new_case "openbao_may_run, $description"
  [ "$permit" = no ] || touch "$CASE/openbao-non-voter"
  status=0
  # shellcheck disable=SC2034,SC2329 # read and called by the helper under test
  (
    FILONE_ACTIVE_ROLE="$role" FILONE_POSTGRES=true
    systemctl() { [ "$target" = active ]; }
    RUNNING="$running" with_openbao openbao_may_run
  ) || status=$?
  check "$([ "$may" = yes ] && echo "it may" || echo "it may not")" \
    test "$status" -eq "$([ "$may" = yes ] && echo 0 || echo 1)"
done <<'CASES'
the role off|false|no|inactive|no|yes
a non-voter|true|yes|inactive|no|yes
the machine that holds the role|true|no|active|no|yes
one that runs without the role, as after a promotion|true|no|inactive|yes|yes
a voter's old store without the role|true|no|inactive|no|no
CASES

for held in vault.db raft/raft.db none; do
  new_case "bao_store_holds_data, the key in $held"
  "$REAL_MKDIR" -p "$CASE/openbao/raft"
  printf 'a\0b' >"$CASE/openbao/vault.db"
  printf 'a\0b' >"$CASE/openbao/raft/raft.db"
  [ "$held" = none ] || printf 'x\0core/seal-config\0y' >>"$CASE/openbao/$held"
  status=0
  (FILONE_CONTROL_DIR="$CASE" bao_store_holds_data) || status=$?
  check "says whether it holds data" test "$status" -eq "$([ "$held" = none ] && echo 1 || echo 0)"
done

new_case "write_apps_gate_override"
printf '%s\n' '{"services": {"ingot": {"restart": "unless-stopped"}, "piri-0": {"restart": "no"}}}' \
  >"$STUB_STATE/compose.json"
(
  FILONE_NODE_DIR=nodes/test FILONE_APPS_GATE_OVERRIDE="$CASE/run/apps-gate.yml"
  FILONE_APPS_GATE=/run/fil-one/gate/apps
  write_apps_gate_override
)
gate_binds="$(jq -c '[.services | to_entries[] | {(.key): .value.volumes[0].source,
  create: .value.volumes[0].bind.create_host_path}]' "$CASE/run/apps-gate.yml")"
check "binds the apps gate into every service, one-shot ones too, refusing a missing file" \
  test "$gate_binds" = '[{"ingot":"/run/fil-one/gate/apps","create":false},{"piri-0":"/run/fil-one/gate/apps","create":false}]'

# The arguments compose_platform gives docker, one a line, under a machine b
# whose node.conf sets FILONE_POSTGRES, and whose machine.env ships telemetry
# when the second argument is telemetry. Its host runs no Caddy unless the
# caller sets FILONE_HOST_CADDY.
platform_args() { # platform_args <FILONE_POSTGRES> [telemetry]
  (
    FILONE_NODE_DIR=/n FILONE_SECRETS_DIR=/s FILONE_POSTGRES="$1"
    FILONE_MACHINE_DIR="$NODE_DIR/machines/b"
    if [ "${2:-}" = telemetry ]; then
      GRAFANA_LOGS_URL=x GRAFANA_LOGS_USER=1 GRAFANA_METRICS_URL=x GRAFANA_METRICS_USER=1
      GRAFANA_TRACES_URL=x GRAFANA_TRACES_USER=1
    fi
    platform_project_args
    printf '%s\n' "${FILONE_PLATFORM_ARGS[@]}"
  )
}
has_args() { grep -qxF -- "$1" <<<"$args"; }
lacks_args() { ! has_args "$1"; }

for role in true false; do
  new_case "platform_project_args, FILONE_ACTIVE_ROLE=$role"
  machine_node "" ""
  "$REAL_MKDIR" -p "$CASE/run"
  args="$(FILONE_ACTIVE_ROLE="$role" FILONE_OPENBAO_GATE_OVERRIDE="$CASE/run/openbao-gate.yml" platform_args true)"
  if [ "$role" = true ]; then
    check "adds OpenBao's gate" has_args "$CASE/run/openbao-gate.yml"
    check "which refuses a missing file" \
      test "$(jq -c '.services.openbao.volumes[0] | [.source, .bind.create_host_path]' "$CASE/run/openbao-gate.yml")" \
      = '["/run/fil-one/gate/openbao",false]'
  else
    check "adds no gate" lacks_args "$CASE/run/openbao-gate.yml"
  fi
done

new_case "platform_project_args, machine b without Postgres, shipping its telemetry"
machine_node "" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
args="$(platform_args false telemetry)"
check "adds without-postgres.yml" has_args /n/platform/without-postgres.yml
check "enables the alloy profile" has_args alloy
check "enables the caddy profile" has_args caddy
check "reads b's machine.env" has_args "$NODE_DIR/machines/b/machine.env"
check "reads b's own pins" has_args "$NODE_DIR/machines/b/platform-versions.env"
check "reads b's pins after versions.env" \
  test "$(grep -nxF /n/platform/versions.env <<<"$args" | cut -d: -f1)" \
  -lt "$(grep -nxF "$NODE_DIR/machines/b/platform-versions.env" <<<"$args" | cut -d: -f1)"

new_case "platform_project_args, a machine with Postgres whose host ships its telemetry and runs Caddy"
machine_node "" ""
args="$(FILONE_HOST_CADDY=true platform_args true)"
check "keeps Postgres" lacks_args /n/platform/without-postgres.yml
check "leaves the alloy profile off" lacks_args alloy
check "leaves the caddy profile off" lacks_args caddy
check "reads no pins of its own when it has none" \
  lacks_args "$NODE_DIR/machines/b/platform-versions.env"

# The platform's services as project_definition leaves them, comma-separated.
compose_json='{"services": {
  "openbao": {"restart": "unless-stopped"},
  "postgres": {"restart": "unless-stopped", "profiles": ["never"]},
  "alloy": {"restart": "unless-stopped", "profiles": ["alloy"]},
  "caddy": {"restart": "unless-stopped", "profiles": ["caddy"]}
}}'
definition_services() { # definition_services <FILONE_POSTGRES> [telemetry]
  (
    FILONE_NODE_DIR=nodes/test FILONE_POSTGRES="$1" FILONE_MACHINE_DIR=""
    if [ "${2:-}" = telemetry ]; then
      GRAFANA_LOGS_URL=x GRAFANA_LOGS_USER=1 GRAFANA_METRICS_URL=x GRAFANA_METRICS_USER=1
      GRAFANA_TRACES_URL=x GRAFANA_TRACES_USER=1
    fi
    project_definition platform | jq -r '.services | keys | join(",")'
  )
}
new_case "project_definition, a machine shipping its telemetry"
printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
check "keeps Alloy and Caddy and leaves out a never-enabled profile" \
  test "$(definition_services false telemetry)" = alloy,caddy,openbao
new_case "project_definition, a machine whose host ships its telemetry and runs Caddy"
printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
check "leaves out Alloy and Caddy" \
  test "$(FILONE_HOST_CADDY=true definition_services true)" = openbao
new_case "stopped_services, a machine whose host ships its telemetry and runs Caddy"
printf '%s\n' "$compose_json" >"$STUB_STATE/compose.json"
check "reports OpenBao missing and none of Alloy, Caddy and Postgres" \
  test "$(FILONE_HOST_CADDY=true FILONE_NODE_DIR=nodes/test stopped_services platform)" = "openbao missing"

new_case "publish_node_status, on a machine that has deployed nothing"
(
  FILONE_NODE=test/zone-1 STAGE=test FILONE_MACHINE=b
  FILONE_STATE_DIR="$CASE/state-dir" FILONE_REVISIONS_DIR="$CASE/state-dir/revisions"
  "$REAL_MKDIR" -p "$FILONE_REVISIONS_DIR"
  piri_containers() { :; }
  publish_node_status
)
check "names the node, the stage and the machine" \
  test "$(jq -c 'del(.published_at)' "$CASE/state-dir/filone-node-status.json")" \
  = '{"node":"test/zone-1","stage":"test","machine":"b","projects":{},"images":{"ingot":null}}'

# create_volume_dirs on the control volume, reading the given bind source, in
# which @CONTROL@ stands for the case's control directory and @PROJECT@ for the
# project directory Compose puts in front of a source it takes for relative.
volume_case() { # volume_case <description> <source>
  new_case "create_volume_dirs, $1"
  echo "$CONTROL" >>"$STUB_STATE/mounts"
  local source="${2//@CONTROL@/$CONTROL}"
  source="${source//@PROJECT@/$PWD/nodes/test/platform}"
  jq -n --arg source "$source" \
    '{services: {openbao: {volumes: [{type: "bind", source: $source, target: "/openbao/file"}]}}}' \
    >"$STUB_STATE/compose.json"
  status=0
  (
    FILONE_NODE=test FILONE_NODE_DIR=nodes/test FILONE_CONTROL_DIR="$CONTROL"
    FILONE_DATA_DIR="$CASE/data"
    create_volume_dirs platform
  ) 2>"$CASE/stderr" || status=$?
}
# shellcheck disable=SC2016 # literal text for the case, expanded by it
volume_case "a source under \${FILONE_CONTROL_DIR}" '${FILONE_CONTROL_DIR}/alloy'
check "creates it at the path the variable names" test -d "$CONTROL/alloy"
# shellcheck disable=SC2016 # literal text for the case, expanded by it
volume_case "a source under \${FILONE_CONTROL_DIR} behind the project directory" \
  '@PROJECT@/${FILONE_CONTROL_DIR}/caddy/config'
check "creates it at the path the variable names" test -d "$CONTROL/caddy/config"
# shellcheck disable=SC2016 # literal text for the case, expanded by it
volume_case "a source under \$FILONE_CONTROL_DIR" '$FILONE_CONTROL_DIR/bao-new'
check "creates it" test -d "$CONTROL/bao-new"
volume_case "a literal source" @CONTROL@/literal
check "creates it" test -d "$CONTROL/literal"
# shellcheck disable=SC2016 # literal text for the case, expanded by it
volume_case "a source naming another variable" '${SOMEWHERE}/alloy'
# shellcheck disable=SC2016 # literal text for the case, expanded by it
check "refuses, naming it" eval '[ "$status" -ne 0 ] && said "names SOMEWHERE"'

# piri_data_dir for piri-0, reading the given bind source, in which @PROJECT@
# stands for the project directory Compose puts in front of a source it takes
# for relative. Prints into $dir.
data_dir_case() { # data_dir_case <description> <source>
  new_case "piri_data_dir, $1"
  jq -n --arg source "${2//@PROJECT@/$PWD/nodes/test/apps}" \
    '{services: {"piri-0": {volumes: [{type: "bind", source: $source, target: "/data/piri"}]}}}' \
    >"$STUB_STATE/compose.json"
  status=0
  dir="$(
    FILONE_NODE=test FILONE_NODE_DIR=nodes/test FILONE_CONTROL_DIR=/mnt/any/control
    FILONE_DATA_DIR=/mnt/any/data
    piri_data_dir piri-0 2>"$CASE/stderr"
  )" || status=$?
}
# shellcheck disable=SC2016 # literal text for the case, expanded by it
data_dir_case "a source under \${FILONE_DATA_DIR}" '${FILONE_DATA_DIR}/piri-0'
check "returns the path under this machine's data directory" test "$dir" = /mnt/any/data/piri-0
# shellcheck disable=SC2016 # literal text for the case, expanded by it
data_dir_case "a source under \${FILONE_DATA_DIR} behind the project directory" \
  '@PROJECT@/${FILONE_DATA_DIR}/piri-0'
check "returns the path under this machine's data directory" test "$dir" = /mnt/any/data/piri-0
data_dir_case "a literal source" /mnt/other/piri/piri-0
check "returns it unchanged" test "$dir" = /mnt/other/piri/piri-0
# shellcheck disable=SC2016 # literal text for the case, expanded by it
data_dir_case "a source naming another variable" '${SOMEWHERE}/piri-0'
# shellcheck disable=SC2016 # literal text for the case, expanded by it
check "refuses, naming it" eval '[ "$status" -ne 0 ] && said "names SOMEWHERE"'

echo "==> the OpenBao peer link"

# A node with machines a, b and c: a and b on the link, c not, and b's
# address set twice, as an edit that appends a line leaves it.
peer_node() {
  NODE_DIR="$CASE/node"
  "$REAL_MKDIR" -p "$NODE_DIR/machines/a" "$NODE_DIR/machines/b" "$NODE_DIR/machines/c"
  printf '%s\n' OPENBAO_ADDRESS=192.0.2.10 >"$NODE_DIR/machines/a/machine.env"
  printf '%s\n' OPENBAO_ADDRESS=198.51.100.1 OPENBAO_ADDRESS=198.51.100.20 \
    >"$NODE_DIR/machines/b/machine.env"
  printf '%s\n' OPENBAO_NODE_ID=c >"$NODE_DIR/machines/c/machine.env"
}

new_case "machine_setting"
peer_node
check "reads the last line for the setting" \
  test "$(machine_setting "$NODE_DIR" b OPENBAO_ADDRESS)" = 198.51.100.20
check "prints nothing for a setting the file lacks" \
  test -z "$(machine_setting "$NODE_DIR" c OPENBAO_ADDRESS)"
check "prints nothing for a machine the node lacks" \
  test -z "$(machine_setting "$NODE_DIR" d OPENBAO_ADDRESS)"

new_case "openbao_peers"
peer_node
check "lists the other machines on the link" test "$(openbao_peers "$NODE_DIR" a)" = "b 198.51.100.20"
check "lists them for a machine off the link too" \
  test "$(openbao_peers "$NODE_DIR" c)" = "$(printf '%s\n' "a 192.0.2.10" "b 198.51.100.20")"
"$REAL_MKDIR" -p "$CASE/plain"
check "lists nothing on a node without machines" test -z "$(openbao_peers "$CASE/plain" a)"

# require_openbao_peer_link_ready on machine a with the given files in its TLS
# directory, and a firewall script that says the table is loaded when the file
# table-loaded is in the stub state.
peer_ready() { # peer_ready <file>...
  local file
  "$REAL_MKDIR" -p "$CONTROL/openbao-tls" "$CASE/checkout/scripts/host"
  for file in "$@"; do echo pem >"$CONTROL/openbao-tls/$file"; done
  # shellcheck disable=SC2016 # expanded by the stub, not here
  printf '#!/usr/bin/env bash
[ "$1" = loaded ] && [ -e "%s" ]
' "$STUB_STATE/table-loaded" \
    >"$CASE/checkout/scripts/host/openbao-firewall.sh"
  "$REAL_CHMOD" +x "$CASE/checkout/scripts/host/openbao-firewall.sh"
  run env_peer_ready
}
env_peer_ready() {
  FILONE_MACHINE=a FILONE_MACHINE_DIR="$CASE/node/machines/a" OPENBAO_ADDRESS=192.0.2.10 \
    FILONE_CHECKOUT="$CASE/checkout" require_openbao_peer_link_ready
}

new_case "require_openbao_peer_link_ready, off the link"
run require_openbao_peer_link_ready
check "passes" test "$status" -eq 0

# description | files in the TLS directory | table loaded | what the refusal says, or nothing
while IFS='|' read -r description files loaded refused; do
  new_case "require_openbao_peer_link_ready, $description"
  [ "$loaded" != yes ] || touch "$STUB_STATE/table-loaded"
  # shellcheck disable=SC2086 # one file name per word
  peer_ready $files
  if [ -z "$refused" ]; then
    check "passes" test "$status" -eq 0
  else
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, saying '$refused'" eval '[ "$status" -ne 0 ] && said "$refused"'
  fi
done <<'CASES'
ready|openbao.key openbao.crt peers.crt|yes|
no key|openbao.crt peers.crt|yes|Run openbao-peer-cert.sh init
no certificate|openbao.key peers.crt|yes|Run openbao-peer-cert.sh init
no peers.crt|openbao.key openbao.crt|yes|Run openbao-peer-cert.sh install
no firewall table|openbao.key openbao.crt peers.crt|no|Run openbao-firewall.sh
CASES

new_case "start_openbao on the peer link without its key"
peer_ready openbao.crt peers.crt
touch "$STUB_STATE/table-loaded"
status=0
(
  # Stubs for what start_openbao calls around the check under test.
  # shellcheck disable=SC2329 # invoked by start_openbao
  write_openbao_env() { :; }
  # shellcheck disable=SC2329
  compose_platform() { echo "compose $*" >>"$STUB_STATE/calls"; }
  # shellcheck disable=SC2329
  wait_for_bao() { :; }
  FILONE_CONTROL_DIR="$CONTROL"
  FILONE_MACHINE=a FILONE_MACHINE_DIR="$CASE/node/machines/a" OPENBAO_ADDRESS=192.0.2.10 \
    FILONE_CHECKOUT="$CASE/checkout" start_openbao
) 2>"$CASE/stderr" || status=$?
# shellcheck disable=SC2016 # expanded by eval
check "refuses, saying 'Run openbao-peer-cert.sh init'" eval '[ "$status" -ne 0 ] && said "Run openbao-peer-cert.sh init"'
check "before it starts OpenBao" not_called "^compose "

echo "==> the state directory's mount"

# description | FILONE_STATE_DIR_IS_MOUNT, or - to leave it unset | the state
# directory: mount, plain or absent | what the refusal says, or - for a pass
while IFS='|' read -r description setting state_dir refused; do
  new_case "require_state_mount, $description"
  if [ "$setting" = - ]; then
    unset FILONE_STATE_DIR_IS_MOUNT
  else
    # SC2034: read by require_state_mount.
    # shellcheck disable=SC2034
    FILONE_STATE_DIR_IS_MOUNT="$setting"
  fi
  FILONE_STATE_DIR="$CONTROL/state"
  case "$state_dir" in
    mount)
      "$REAL_MKDIR" "$FILONE_STATE_DIR"
      echo "$FILONE_STATE_DIR" >>"$STUB_STATE/mounts"
      ;;
    plain) "$REAL_MKDIR" "$FILONE_STATE_DIR" ;;
  esac
  run require_state_mount
  if [ "$refused" = - ]; then
    check "passes" test "$status" -eq 0
  else
    # shellcheck disable=SC2016 # expanded by eval
    check "refuses, saying '$refused'" eval '[ "$status" -ne 0 ] && said "$refused"'
  fi
done <<'CASES'
required, state directory a mount point|true|mount|-
required, state directory on the control directory's filesystem|true|plain|is not a mount point
required, state directory missing|true|absent|is not a mount point
not required, state directory on the control directory's filesystem|false|plain|-
left out, state directory missing|-|absent|-
empty|||must be true or false
not true or false|yes|mount|must be true or false
CASES
unset FILONE_STATE_DIR_IS_MOUNT FILONE_STATE_DIR

current="filone_init"
# shellcheck disable=SC2016 # the literal line grep looks for
check "checks the state directory's mount before it creates the directory" \
  test "$(grep -nx '  require_state_mount' "$SCRIPTS/lib.sh" | cut -d: -f1)" \
  -lt "$(grep -n '^  mkdir -p "\$FILONE_STATE_DIR"' "$SCRIPTS/lib.sh" | cut -d: -f1)"

# Compose interpolates FILONE_MACHINE into Alloy's environment, and compose
# sees only exported variables and its env files, not node.conf.
# shellcheck disable=SC2016 # the literal lines grep looks for
check "exports FILONE_MACHINE after it reads node.conf" \
  test "$(grep -nx '  \. /etc/fil-one/node.conf' "$SCRIPTS/lib.sh" | cut -d: -f1)" \
  -lt "$(grep -nx '  export FILONE_MACHINE' "$SCRIPTS/lib.sh" | cut -d: -f1)"

echo "==> the filone_machine label"

# Every Alloy that runs in compose labels both writers with the machine, and
# its compose.yml refuses to start it without FILONE_MACHINE: sys.env gives ""
# for an unset variable, and Alloy then drops the label without a word.
for config in "$NODES"/*/*/platform/config/alloy/config.alloy; do
  node="${config#"$NODES/"}"
  node="${node%/platform/*}"
  new_case "$node's Alloy"
  check "both writers label filone_machine from FILONE_MACHINE" \
    test "$(grep -c '^[[:space:]]*filone_machine = sys.env("FILONE_MACHINE"),$' "$config")" -eq 2
  # shellcheck disable=SC2016 # the literal guard grep looks for
  check "compose.yml refuses to start it without FILONE_MACHINE" \
    grep -qF -- '- FILONE_MACHINE=${FILONE_MACHINE:?' "$NODES/$node/platform/compose.yml"
done

echo "==> node.env placeholders"

# Each require_configured line in the deploy scripts, run against each node's
# node.env. Every node passes every one now; a node that commits a placeholder
# again is checked with refuse, and the values it has set named after it.
refusals="$(grep -hE '^ *require_configured ' "$SCRIPTS/deploy-apps.sh" "$SCRIPTS/deploy-platform.sh" |
  sed 's/^ *//')"
check_placeholders() { # check_placeholders <node> pass|refuse [name that passes...]
  local node="$1" default="$2" line result want name
  shift 2
  current="$node"
  while read -r line; do
    want="$default"
    for name in "$@"; do
      [[ "$line" != "require_configured $name "* ]] || want=pass
    done
    # deploy-platform.sh checks the Grafana values only on a node that ships
    # its own telemetry, which staging does not.
    if [[ "$line" == *GRAFANA_* ]] && ! grep -q '^GRAFANA_LOGS_URL=' "$NODES/$node/node.env"; then
      continue
    fi
    result=pass
    # shellcheck disable=SC1090
    (set -a; . "$NODES/$node/node.env"; set +a; FILONE_NODE_DIR="$NODES/$node"; eval "$line") \
      2>/dev/null || result=refuse
    check "${line#require_configured }: $want" test "$result" = "$want"
  done <<<"$refusals"
}
check_placeholders staging/eu-central-3 pass
check_placeholders prod/us-east-2 pass

# No committed node.env holds a placeholder, so each line is also run with its
# value set to the placeholder it names.
current="a value left at its placeholder"
while read -r _ name placeholder; do
  result=pass
  (FILONE_NODE_DIR="$NODES/staging/eu-central-3"; printf -v "$name" '%s' "$placeholder"; require_configured "$name" "$placeholder") \
    2>/dev/null || result=refuse
  check "$name $placeholder: refuse" test "$result" = refuse
done <<<"$refusals"

current="piri_did"
# piri_did <suffix> <url> <service>: the DID of a service, in a subshell since
# die exits.
piri_did_of() {
  (
    FILONE_NODE="test-node"
    PIRI_HOSTNAME_SUFFIX="$1" PIRI_PUBLIC_URL="$2"
    piri_did "$3"
  ) 2>/dev/null
}
check "a Piri named by the hostname suffix" \
  test "$(piri_did_of eu-central-3.staging.example.com '' piri-1)" = did:web:piri-1.eu-central-3.staging.example.com
check "a single Piri with its own public URL" \
  test "$(piri_did_of '' https://piri.example.com piri)" = did:web:piri.example.com
check "a trailing slash is not part of the DID" \
  test "$(piri_did_of '' https://piri.example.com/ piri)" = did:web:piri.example.com
check "the host is lower case" \
  test "$(piri_did_of '' https://Piri.Example.com piri)" = did:web:piri.example.com
check "a port is percent-encoded" \
  test "$(piri_did_of '' https://piri.example.com:8443 piri)" = did:web:piri.example.com%3A8443
check "the default port is left out" \
  test "$(piri_did_of '' https://piri.example.com:443 piri)" = did:web:piri.example.com
for url in http://piri.example.com https://piri.example.com/piri 'https://piri.example.com?x=1' https://user@piri.example.com https://; do
  result=pass
  piri_did_of '' "$url" piri >/dev/null || result=refuse
  check "$url: refuse" test "$result" = refuse
done

current="piri_failure_domain"
# piri_failure_domain_of <service> [NAME=value...]: its path, in a subshell
# since die exits.
piri_failure_domain_of() {
  (
    FILONE_NODE="test-node"
    unset PIRI_3_FAILURE_DOMAIN
    for assignment in "${@:2}"; do printf -v "${assignment%%=*}" '%s' "${assignment#*=}"; done
    piri_failure_domain "$1"
  ) 2>/dev/null
}
check "the path node.env declares for that Piri" \
  test "$(piri_failure_domain_of piri-3 PIRI_3_FAILURE_DOMAIN=any-region,any-site,piri-3,any-disk \
    PIRI_4_FAILURE_DOMAIN=any-region,any-site,piri-4,any-disk)" = any-region,any-site,piri-3,any-disk
check "nothing for a Piri without one" \
  test -z "$(piri_failure_domain_of piri-3 PIRI_4_FAILURE_DOMAIN=any-region,any-site,piri-4,any-disk)"
# Each is not four non-empty fields, or still the committed placeholder.
for path in any-region,any-site,piri-3 any-region,any-site,piri-3,any-disk,extra \
  any-region,,piri-3,any-disk 'any-region,any site,piri-3,any-disk'; do
  result=pass
  piri_failure_domain_of piri-3 "PIRI_3_FAILURE_DOMAIN=$path" >/dev/null || result=refuse
  check "$path: refuse" test "$result" = refuse
done

echo "==> the import service"

# Each case runs in a subshell with the node's node.env loaded, as filone_init
# loads it, and the node directory copied so versions.env can be edited.
import_case() { # import_case <name>
  new_case "$1"
  "$REAL_CP" -R "$NODES/prod/us-east-2" "$CASE/node"
}
placeholders() { # placeholders [NAME=value...]: what import_service_placeholders prints
  # shellcheck disable=SC1091
  (set -a; . "$CASE/node/node.env"; set +a; FILONE_NODE_DIR="$CASE/node"
    for assignment in "$@"; do export "${assignment?}"; done
    import_service_placeholders)
}
configured=(IMPORT_SERVICE_ALLOWED_CLIENTS=box-1 IMPORT_SERVICE_LEASE_HOLDER=site-a
  IMPORT_SERVICE_S3_BUCKET=packs IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=00ff)
has_line() { grep -qxF -- "$1" <<<"$2"; }
lacks_line() { ! has_line "$@"; }
pin_image() { # pin_image <reference>
  grep -v '^IMPORT_SERVICE_IMAGE=' "$CASE/node/apps/versions.env" >"$CASE/versions.env"
  echo "IMPORT_SERVICE_IMAGE=$1" >>"$CASE/versions.env"
  "$REAL_MV" "$CASE/versions.env" "$CASE/node/apps/versions.env"
}

import_case "prod/us-east-2 as committed"
check "names nothing" test -z "$(placeholders)"

import_case "every setting and the pin filled"
pin_image "registry.example/import:v1@sha256:$(printf '%064d' 0)"
check "names nothing" test -z "$(placeholders "${configured[@]}")"

import_case "one setting left"
pin_image "registry.example/import:v1@sha256:$(printf '%064d' 0)"
check "names it" test "$(placeholders "${configured[@]}" IMPORT_SERVICE_LEASE_HOLDER=PLACEHOLDER)" = \
  IMPORT_SERVICE_LEASE_HOLDER
check "names an empty one too" test "$(placeholders "${configured[@]}" IMPORT_SERVICE_S3_BUCKET=)" = \
  IMPORT_SERVICE_S3_BUCKET

import_case "pin left"
pin_image PLACEHOLDER
check "names the image" test "$(placeholders "${configured[@]}")" = IMPORT_SERVICE_IMAGE

# The deploy that waits on Piri and Ingot leaves the service to deploy-import.sh.
if command -v docker >/dev/null && docker compose version >/dev/null 2>&1; then
  import_case "the apps deploy's services"
  core="$(FILONE_NODE_DIR="$CASE/node" FILONE_NODE=prod/us-east-2 apps_core_services)"
  check "leave the import service out" lacks_line import-service "$core"
  check "leave its load balancer out" lacks_line import-lb "$core"
  check "leave its PgBouncer out" lacks_line import-pgbouncer "$core"
  check "keep Ingot" has_line ingot "$core"
  check "keep the Piri" has_line piri-0 "$core"
else
  echo "  skip the apps deploy's services: no docker compose here"
fi

# deploy-import.sh's address, password file, DSN and recovery key checks. Documentation
# networks and made-up values only.
new_case "the import service's address on the filone network"
check "is the last usable address of a /16" \
  test "$(import_service_address 172.18.0.0/16)" = 172.18.255.254
check "is the last usable address of a /30" \
  test "$(import_service_address 192.0.2.0/30)" = 192.0.2.2
check "refuses a network with no room" eval '! import_service_address 192.0.2.0/31 2>/dev/null'
check "refuses an IPv6 network" eval '! import_service_address 2001:db8::/64 2>/dev/null'
check "refuses something that is no network" eval '! import_service_address filone 2>/dev/null'

new_case "the compat network's fixed addresses"
check "gives the server the last usable address and PgBouncer the one below" \
  test "$(compat_addresses 10.9.0.0/24 | paste -sd ' ')" = '10.9.0.254 10.9.0.253'
check "refuses a network too small for both and a gateway" eval '! compat_addresses 192.0.2.0/30 2>/dev/null'
check "refuses an IPv6 network" eval '! compat_addresses 2001:db8::/64 2>/dev/null'
check "refuses the placeholder" eval '! compat_addresses PLACEHOLDER 2>/dev/null'

new_case "the ledger's password file line"
check "matches any host, port, database and user" \
  test "$(import_pgpass_line 'plain')" = '*:*:*:*:plain'
check "escapes a colon and a backslash" \
  test "$(import_pgpass_line 'a:b\c')" = '*:*:*:*:a\:b\\c'

new_case "a ledger DSN carrying a password"
for dsn in 'host=db.example dbname=ledger password=x' 'host=db.example PASSWORD=x' \
  'postgresql://import:x@db.example/ledger' 'postgresql://db.example/ledger?password=x'; do
  check "is refused: $dsn" ledger_dsn_has_password "$dsn"
done
for dsn in 'host=db.example dbname=ledger user=import' 'postgresql://import@db.example/ledger' \
  'postgresql://import@db.example:5432/ledger' 'postgresql://db.example:5432/ledger'; do
  check "is accepted without one: $dsn" eval "! ledger_dsn_has_password '$dsn'"
done

new_case "the import service's recovery public key"
for key in 00ff 00FFab; do
  check "is accepted: $key" import_recovery_key_is_hex "$key"
done
for key in '' 0ff 00f 00fg '00 ff' 0x00ff; do
  check "is refused: '$key'" eval "! import_recovery_key_is_hex '$key'"
done

new_case "the import service's replica count"
check "is nothing when empty, one process" test -z "$(import_service_replicas '')"
for count in 2 16; do
  check "is accepted: $count" test "$(import_service_replicas "$count")" = "$count"
done
for count in 0 1 17 02 x 2x ' 2'; do
  check "is refused: '$count'" eval "! import_service_replicas '$count' >/dev/null"
done

# The fields PgBouncer needs from the ledger's DSN, in keyword form. Made-up
# hosts and names only.
new_case "the ledger DSN's fields for PgBouncer"
dsn_fields() { ledger_dsn_fields "$1" 2>"$CASE/stderr"; }
has_field() { # has_field <dsn> <line>
  grep -qxF -- "$2" <<<"$(dsn_fields "$1")"
}
refused_naming() { # refused_naming <dsn> <text the message names>
  ! dsn_fields "$1" >/dev/null && grep -qF -- "$2" "$CASE/stderr"
}
dsn='host=db.example port=5433 dbname=ledger user=import sslmode=verify-full'
check "reads the host" has_field "$dsn" LEDGER_HOST=db.example
check "reads the port" has_field "$dsn" LEDGER_PORT=5433
check "reads the database" has_field "$dsn" LEDGER_DBNAME=ledger
check "reads the user" has_field "$dsn" LEDGER_USER=import
check "takes 5432 for a port it does not name" \
  has_field 'host=db.example dbname=ledger user=import sslmode=verify-full' LEDGER_PORT=5432
check "takes ten seconds for a connect timeout it does not name" \
  has_field "$dsn" LEDGER_CONNECT_TIMEOUT=10
check "reads a connect timeout" \
  has_field "$dsn connect_timeout=7" LEDGER_CONNECT_TIMEOUT=7
check "reads spaces around the equals sign as libpq does" \
  has_field 'host = db.example dbname= ledger user =import sslmode=verify-full' LEDGER_DBNAME=ledger
check "keeps libpq's keepalive defaults when it names none" \
  has_field "$dsn" LEDGER_TCP_KEEPALIVE=1
check "leaves the keepalive timings to the system when it names none" \
  has_field "$dsn" LEDGER_TCP_KEEPIDLE=0
keepalive_dsn="$dsn keepalives=1 keepalives_idle=60 keepalives_interval=15 keepalives_count=4"
check "maps keepalives" has_field "$keepalive_dsn" LEDGER_TCP_KEEPALIVE=1
check "maps keepalives_idle" has_field "$keepalive_dsn" LEDGER_TCP_KEEPIDLE=60
check "maps keepalives_interval" has_field "$keepalive_dsn" LEDGER_TCP_KEEPINTVL=15
check "maps keepalives_count" has_field "$keepalive_dsn" LEDGER_TCP_KEEPCNT=4
check "has no connect query without options" has_field "$dsn" LEDGER_CONNECT_QUERY=
check "turns options into a connect query, quoted for PgBouncer" \
  has_field "$dsn options=-cstatement_timeout=15s" \
  "LEDGER_CONNECT_QUERY=connect_query='SET statement_timeout = ''15s'''"
check "reads the --name=value form of options too" \
  has_field "$dsn options=--lock-timeout=5s" \
  "LEDGER_CONNECT_QUERY=connect_query='SET lock_timeout = ''5s'''"
check "keeps the application name" \
  has_field "$dsn application_name=import" LEDGER_APPLICATION_NAME=import
check "accepts a root certificate path, which PgBouncer replaces with its own" \
  has_field "$dsn sslrootcert=/etc/roots.pem" LEDGER_HOST=db.example
check "refuses sslmode require, which PgBouncer would tighten unasked" \
  refused_naming 'host=db.example dbname=ledger user=import sslmode=require' verify-full
check "refuses a DSN without sslmode" \
  refused_naming 'host=db.example dbname=ledger user=import' verify-full
check "refuses a keyword it does not map, naming it" \
  refused_naming "$dsn target_session_attrs=read-write" target_session_attrs
check "refuses a password keyword" refused_naming "$dsn password=x" password
check "refuses a URI" refused_naming 'postgresql://import@db.example/ledger' 'keyword form'
check "refuses a DSN without a user" \
  refused_naming 'host=db.example dbname=ledger sslmode=verify-full' user
check "refuses a DSN without a database" \
  refused_naming 'host=db.example user=import sslmode=verify-full' dbname
check "refuses several hosts" \
  refused_naming 'host=a.example,b.example dbname=ledger user=import sslmode=verify-full' host
check "refuses a port that is no number" refused_naming "$dsn port=x" port
check "refuses a connect timeout below one second" \
  refused_naming "$dsn connect_timeout=0" connect_timeout
check "refuses options it cannot turn into one SET" \
  refused_naming "$dsn options=-c" options
check "refuses a backslash, which libpq reads as an escape" \
  refused_naming 'host=db\.example dbname=ledger user=import sslmode=verify-full' backslash

# The fields compat-pgbouncer needs from the legacy account database's DSN.
# Made-up hosts and names only.
new_case "the account database DSN's fields for PgBouncer"
accounts_fields() { accounts_dsn_fields "$1" 2>"$CASE/stderr"; }
has_accounts_field() { grep -qxF -- "$2" <<<"$(accounts_fields "$1")"; }
accounts_refused_naming() { ! accounts_fields "$1" >/dev/null && grep -qF -- "$2" "$CASE/stderr"; }
check "reads the host" has_accounts_field 'host=db.example dbname=pandora' ACCOUNTS_HOST=db.example
check "reads the database" has_accounts_field 'host=db.example dbname=pandora' ACCOUNTS_DBNAME=pandora
check "takes 5432 for a port it does not name" \
  has_accounts_field 'host=db.example dbname=pandora' ACCOUNTS_PORT=5432
check "reads a port" has_accounts_field 'host=db.example port=5433 dbname=pandora' ACCOUNTS_PORT=5433
check "accepts sslmode disable" \
  has_accounts_field 'host=db.example dbname=pandora sslmode=disable' ACCOUNTS_HOST=db.example
check "refuses another sslmode, since the tunnel carries no TLS" \
  accounts_refused_naming 'host=db.example dbname=pandora sslmode=require' sslmode
check "refuses a password keyword" \
  accounts_refused_naming 'host=db.example dbname=pandora password=x' password
check "refuses a URI" accounts_refused_naming 'postgresql://db.example/pandora' 'keyword form'
check "refuses a DSN without a host" accounts_refused_naming 'dbname=pandora' host

new_case "the ledger DSN's fields, exported for the PgBouncer template"
check "exports each field" test "$(
  import_ledger_fields_export filone/import-service#ledger_dsn \
    'host=db.example dbname=ledger user=import sslmode=verify-full'
  echo "$LEDGER_HOST $LEDGER_DBNAME $LEDGER_USER $LEDGER_PORT [$LEDGER_CONNECT_QUERY]"
)" = 'db.example ledger import 5432 []'
check "stops on a refused DSN, naming the field" eval "! (import_ledger_fields_export \
  filone/import-service#ledger_dsn 'host=db.example' 2>'$CASE/stderr') &&
  grep -q 'filone/import-service#ledger_dsn' '$CASE/stderr'"

new_case "PgBouncer's pool"
check "is 45 server connections a replica, and twice that in clients" test "$(
  import_pgbouncer_pool_export 2
  echo "$IMPORT_PGBOUNCER_POOL $IMPORT_PGBOUNCER_CLIENTS"
)" = '90 180'

new_case "PgBouncer's auth file line"
check "quotes the user and password" \
  test "$(import_pgbouncer_auth_line import 'p w')" = '"import" "p w"'
check "doubles a double quote" \
  test "$(import_pgbouncer_auth_line 'a"b' 'c"d')" = '"a""b" "c""d"'

# The site secret file: the base64 OpenBao holds, which the service decodes
# itself, with the service's own refusals of anything that is not strict base64
# of exactly 32 bytes once surrounding whitespace is stripped. Made-up secrets
# only. Each case runs in a subshell, as die exits.
site_secret_case() { # site_secret_case <name>
  new_case "$1"
  SECRETS="$CASE/secrets"
  "$REAL_MKDIR" -p "$SECRETS"
}
write_site_secret() { # write_site_secret <base64>: import_site_secret_file's status
  site_status=0
  (FILONE_SECRETS_DIR="$SECRETS"
    import_site_secret_file filone/import-service#site_secret "$SECRETS/site-secret" "$1") \
    >"$CASE/stdout" 2>"$CASE/stderr" || site_status=$?
}
no_temp_left() { test -z "$(find "$SECRETS" -name '.write.*')"; }
says_nothing_of() { ! grep -qF -- "$1" "$CASE/stdout" "$CASE/stderr"; }
# The service's own check of a site secret file, as its image reads one: the
# 32 bytes, or a failure.
service_reads() { # service_reads <file>
  python3 -c '
import base64, sys
with open(sys.argv[1], "rb") as fobj:
    secret = base64.b64decode(fobj.read().strip(), validate=True)
sys.exit(len(secret) != 32)
' "$1"
}
refused_unwritten() { # refused_unwritten <value>: the checks every refusal passes
  check "is refused" test "$site_status" -ne 0
  check "names the field" grep -q 'filone/import-service#site_secret' "$CASE/stderr"
  check "does not print the value" says_nothing_of "$1"
  check "writes no file" test ! -e "$SECRETS/site-secret"
  check "leaves no temp file" no_temp_left
}
secret_a="$(printf 'a%.0s' $(seq 32) | base64)"
secret_b="$(printf 'b%.0s' $(seq 32) | base64)"

site_secret_case "a site secret, first written"
write_site_secret "$secret_a"
check "reports the change" test "$site_status" -eq 0
check "holds the base64 OpenBao holds, with a newline" \
  test "$(cat "$SECRETS/site-secret")" = "$secret_a" -a "$(tail -c 1 "$SECRETS/site-secret" | od -An -c | tr -d ' ')" = '\n'
check "is a file the service reads" service_reads "$SECRETS/site-secret"
check "is read-only to its owner alone" test -n "$(find "$SECRETS/site-secret" -perm 400)"
check "leaves no temp file" no_temp_left
write_site_secret "$secret_a"
check "reports no change when written again" test "$site_status" -eq 1
check "leaves no temp file then either" no_temp_left
write_site_secret "$secret_b"
check "reports a changed secret as a change" test "$site_status" -eq 0
check "holds the changed secret" test "$(cat "$SECRETS/site-secret")" = "$secret_b"

site_secret_case "a site secret with whitespace around the base64"
write_site_secret " $secret_a
"
check "is accepted" test "$site_status" -eq 0
check "is written without it" test "$(cat "$SECRETS/site-secret")" = "$secret_a"
write_site_secret "$secret_a"
check "is the same file as the value without it" test "$site_status" -eq 1

# A secret written as hex is valid base64 too, of 48 bytes, so it is refused
# rather than read as some other secret.
for length in 31 33 48; do
  site_secret_case "a site secret of $length bytes"
  value="$(printf 'c%.0s' $(seq "$length") | base64)"
  write_site_secret "$value"
  refused_unwritten "$value"
  check "says why" grep -q 'exactly 32 bytes' "$CASE/stderr"
done

site_secret_case "a site secret written as hex"
hex="$(printf 'e%.0s' $(seq 64))"
write_site_secret "$hex"
refused_unwritten "$hex"
check "says a hex secret decodes to 48 bytes" grep -q 'hex secret decodes' "$CASE/stderr"

site_secret_case "a site secret that is not base64"
write_site_secret 'not base64 at all!'
refused_unwritten 'not base64 at all!'
check "says why" grep -q 'not base64' "$CASE/stderr"

# Each of these decodes to 32 bytes with a lenient decoder, and the service's
# strict one refuses it.
site_secret_case "a site secret in URL-safe base64"
urlsafe="$(printf '\373%.0s' $(seq 32) | base64 | tr '+/' '-_')"
write_site_secret "$urlsafe"
refused_unwritten "$urlsafe"

site_secret_case "a site secret without its padding"
write_site_secret "${secret_a%=}"
refused_unwritten "${secret_a%=}"

site_secret_case "a site secret wrapped over two lines"
wrapped="${secret_a:0:20}
${secret_a:20}"
write_site_secret "$wrapped"
refused_unwritten "${secret_a:0:20}"

site_secret_case "a changed site secret, replacing the file the last deploy wrote"
write_site_secret "$secret_a"
STATE="$CASE/state-dir"
"$REAL_MKDIR" -p "$STATE"
echo recorded >"$STATE/apps-import-service.sha256"
site_status=0
(FILONE_SECRETS_DIR="$SECRETS" FILONE_STATE_DIR="$STATE" forget_hash_on_change apps-import-service \
  import_site_secret_file filone/import-service#site_secret "$SECRETS/site-secret" "$secret_b") ||
  site_status=$?
check "reports the change" test "$site_status" -eq 0
check "forgets the recorded hash, so the service is recreated" \
  test ! -e "$STATE/apps-import-service.sha256"

# A run that writes one changed secret and dies before the next leaves the
# recorded hash gone, so the retry, which reads that file as unchanged, still
# recreates the service. true and false stand in for a render that changed its
# file and one that did not: write_secret_file itself needs root to write the
# 0400 file it creates.
render_case() { # render_case <name> <command>: forget_hash_on_change's status
  new_case "$1"
  STATE="$CASE/state-dir"
  "$REAL_MKDIR" -p "$STATE"
  echo recorded >"$STATE/apps-import-service.sha256"
  render_status=0
  (FILONE_STATE_DIR="$STATE" forget_hash_on_change apps-import-service "$2") ||
    render_status=$?
}

render_case "a render that changes a file" true
check "reports the change" test "$render_status" -eq 0
check "forgets the recorded hash at once" test ! -e "$STATE/apps-import-service.sha256"

render_case "a render that changes nothing" false
check "reports no change" test "$render_status" -eq 1
check "keeps the recorded hash" test -e "$STATE/apps-import-service.sha256"

# A hash that cannot be removed, here through an rm that fails as it would on
# a read-only state directory, would leave a changed render looking unchanged.
# The call sits in an if, as it does inside mark, where errexit is off, so only
# an exit stops the run.
new_case "a render that changes a file, with the hash not removable"
STATE="$CASE/state-dir"
"$REAL_MKDIR" -p "$STATE"
echo recorded >"$STATE/apps-import-service.sha256"
render_status=0
(rm() { return 1; }
if FILONE_STATE_DIR="$STATE" forget_hash_on_change apps-import-service true; then :; fi
touch "$CASE/continued") 2>"$CASE/stderr" || render_status=$?
check "stops the run" test "$render_status" -ne 0
check "goes no further" test ! -e "$CASE/continued"
check "says why" grep -q 'could not forget' "$CASE/stderr"

# A docker stand-in for import_service_remove: inspect succeeds for a container
# named in $STUB_STATE/containers and otherwise answers as Docker does for a
# missing container, unless $STUB_STATE/docker-down makes it answer as a CLI
# that cannot reach the daemon. Every call is logged.
remove_service() {
  status=0
  (docker() {
    echo "docker $*" >>"$STUB_STATE/calls"
    if [ -e "$STUB_STATE/docker-down" ]; then
      echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock." >&2
      return 1
    fi
    case "$1" in
      inspect)
        grep -qxF "${*: -1}" "$STUB_STATE/containers" 2>/dev/null && return 0
        echo "Error: No such container: ${*: -1}" >&2
        return 1
        ;;
      rm) return 0 ;;
      *) return 1 ;;
    esac
  }
  import_service_remove filone-import-service) >"$CASE/stdout" 2>"$CASE/stderr" || status=$?
}

new_case "settings back to a placeholder, with the service running"
echo filone-import-service >"$STUB_STATE/containers"
remove_service
check "succeeds" test "$status" -eq 0
check "inspects it as a container" called '^docker inspect --type container filone-import-service$'
check "removes the container" called '^docker rm -f filone-import-service$'
check "does not claim it is running" eval "! grep -q 'still runs' '$CASE/stdout'"
check "says what it removes" grep -q 'removing filone-import-service' "$CASE/stdout"

new_case "settings back to a placeholder, with no container"
remove_service
check "succeeds" test "$status" -eq 0
check "removes nothing" not_called '^docker rm'

new_case "settings back to a placeholder, with the Docker daemon not answering"
touch "$STUB_STATE/docker-down"
remove_service
check "fails" test "$status" -ne 0
check "removes nothing" not_called '^docker rm'
check "says why" grep -q 'could not ask Docker' "$CASE/stderr"

# The replicas, found by their compose labels: $STUB_STATE/replicas lists the
# ids `docker ps` answers with.
remove_replicas() {
  status=0
  (docker() {
    echo "docker $*" >>"$STUB_STATE/calls"
    [ ! -e "$STUB_STATE/docker-down" ] || return 1
    case "$1" in
      ps) cat "$STUB_STATE/replicas" 2>/dev/null || true ;;
      rm) return 0 ;;
      *) return 1 ;;
    esac
  }
  import_service_remove_replicas) >"$CASE/stdout" 2>"$CASE/stderr" || status=$?
}

new_case "settings back to a placeholder, with two replicas running"
printf '%s\n' id-1 id-2 >"$STUB_STATE/replicas"
remove_replicas
check "succeeds" test "$status" -eq 0
check "finds them by the service's compose labels" \
  called '^docker ps -aq --filter label=com.docker.compose.project=filone-apps --filter label=com.docker.compose.service=import-service$'
check "removes the first" called '^docker rm -f id-1$'
check "removes the second" called '^docker rm -f id-2$'

new_case "settings back to a placeholder, with no replica"
remove_replicas
check "succeeds" test "$status" -eq 0
check "removes nothing" not_called '^docker rm'

new_case "settings back to a placeholder, replicas with the Docker daemon not answering"
touch "$STUB_STATE/docker-down"
remove_replicas
check "fails" test "$status" -ne 0
check "says why" grep -q 'could not list' "$CASE/stderr"

# container_exists tells a missing container from a daemon that did not answer.
exists_status() { # exists_status: container_exists's status under the stub above
  status=0
  (docker() {
    if [ -e "$STUB_STATE/docker-down" ]; then
      echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock." >&2
      return 1
    fi
    grep -qxF "${*: -1}" "$STUB_STATE/containers" 2>/dev/null && return 0
    echo "Error: No such container: ${*: -1}" >&2
    return 1
  }
  container_exists filone-import-service) 2>/dev/null || status=$?
}

new_case "container_exists"
exists_status
check "returns 1 for no such container" test "$status" -eq 1
echo filone-import-service >"$STUB_STATE/containers"
exists_status
check "returns 0 for a container" test "$status" -eq 0
touch "$STUB_STATE/docker-down"
exists_status
check "returns 2 when the daemon does not answer" test "$status" -eq 2

current="deploy-import.sh"
# shellcheck disable=SC2016 # the literal line deploy-import.sh holds
check "removes the service while a setting is a placeholder" \
  grep -qxF '  import_service_remove "$CONTAINER"' "$SCRIPTS/deploy-import.sh"
check "renders every secret through forget_hash_on_change" \
  test "$(grep -cE '^mark rendered (write_secret_file|render_template)' \
    "$SCRIPTS/deploy-import.sh")" -eq 0
# shellcheck disable=SC2016 # the literal line deploy-import.sh holds
check "defines render() through forget_hash_on_change" \
  grep -qxF 'render() { mark rendered forget_hash_on_change "$hash_name" "$@"; }' \
  "$SCRIPTS/deploy-import.sh"
check "defines render() once" \
  test "$(grep -cE '^render\(\)' "$SCRIPTS/deploy-import.sh")" -eq 1
check "renders all six files that way" \
  test "$(grep -cE '^render (write_secret_file|render_template) ' "$SCRIPTS/deploy-import.sh")" -eq 6
check "renders the site secret that way too" \
  test "$(grep -cE '^render import_site_secret_file ' "$SCRIPTS/deploy-import.sh")" -eq 1
# shellcheck disable=SC2016 # the literal line deploy-import.sh holds
check "renders the site secret before giving the files to the service's user" \
  test "$(grep -nE '^render import_site_secret_file ' "$SCRIPTS/deploy-import.sh" | cut -d: -f1)" \
    -lt "$(grep -nE '^chown "\$SERVICE_UID' "$SCRIPTS/deploy-import.sh" | cut -d: -f1)"
check "reads no key service login" \
  eval "! grep -qE 'keys_role_id|keys_secret_id|KEYS_ADDR' '$SCRIPTS/deploy-import.sh'"

current="the import service's compose definition"
IMPORT_COMPOSE="$NODES/prod/us-east-2/apps/compose.yml"
IMPORT_ENV_TEMPLATE="$NODES/prod/us-east-2/apps/templates/import-service.env.tpl"
check "points the service at the rendered site secret" \
  grep -qxF '      IST1_PACK_SITE_SECRET: /run/import/site-secret' "$IMPORT_COMPOSE"
check "sets no OpenBao key source, since the service takes exactly one" \
  eval "! grep -q 'IST1_PACK_OPENBAO_' '$IMPORT_COMPOSE' '$IMPORT_ENV_TEMPLATE'"
mounts_read_only() {
  grep -qF 'read_only: true' \
    < <(grep -A3 -F 'source: /run/fil-one/secrets/import-service' "$IMPORT_COMPOSE")
}
check "mounts the secrets directory read-only" mounts_read_only
check "points libpq at the RDS roots it mounts" \
  grep -qxF '      PGSSLROOTCERT: /etc/import-service/rds-us-east-2-bundle.pem' "$IMPORT_COMPOSE"
check "mounts the RDS roots read-only" \
  grep -qxF '      - ./config/import-service/rds-us-east-2-bundle.pem:/etc/import-service/rds-us-east-2-bundle.pem:ro' "$IMPORT_COMPOSE"
check "commits the RDS roots it mounts" \
  grep -q 'Amazon RDS us-east-2' <(openssl crl2pkcs7 -nocrl -certfile "$NODES/prod/us-east-2/apps/config/import-service/rds-us-east-2-bundle.pem" | openssl pkcs7 -print_certs -noout)

current="deploy-apps.sh"
# shellcheck disable=SC2016 # the literal line deploy-apps.sh holds
check "hands the import service to deploy-import.sh, outside its own success" \
  grep -qxF '"$SCRIPT_DIR/deploy-import.sh" || true' "$SCRIPTS/deploy-apps.sh"

echo "==> staging's move to PostgreSQL 18"

# The directory the guard watches, as lib.sh sets it, before the cases move it.
postgres_18_dir="$FILONE_POSTGRES_18_DIR"
staging_platform="$NODES/staging/eu-central-3/platform/compose.yml"
current="staging's compose.yml"
binds_watched_dir() {
  grep -qxF '        target: /var/lib/postgresql' \
    < <(grep -A1 -xF "        source: $postgres_18_dir" "$staging_platform")
}
check "binds Postgres from the directory the guard watches" binds_watched_dir

# Two Piris, Ingot and rag-embed, bound as staging's apps compose.yml binds
# them, under the case directory. Every app directory starts out empty, as
# reset-apps.sh leaves it, and Postgres 18's has no cluster.
postgres_18_case() { # postgres_18_case <description> <node>
  new_case "require_reset_for_postgres_18, $1"
  FILONE_NODE="$2"
  FILONE_NODE_DIR="$CASE/node"
  FILONE_POSTGRES_18_DIR="$CASE/postgresql"
  "$REAL_MKDIR" -p "$CASE/data/piri-0" "$CASE/data/piri-1" "$CASE/data/rag-embed" \
    "$CASE/ingot" "$FILONE_POSTGRES_18_DIR"
  cat >"$STUB_STATE/compose.json" <<JSON
{"services": {
  "piri-0": {"volumes": [
    {"type": "bind", "source": "/run/fil-one/secrets/piri-0.pem", "target": "/keys/piri.pem"},
    {"type": "bind", "source": "$CASE/data/piri-0", "target": "/data/piri"}]},
  "piri-1": {"volumes": [{"type": "bind", "source": "$CASE/data/piri-1", "target": "/data/piri"}]},
  "ingot": {"volumes": [
    {"type": "bind", "source": "/run/fil-one/secrets/ingot.pem", "target": "/keys/ingot.pem"},
    {"type": "bind", "source": "$CASE/ingot", "target": "/data"}]},
  "rag-embed": {"volumes": [{"type": "bind", "source": "$CASE/data/rag-embed", "target": "/data"}]}
}}
JSON
}
with_cluster() {
  "$REAL_MKDIR" -p "$FILONE_POSTGRES_18_DIR/18/docker"
  echo 18 >"$FILONE_POSTGRES_18_DIR/18/docker/PG_VERSION"
}

postgres_18_case "staging, apps reset" staging/eu-central-3
"$REAL_MKDIR" "$CASE/ingot/lost+found"
run require_reset_for_postgres_18
check "passes" test "$status" -eq 0
check "reads the apps' compose.yml" called "^docker compose --project-directory $CASE/node/apps "

postgres_18_case "staging, a Piri still holds data" staging/eu-central-3
touch "$CASE/data/piri-1/piri-config.toml"
run require_reset_for_postgres_18
check "refuses" test "$status" -ne 0
check "names that Piri's directory" said "$CASE/data/piri-1"
check "names no empty one" eval "! said '$CASE/data/piri-0'"
check "says nothing was changed" said "Nothing was changed"
check "points at the runbook" said "Move staging's Postgres to PostgreSQL 18"

postgres_18_case "staging, a Piri under \${FILONE_DATA_DIR} still holds data" staging/eu-central-3
sed -i.bak "s|\"$CASE/data/piri|\"\${FILONE_DATA_DIR}/piri|" "$STUB_STATE/compose.json"
touch "$CASE/data/piri-1/piri-config.toml"
FILONE_DATA_DIR="$CASE/data" run require_reset_for_postgres_18
check "names that Piri's directory" said "$CASE/data/piri-1"
check "names no empty one" eval "! said '$CASE/data/piri-0'"
check "calls none missing" eval "! said '(missing)'"

postgres_18_case "staging, Ingot still holds data" staging/eu-central-3
"$REAL_MKDIR" "$CASE/ingot/segments"
run require_reset_for_postgres_18
check "refuses" test "$status" -ne 0
check "names Ingot's directory" said "$CASE/ingot"

postgres_18_case "staging, a cluster directory with an empty PG_VERSION" staging/eu-central-3
"$REAL_MKDIR" -p "$FILONE_POSTGRES_18_DIR/18/docker"
touch "$FILONE_POSTGRES_18_DIR/18/docker/PG_VERSION" "$CASE/ingot/catalog.db"
run require_reset_for_postgres_18
check "refuses, as for no cluster" test "$status" -ne 0

postgres_18_case "staging, only rag-embed holds data" staging/eu-central-3
touch "$CASE/data/rag-embed/model.safetensors"
run require_reset_for_postgres_18
check "passes, since it is not an app with state in Postgres" test "$status" -eq 0

postgres_18_case "staging, a Piri's directory is missing" staging/eu-central-3
rmdir "$CASE/data/piri-1"
run require_reset_for_postgres_18
check "refuses, since it cannot tell" test "$status" -ne 0
check "names it as missing" said "$CASE/data/piri-1 (missing)"

postgres_18_case "staging, the apps' compose.yml unreadable" staging/eu-central-3
rm "$STUB_STATE/compose.json"
run require_reset_for_postgres_18
check "refuses" test "$status" -ne 0
check "says it could not read it" said "could not read nodes/staging/eu-central-3/apps/compose.yml"

postgres_18_case "staging, a compose.yml with no app data directory" staging/eu-central-3
echo '{"services": {"rag-embed": {}}}' >"$STUB_STATE/compose.json"
run require_reset_for_postgres_18
check "refuses" test "$status" -ne 0
check "says so" said "names no app data directory"

postgres_18_case "staging, after the move" staging/eu-central-3
with_cluster
echo "$FILONE_POSTGRES_18_DIR" >"$STUB_STATE/postgres-mounts"
touch "$CASE/data/piri-0/piri-config.toml" "$CASE/ingot/catalog.db"
run require_reset_for_postgres_18
check "passes" test "$status" -eq 0
check "does not read the apps' compose.yml" not_called "^docker compose "

postgres_18_case "staging, after the move, Postgres's container removed" staging/eu-central-3
with_cluster
touch "$CASE/data/piri-0/piri-config.toml"
run require_reset_for_postgres_18
check "passes" test "$status" -eq 0

postgres_18_case "staging, a rollback left the new cluster behind" staging/eu-central-3
with_cluster
echo /var/lib/fil-one/postgres >"$STUB_STATE/postgres-mounts"
touch "$CASE/data/piri-0/piri-config.toml"
run require_reset_for_postgres_18
check "refuses while the Alpine cluster runs" test "$status" -ne 0
check "names that Piri's directory" said "$CASE/data/piri-0"

postgres_18_case "staging, a rollback left the new cluster behind, apps reset" staging/eu-central-3
with_cluster
echo /var/lib/fil-one/postgres >"$STUB_STATE/postgres-mounts"
run require_reset_for_postgres_18
check "passes" test "$status" -eq 0

postgres_18_case "staging, after the move, Docker not answering" staging/eu-central-3
with_cluster
touch "$STUB_STATE/docker-down"
run require_reset_for_postgres_18
check "refuses" test "$status" -ne 0
check "says Docker did not answer" said "could not ask Docker whether filone-platform-postgres-1 exists"

postgres_18_case "prod/us-east-2" prod/us-east-2
touch "$CASE/data/piri-0/piri-config.toml" "$CASE/ingot/catalog.db"
run require_reset_for_postgres_18
check "passes" test "$status" -eq 0
check "reads nothing" not_called "^docker "
FILONE_POSTGRES_18_DIR="$postgres_18_dir"
unset FILONE_NODE FILONE_NODE_DIR

current="deploy-platform.sh"
# shellcheck disable=SC2016 # the literal lines grep looks for
check "asks before anything it starts or stops" \
  test "$(grep -nx 'require_reset_for_postgres_18' "$SCRIPTS/deploy-platform.sh" | cut -d: -f1)" \
  -lt "$(grep -nx 'create_volume_dirs platform' "$SCRIPTS/deploy-platform.sh" | cut -d: -f1)"

echo "==> the public status document"

new_case "a node that deployed apps and the compatibility server"
"$REAL_MKDIR" -p "$CASE/revisions" "$CASE/state/deploys"
echo aaaa >"$CASE/revisions/apps"
echo cccc >"$CASE/revisions/compat"
status=0
(FILONE_REVISIONS_DIR="$CASE/revisions" FILONE_STATE_DIR="$CASE/state" \
  FILONE_NODE=prod/us-east-2 STAGE=prod
  piri_containers() { :; }
  docker() { return 1; }
  publish_node_status) 2>"$CASE/stderr" || status=$?
check "succeeds" test "$status" -eq 0
check "lists apps" \
  test "$(jq -r '.projects.apps.revision' "$CASE/state/filone-node-status.json")" = aaaa
check "leaves compat out" \
  test "$(jq -r '.projects | has("compat")' "$CASE/state/filone-node-status.json")" = false

# Docker starts Postgres after a boot, before any script runs, so systemd makes
# the directory of its socket.
for script in "$SCRIPTS"/bootstrap-*.sh; do
  current="$(basename "$script")"
  check "makes the directory of Postgres's socket at each boot, for Postgres alone" \
    grep -qx 'd /run/fil-one/postgres 0700 999 999 -' "$script"
done

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
