#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-staging-eu-central-3-b.sh, run from any
# machine with bash 4.4 or later and git:
#
#   scripts/host/tests/bootstrap-staging-eu-central-3-b.test.sh
#
# Covers a first run, which installs Docker and writes FilOne's paths, network,
# node.conf and units; a second run, which changes nothing; and every check
# section 1 makes, each of which stops the run before anything changes.
#
# Each case copies the script, lib.sh and lib/ into a git checkout under the
# case's own root directory, with /etc, /run, /mnt, /opt and /boot moved under
# that root. Stub id, mountpoint, findmnt, uname, docker, apt-get, curl, gpg,
# dpkg, systemctl, jq and nft commands come first on PATH. They answer from
# files in the case's state directory and append every call to a log. The
# docker stub exists only once Docker is installed: apt-get installing
# docker-ce puts it there.
#
# shellcheck disable=SC2016 # the stubs' bodies expand when the stubs run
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
# The real path, which is what git prints for the checkout.
WORK="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/bootstrap-b-test.XXXXXX")" && pwd -P)"
trap 'rm -rf "$WORK"' EXIT

KEY_FINGERPRINT=9DC858229FC7DD38854AE2D88D81803C0EBFCD88
KERNEL=6.8.0-149-generic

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

# The run's PATH holds the stubs and links to the tools it needs, and nothing
# else, so a Docker installed on this machine cannot answer for the stub.
BIN="$WORK/bin"
TOOLS="$WORK/tools"
mkdir -p "$BIN" "$TOOLS"
for tool in bash env git sed find sort tail cmp cat install rm awk grep dirname readlink ln \
  basename chmod mkdir tr cp cksum; do
  ln -s "$(command -v "$tool")" "$TOOLS/$tool"
done
# mktemp with no template, in the case's own temporary directory.
REAL_MKTEMP="$(command -v mktemp)"
printf '#!/usr/bin/env bash
[ "$#" -gt 0 ] || set -- "$TMPDIR/tmp.XXXXXX"
exec %q "$@"
' \
  "$REAL_MKTEMP" >"$TOOLS/mktemp"
chmod +x "$TOOLS/mktemp"
# The real install, without the ownership a test run cannot set.
REAL_INSTALL="$(command -v install)"
rm "$TOOLS/install"
cat >"$TOOLS/install" <<STUB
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
chmod +x "$TOOLS/install"
stub() { # stub <name> <body>
  printf '#!/usr/bin/env bash\necho "%s $*" >>"$STUB_STATE/calls"\n%s\n' "$1" "$2" >"$BIN/$1"
  chmod +x "$BIN/$1"
}
stub id 'echo "${STUB_UID:-0}"'
stub mountpoint '[ ! -e "$STUB_STATE/not-mounted" ]'
stub findmnt '[ ! -e "$STUB_STATE/not-in-fstab" ]'
stub uname "echo $KERNEL"
stub dpkg 'echo amd64'
stub systemctl ':'
stub jq ':'
stub nft ':'
stub curl 'while [ "$#" -gt 0 ]; do [ "$1" = -o ] && { echo key >"$2"; break; }; shift; done'
stub gpg "echo \"fpr:::::::::\$(cat \"\$STUB_STATE/fingerprint\" 2>/dev/null || echo $KEY_FINGERPRINT):\""
# Installing docker-ce puts the docker stub on the case's PATH.
stub apt-get '[[ " $* " != *" docker-ce "* ]] || cp "$STUB_STATE/../docker" "$STUB_STATE/bin/docker"'

# The docker stub, copied into a case's own bin directory while Docker is
# installed. The filone network exists while network exists, with the subnet
# in network, and compose-version holds what `docker compose version` prints.
DOCKER_STUB="$WORK/docker"
cat >"$DOCKER_STUB" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case "$1 ${2:-}" in
  "info "*) exit 0 ;;
  "compose version") cat "$STUB_STATE/compose-version" 2>/dev/null || echo 2.40.3 ;;
  "network inspect")
    [ -e "$STUB_STATE/network" ] || exit 1
    [ "${3:-}" != -f ] || cat "$STUB_STATE/network" ;;
  "network create") echo 172.18.0.0/16 >"$STUB_STATE/network" ;;
esac
STUB
chmod +x "$DOCKER_STUB"

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  STUB_STATE="$CASE/state"
  export STUB_STATE
  CHECKOUT="$ROOT/opt/fil-one/infra-nodes"
  # The directories Ubuntu itself provides.
  mkdir -p "$STUB_STATE/bin" "$CHECKOUT/scripts/host" "$CHECKOUT/systemd" \
    "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/systemd/system" "$ROOT/boot" "$ROOT/mnt/dbstorage"
  cp "$DOCKER_STUB" "$CASE/docker"
  : >"$STUB_STATE/calls"
  cp -R "$SCRIPTS/lib" "$CHECKOUT/scripts/host/"
  local file
  for file in bootstrap-staging-eu-central-3-b.sh lib.sh; do
    sed -e "s|/etc/|$ROOT/etc/|g" -e "s|/run/fil-one|$ROOT/run/fil-one|g" \
      -e "s|/mnt/dbstorage|$ROOT/mnt/dbstorage|g" -e "s|/opt/fil-one|$ROOT/opt/fil-one|g" \
      -e "s|/var/lib/fil-one|$ROOT/var/lib/fil-one|g" \
      -e "s|/boot/|$ROOT/boot/|g" "$SCRIPTS/$file" >"$CHECKOUT/scripts/host/$file"
  done
  chmod +x "$CHECKOUT/scripts/host/bootstrap-staging-eu-central-3-b.sh"
  printf '[Unit]\nDescription=test\n' >"$CHECKOUT/systemd/filone-reconcile.service"
  git -C "$CHECKOUT" init --quiet
  printf 'ID=ubuntu\nVERSION_CODENAME=noble\n' >"$ROOT/etc/os-release"
  touch "$ROOT/boot/vmlinuz-$KERNEL"
}

docker_installed() { cp "$DOCKER_STUB" "$STUB_STATE/bin/docker"; }

run_bootstrap() {
  status=0
  mkdir -p "$CASE/tmp"
  PATH="$STUB_STATE/bin:$BIN:$TOOLS" TMPDIR="$CASE/tmp" \
    "$CHECKOUT/scripts/host/bootstrap-staging-eu-central-3-b.sh" "$@" >"$CASE/output" 2>&1 ||
    status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
# What a run changes: a file under the root, apt-get, a network or a unit.
root_tree() { (cd "$ROOT" && find . -path ./opt -prune -o -print | sort) && (cd "$ROOT" && find . -path ./opt -prune -o -type f -exec cksum {} + | sort); }
changed_nothing() { [ "$(root_tree)" = "$ROOT_BEFORE" ] && not_called "apt-get" && not_called "network create"; }
holds() { [ "$(cat "$1")" = "$2" ]; }
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
}

# expect_check_failure <check name> [argument...]: the run stops, names the
# check and changes nothing.
expect_check_failure() {
  local name="$1" before=$failures
  shift
  ROOT_BEFORE="$(root_tree)"
  run_bootstrap "$@"
  check "exits non-zero" failed
  check "names the check '$name'" said "check '$name' failed"
  check "changes nothing" changed_nothing
  show_output_on_failure "$before"
}

echo "bootstrap-staging-eu-central-3-b.sh"

# --- Runs that succeed ---------------------------------------------------------

new_case "first run, Docker not installed"
before=$failures
run_bootstrap
check "succeeds" succeeded
check "writes Docker's log rotation" \
  test -s "$ROOT/etc/docker/daemon.json"
check "installs the checked signing key" test -s "$ROOT/etc/apt/keyrings/docker.asc"
check "adds Docker's repository for noble, signed by that key" \
  holds "$ROOT/etc/apt/sources.list.d/docker.list" \
  "deb [arch=amd64 signed-by=$ROOT/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable"
check "installs Docker with Compose" \
  called "apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"
check "creates the filone network on the fixed subnet" called "docker network create --subnet 172.18.0.0/16 filone"
check "writes node.conf for machine b without Postgres" holds "$ROOT/etc/fil-one/node.conf" \
  "$(printf '%s\n' FILONE_NODE=staging/eu-central-3 FILONE_MACHINE=b \
    "FILONE_CHECKOUT=$ROOT/opt/fil-one/infra-nodes" FILONE_GIT_REF=main FILONE_POSTGRES=false)"
check "creates the control directory on the data disk" \
  test -d "$ROOT/mnt/dbstorage/fil-one/control/state/metrics"
check "creates Alloy's write-ahead-log directory on the data disk" \
  test -d "$ROOT/mnt/dbstorage/fil-one/control/alloy"
check "gives Postgres the directory of its socket" test -d "$ROOT/run/fil-one/postgres"
# The apps' compose file binds it with create_host_path: false and no deploy
# creates it, so without it Ingot cannot start when this machine takes the role.
check "makes Ingot's data directory on the data disk" test -d "$ROOT/mnt/dbstorage/fil-one/data/ingot"
check "links it where the apps' compose file binds it" \
  test "$(readlink "$ROOT/var/lib/fil-one/ingot")" = "$ROOT/mnt/dbstorage/fil-one/data/ingot"
check "installs the units" test -f "$ROOT/etc/systemd/system/filone-reconcile.service"
check "enables no timer" not_called "systemctl enable"
show_output_on_failure "$before"

ROOT_BEFORE="$(root_tree)"
: >"$STUB_STATE/calls"
before=$failures
current="second run"
run_bootstrap
check "succeeds" succeeded
check "changes nothing" changed_nothing
show_output_on_failure "$before"

new_case "first run, Docker installed without log rotation"
docker_installed
before=$failures
run_bootstrap
check "succeeds" succeeded
check "writes the log rotation" test -s "$ROOT/etc/docker/daemon.json"
check "restarts Docker to apply it" called "systemctl restart docker.service"
check "installs no Docker" not_called "apt-get"
show_output_on_failure "$before"

# --- Checks ----------------------------------------------------------------------

new_case "not root"
STUB_UID=1000 expect_check_failure root

new_case "an argument"
expect_check_failure arguments b

new_case "another operating system"
printf 'ID=debian\nVERSION_CODENAME=trixie\n' >"$ROOT/etc/os-release"
expect_check_failure "operating system"

new_case "the data disk not mounted"
touch "$STUB_STATE/not-mounted"
expect_check_failure "data disk"

new_case "the data disk missing from /etc/fstab"
touch "$STUB_STATE/not-in-fstab"
expect_check_failure "data disk"

new_case "a newer kernel installed"
touch "$ROOT/boot/vmlinuz-6.8.0-155-generic"
expect_check_failure kernel
check "says to reboot" said "Reboot into it"

new_case "node.conf recording machine a"
mkdir -p "$ROOT/etc/fil-one"
printf 'FILONE_NODE=staging/eu-central-3\nFILONE_MACHINE=a\n' >"$ROOT/etc/fil-one/node.conf"
expect_check_failure machine

new_case "a daemon.json of its own"
mkdir -p "$ROOT/etc/docker"
echo '{"log-driver": "journald"}' >"$ROOT/etc/docker/daemon.json"
expect_check_failure "docker daemon config"

new_case "Compose older than 2.40"
docker_installed
echo 2.39.1 >"$STUB_STATE/compose-version"
expect_check_failure "compose version"

new_case "the filone network on another subnet"
docker_installed
echo 10.0.0.0/16 >"$STUB_STATE/network"
expect_check_failure "filone network"

new_case "Docker's signing key with another fingerprint"
echo 0000000000000000000000000000000000000000 >"$STUB_STATE/fingerprint"
before=$failures
run_bootstrap
check "exits non-zero" failed
check "names the check 'docker key'" said "check 'docker key' failed"
check "installs no key" test ! -e "$ROOT/etc/apt/keyrings/docker.asc"
check "installs no Docker" not_called "docker-ce"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
