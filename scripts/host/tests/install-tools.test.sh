#!/usr/bin/env bash
# Tests for scripts/host/install-tools.sh, run from any Linux machine:
#
#   scripts/host/tests/install-tools.test.sh
#
# Covers a node that pins no WAL-G, which installs cast and ucantool alone; a
# node that pins it, which installs WAL-G's build for its architecture into a
# directory of the version's own, outside PATH; a re-run, which downloads
# nothing; a new pin, which leaves the version before it in place; and a
# checksum that does not match, which installs nothing.
#
# install-tools.sh runs from a copy with /usr/local/bin and /etc/fil-one moved
# under the case's own root, beside a lib.sh that sources the real one and
# loads the case's settings in place of filone_init. Stub curl and uname come
# first on PATH: curl serves each release archive from a fixture built here,
# named for the archive the URL ends in, and appends the URL to the case's
# calls file. The fixtures' binaries append their arguments to it too.
# Nothing outside the temporary directory changes, and nothing needs root.
#
# Plain bash plus GNU install, sha256sum and tar, which the script needs
# itself.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/install-tools-test.XXXXXX")"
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

# --- Stubs and fixtures ------------------------------------------------------

BIN="$WORK/bin"
FIXTURES="$WORK/fixtures"
mkdir -p "$BIN" "$FIXTURES"

cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
out="" url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
echo "curl $url" >>"$STUB_STATE/calls"
cp "$FIXTURES/${url##*/}" "$out"
STUB

cat >"$BIN/uname" <<'STUB'
#!/usr/bin/env bash
cat "$STUB_STATE/arch"
STUB
chmod +x "$BIN"/*
export FIXTURES

# fixture <archive> <member>: a release archive holding one binary, named
# <member>, that records how it was run.
fixture() {
  local dir="$WORK/fixture-build"
  rm -rf "$dir"
  mkdir -p "$dir"
  # shellcheck disable=SC2016 # expanded when the binary runs
  printf '#!/bin/sh\necho "%s $*" >>"$STUB_STATE/calls"\n' "$2" >"$dir/$2"
  chmod +x "$dir/$2"
  tar -czf "$FIXTURES/$1" -C "$dir" "$2"
}
sha() { sha256sum "$FIXTURES/$1" | cut -d' ' -f1; }

fixture foundry_v1.7.1_linux_amd64.tar.gz cast
fixture ucantool_0.1.0_linux_amd64.tar.gz ucantool
fixture foundry_v1.7.1_linux_arm64.tar.gz cast
fixture ucantool_0.1.0_linux_arm64.tar.gz ucantool
fixture wal-g-pg-22.04-amd64.tar.gz wal-g-pg-22.04-amd64
fixture wal-g-pg-22.04-aarch64.tar.gz wal-g-pg-22.04-aarch64

# The copy of install-tools.sh, and the lib.sh beside it.
HOST="$WORK/host"
mkdir -p "$HOST"
# shellcheck disable=SC2016 # expanded when the copy runs
sed -e 's#/usr/local/bin/#$STUB_STATE/root/usr/local/bin/#g' \
  -e 's#/etc/fil-one/#$STUB_STATE/root/etc/fil-one/#g' \
  "$SCRIPTS/install-tools.sh" >"$HOST/install-tools.sh"
cat >"$HOST/lib.sh" <<STUB
. "$SCRIPTS/lib.sh"
filone_init() { . "\$STUB_STATE/settings"; }
STUB

# --- Cases -------------------------------------------------------------------

case_count=0
# setup <description> <arch: x86_64 or aarch64> <WALG_VERSION or "">: a node
# with cast and ucantool pinned to the fixtures, and WAL-G too when given.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE
  ROOT="$STUB_STATE/root"
  mkdir -p "$ROOT/usr/local/bin" "$ROOT/etc/fil-one"
  : >"$STUB_STATE/calls"
  echo "$2" >"$STUB_STATE/arch"
  local platform=linux_amd64 walg_arch=amd64
  if [ "$2" = aarch64 ]; then platform=linux_arm64 walg_arch=aarch64; fi
  {
    echo "FILONE_NODE=test/node"
    echo "FILONE_TAKES_BACKUPS=true"
    echo "TARGET_PLATFORM=$platform"
    echo "FOUNDRY_VERSION=v1.7.1"
    echo "FOUNDRY_SHA256=$(sha "foundry_v1.7.1_$platform.tar.gz")"
    echo "UCANTOOL_VERSION=v0.1.0"
    echo "UCANTOOL_SHA256=$(sha "ucantool_0.1.0_$platform.tar.gz")"
    echo "FILONE_WALG_LIB=$ROOT/usr/local/lib/fil-one/wal-g"
    if [ -n "$3" ]; then
      echo "WALG_VERSION=$3"
      echo "WALG_SHA256=$(sha "wal-g-pg-22.04-$walg_arch.tar.gz")"
    fi
  } >"$STUB_STATE/settings"
}
install_tools() {
  status=0
  PATH="$ROOT/usr/local/bin:$BIN:$PATH" bash "$HOST/install-tools.sh" >"$STUB_STATE/output" 2>&1 ||
    status=$?
}
called() { grep -qE "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
walg_at() { printf '%s/usr/local/lib/fil-one/wal-g/%s/wal-g\n' "$ROOT" "$1"; }
mode() { stat -c %a "$1"; }

setup "a node that pins no WAL-G" x86_64 ""
install_tools
check "succeeds" test "$status" -eq 0
check "installs cast" test -x "$ROOT/usr/local/bin/cast"
check "installs ucantool" test -x "$ROOT/usr/local/bin/ucantool"
check "downloads no WAL-G" not_called "wal-g"
check "creates no WAL-G directory" test ! -e "$ROOT/usr/local/lib/fil-one/wal-g"

setup "a node that pins WAL-G" x86_64 v3.0.10
install_tools
check "succeeds" test "$status" -eq 0
check "downloads the Postgres build for its release and architecture" \
  called "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-amd64.tar.gz$"
check "installs it under a directory of its version" test -x "$(walg_at v3.0.10)"
check "executable by all, written by its owner" test "$(mode "$(walg_at v3.0.10)")" = 755
check "in a directory every user may read, the container's postgres user among them" \
  test "$(($(mode "$(dirname "$(walg_at v3.0.10)")") % 10))" -ge 5
check "puts nothing named wal-g on PATH" test ! -e "$ROOT/usr/local/bin/wal-g"
check "stamps the version and platform" grep -qx 'v3.0.10 linux_amd64' "$ROOT/etc/fil-one/wal-g.version"
check "runs it once installed" called "^wal-g-pg-22.04-amd64 --version$"
check "still installs cast and ucantool where they were" \
  test -x "$ROOT/usr/local/bin/cast" -a -x "$ROOT/usr/local/bin/ucantool"
: >"$STUB_STATE/calls"
install_tools
check "a re-run succeeds" test "$status" -eq 0
check "downloading nothing" not_called "^curl "
check "and says so" said "wal-g already at v3.0.10 linux_amd64"

setup "a new WAL-G pin" x86_64 v3.0.10
install_tools
sed -i 's/^WALG_VERSION=.*/WALG_VERSION=v3.0.11/' "$STUB_STATE/settings"
install_tools
check "succeeds" test "$status" -eq 0
check "downloads the new version" \
  called "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.11/wal-g-pg-22.04-amd64.tar.gz$"
check "installs it beside the old one" test -x "$(walg_at v3.0.11)"
check "and leaves the old one for archive_command until a pass moves it on" test -x "$(walg_at v3.0.10)"

setup "an arm64 node that pins WAL-G" aarch64 v3.0.10
install_tools
check "succeeds" test "$status" -eq 0
check "downloads the aarch64 build" \
  called "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-aarch64.tar.gz$"
check "installs it" test -x "$(walg_at v3.0.10)"

setup "a WAL-G archive that does not match its pin" x86_64 v3.0.10
sed -i 's/^WALG_SHA256=.*/WALG_SHA256=0000000000000000000000000000000000000000000000000000000000000000/' \
  "$STUB_STATE/settings"
install_tools
check "fails" test "$status" -ne 0
check "installs nothing" test ! -e "$(walg_at v3.0.10)"
check "and stamps nothing" test ! -e "$ROOT/etc/fil-one/wal-g.version"

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
