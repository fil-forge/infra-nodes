#!/usr/bin/env bash
# Tests for scripts/host/reconcile.sh, run from any machine:
#
#   scripts/host/tests/reconcile.test.sh
#
# Each case gets a checkout of a bare origin in a temporary directory, holding
# a copy of the script, with a stub curl, gh and uname first on PATH. The curl stub answers a release
# download from files under $STUB_STATE/releases and logs every URL; a build it
# serves is a script that records the commit it was handed. The gh stub logs
# its calls and verifies unless told to fail. Nothing reaches the network.
#
# Plain bash 4.4 or later and git.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the script
# under test finds its own. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/reconcile-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# The global git config of whoever runs this, commit signing say, stays out.
printf '[user]\n\tname = Test\n\temail = test@example.com\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[init]\n\tdefaultBranch = main\n' >"$WORK/gitconfig"
export GIT_CONFIG_GLOBAL="$WORK/gitconfig" GIT_CONFIG_NOSYSTEM=1
unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL
unset FILONE_GIT_REF FILONE_RECONCILE_COMMIT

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

STUBS="$WORK/stubs"
mkdir -p "$STUBS"

# curl --output <file> ... <url>: a release asset is the file of the same
# name under releases/<tag>/, and 404 when there is none.
cat >"$STUBS/curl" <<'STUB'
#!/usr/bin/env bash
while [ $# -gt 1 ]; do
  [ "$1" = --output ] && output="$2"
  shift
done
echo "$1" >>"$STUB_STATE/downloads"
[ ! -e "$STUB_STATE/offline" ] || { echo "curl: (6) Could not resolve host" >&2; exit 6; }
asset="$STUB_STATE/releases/${1#*/releases/download/}"
if [ -f "$asset" ]; then
  cp "$asset" "$output"
  printf 200
else
  printf 404
fi
STUB

# gh --version says the pinned version unless a case writes another, and
# `gh attestation verify` passes unless a case says it fails.
cat >"$STUBS/gh" <<'STUB'
#!/usr/bin/env bash
if [ "$1" = --version ]; then
  cat "$STUB_STATE/gh-version"
  exit 0
fi
echo "GH_TOKEN=${GH_TOKEN-unset} gh $*" >>"$STUB_STATE/gh-calls"
[ ! -e "$STUB_STATE/verify-fails" ]
STUB

printf '#!/usr/bin/env bash\necho x86_64\n' >"$STUBS/uname"
chmod +x "$STUBS"/*

# --- Fixture -----------------------------------------------------------------

# commit_file <message>: a commit on origin's main, made in the author clone.
commit_file() {
  echo "$1" >"$CASE/author/file"
  git -C "$CASE/author" add -A
  git -C "$CASE/author" commit --quiet -m "$1"
  git -C "$CASE/author" push --quiet origin HEAD:main
  git -C "$CASE/author" rev-parse HEAD
}

# publish <commit>: a release of that commit, with a build and its bundle.
publish() {
  mkdir -p "$STUB_STATE/releases/build-$1"
  # shellcheck disable=SC2016 # expanded when the build runs
  printf '#!/usr/bin/env bash\necho "%s $FILONE_RECONCILE_COMMIT $*" >>"$STUB_STATE/ran"\n' "$1" \
    >"$STUB_STATE/releases/build-$1/filone-host-linux-amd64"
  echo bundle >"$STUB_STATE/releases/build-$1/provenance.sigstore.jsonl"
}

# serve_pinned_gh: an archive shaped as gh's releases are, pinned by its own
# checksum in a new commit, A, that the node has checked out and that is
# published. The gh on PATH says it is another version.
serve_pinned_gh() {
  echo "gh version 2.0.0 (2021-08-24)" >"$STUB_STATE/gh-version"
  mkdir -p "$CASE/gh_2.107.0_linux_amd64/bin" "$STUB_STATE/releases/v2.107.0"
  echo "the pinned gh" >"$CASE/gh_2.107.0_linux_amd64/bin/gh"
  tar -czf "$STUB_STATE/releases/v2.107.0/gh_2.107.0_linux_amd64.tar.gz" -C "$CASE" gh_2.107.0_linux_amd64
  local archive_sha256
  archive_sha256="$(sha256sum "$STUB_STATE/releases/v2.107.0/gh_2.107.0_linux_amd64.tar.gz")"
  printf 'GH_VERSION=2.107.0\nGH_SHA256_LINUX_AMD64=%s\nGH_SHA256_LINUX_ARM64=unused\n' "${archive_sha256%% *}" \
    >"$FILONE_CHECKOUT/scripts/host/gh.env"
  git -C "$FILONE_CHECKOUT" commit --quiet -am "pin the test archive"
  git -C "$FILONE_CHECKOUT" push --quiet origin HEAD:main
  A="$(git -C "$FILONE_CHECKOUT" rev-parse HEAD)"
  publish "$A"
}

# setup <case name>: an origin with one commit, A, and a node checked out at
# it that has no build installed. A is published.
case_count=0
setup() {
  current="$1"
  CASE="$WORK/case-$((++case_count))"
  export STUB_STATE="$CASE/state"
  export FILONE_CHECKOUT="$CASE/checkout" FILONE_NODE=test/node
  export FILONE_GH_INSTALL_DIR="$CASE/installed"
  mkdir -p "$STUB_STATE" "$CASE/control/state/metrics" "$CASE/installed"
  echo "gh version 2.107.0 (2026-12-10)" >"$STUB_STATE/gh-version"

  git init --quiet --bare "$CASE/origin.git"
  git clone --quiet "$CASE/origin.git" "$CASE/author" 2>/dev/null
  mkdir -p "$CASE/author/scripts/host" "$CASE/author/nodes/test/node"
  cp "$HERE/../gh.env" "$HERE/../reconcile.sh" "$CASE/author/scripts/host/"
  echo "FILONE_CONTROL_DIR=$CASE/control" >"$CASE/author/nodes/test/node/node.env"
  echo root >"$CASE/author/scripts/host/sigstore-trusted-root.jsonl"
  A="$(commit_file A)"
  git clone --quiet "$CASE/origin.git" "$FILONE_CHECKOUT"
  publish "$A"
}

# run [arguments]: one pass. Its output goes to $CASE/out.
run() {
  status=0
  PATH="$STUBS:$PATH" bash "$FILONE_CHECKOUT/scripts/host/reconcile.sh" "$@" >"$CASE/out" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/out"; }
# ran <build's commit> <commit handed> [arguments]: the last build started.
ran() { [ "$(tail -n 1 "$STUB_STATE/ran" 2>/dev/null)" = "$1 $2 reconcile${3:+ $3}" ]; }
ran_nothing() { [ ! -e "$STUB_STATE/ran" ]; }
active() { [ "$(readlink "$FILONE_CHECKOUT/bin/filone-host" 2>/dev/null)" = "filone-host-$1" ]; }
kept() { [ -x "$FILONE_CHECKOUT/bin/filone-host-$1" ]; }
head_is() { [ "$(git -C "$FILONE_CHECKOUT" rev-parse HEAD)" = "$1" ]; }
pending() { grep -qx "host_binary_pending_since_timestamp $1" "$CASE/control/state/metrics/host-binary.prom"; }
verified_with() { grep -qF -- "$1" "$STUB_STATE/gh-calls"; }
downloaded() { grep -qF -- "$1" "$STUB_STATE/downloads" 2>/dev/null; }

# --- Cases -------------------------------------------------------------------

setup "a node with no build installed"
run
check "exits zero" succeeded
check "runs the tracked commit's build, handing it that commit" ran "$A" "$A"
check "points bin/filone-host at it" active "$A"
check "leaves the checkout to the build" head_is "$A"
check "reports nothing pending" pending 0
check "verifies against this repository" verified_with "--repo fil-forge/infra-nodes"
check "verifies the workflow that signed" verified_with "--signer-workflow fil-forge/infra-nodes/.github/workflows/check.yml"
check "verifies the commit it was built from" verified_with "--source-digest $A"
check "verifies offline, from the release's bundle" verified_with "--bundle $FILONE_CHECKOUT/bin/.fetch."
check "verifies without a token" verified_with "GH_TOKEN=unset gh attestation verify"
check "leaves no work directory behind" [ -z "$(find "$FILONE_CHECKOUT/bin" -name '.fetch.*')" ]

setup "a caller with a GitHub token"
GH_TOKEN=secret run
check "verifies without it" verified_with "GH_TOKEN=unset gh attestation verify"

setup "arguments"
run --flag
check "are passed to the reconcile command" ran "$A" "$A" --flag

setup "a new commit with a build"
run
B="$(commit_file B)"
publish "$B"
run
check "exits zero" succeeded
check "runs the new build, handing it the new commit" ran "$B" "$B"
check "points bin/filone-host at it" active "$B"
check "keeps the build before it" kept "$A"
: >"$STUB_STATE/downloads"
run
check "downloads nothing on the next pass" [ ! -s "$STUB_STATE/downloads" ]

setup "a third build"
run
B="$(commit_file B)"
publish "$B"
run
C="$(commit_file C)"
publish "$C"
run
check "removes the build two back" [ ! -e "$FILONE_CHECKOUT/bin/filone-host-$A" ]
check "keeps the build before it" kept "$B"

setup "a new commit whose build is not published yet"
run
B="$(commit_file B)"
run
check "exits zero" succeeded
check "runs the installed build on the commit checked out" ran "$A" "$A"
check "leaves bin/filone-host where it was" active "$A"
check "says which commit it waits for" said "no build of ${B:0:8} is published yet; staying on ${A:0:8}"
check "reports that it is waiting" pending "$(cat "$FILONE_CHECKOUT/bin/.pending-since")"
since="$(cat "$FILONE_CHECKOUT/bin/.pending-since")"
C="$(commit_file C)"
run
check "keeps the time it started waiting across commits" [ "$(cat "$FILONE_CHECKOUT/bin/.pending-since")" = "$since" ]
publish "$C"
run
check "runs the build once it is published" ran "$C" "$C"
check "reports nothing pending" pending 0

setup "a checkout with hand edits"
run
B="$(commit_file B)"
publish "$B"
echo edited >"$FILONE_CHECKOUT/file"
run
check "exits non-zero" failed
check "says so" said "has uncommitted changes to tracked files; not reconciling"
check "leaves bin/filone-host where it was" active "$A"
check "does not run a pass" [ "$(wc -l <"$STUB_STATE/ran")" -eq 1 ]

setup "install, on a host that is not a node yet"
unset FILONE_CHECKOUT FILONE_NODE
checkout="$CASE/checkout"
status=0
PATH="$STUBS:$PATH" bash "$checkout/scripts/host/reconcile.sh" install >"$CASE/out" 2>&1 || status=$?
export FILONE_CHECKOUT="$checkout"
check "exits zero" succeeded
check "points bin/filone-host at the build of the commit checked out" active "$A"
check "verifies the commit it was built from" verified_with "--source-digest $A"
check "runs nothing" ran_nothing

setup "install, of a commit with no build"
rm -rf "$STUB_STATE/releases"
run install
check "exits non-zero" failed
check "says so" said "no build of ${A:0:8} is published"

setup "no build published and none installed"
rm -rf "$STUB_STATE/releases"
run
check "exits non-zero" failed
check "says so" said "no build of ${A:0:8} is published yet and none is installed"

setup "a build that fails verification"
run
B="$(commit_file B)"
publish "$B"
touch "$STUB_STATE/verify-fails"
run
check "exits non-zero" failed
check "does not install it" [ ! -e "$FILONE_CHECKOUT/bin/filone-host-$B" ]
check "leaves bin/filone-host where it was" active "$A"
check "does not run a pass" [ "$(wc -l <"$STUB_STATE/ran")" -eq 1 ]
check "says why" said "is not one fil-forge/infra-nodes/.github/workflows/check.yml made from $B"

setup "a release with no provenance bundle"
rm "$STUB_STATE/releases/build-$A/provenance.sigstore.jsonl"
run
check "exits non-zero" failed
check "runs nothing" ran_nothing

setup "a commit with no trusted root"
git -C "$CASE/author" rm --quiet scripts/host/sigstore-trusted-root.jsonl
B="$(commit_file B)"
publish "$B"
run
check "exits non-zero" failed
check "runs nothing" ran_nothing

setup "GitHub out of reach"
touch "$STUB_STATE/offline"
run
check "exits non-zero" failed
check "runs nothing" ran_nothing

setup "a ref that is a tag"
B="$(commit_file B)"
git -C "$CASE/author" tag release-1 "$A"
git -C "$CASE/author" push --quiet origin release-1
FILONE_GIT_REF=release-1 run
check "runs the build of the tagged commit" ran "$A" "$A"

setup "a ref that is a commit"
B="$(commit_file B)"
FILONE_GIT_REF="$A" run
check "runs the build of that commit" ran "$A" "$A"

setup "a ref origin does not have"
FILONE_GIT_REF=no-such-branch run
check "exits non-zero" failed
check "names it" said "FILONE_GIT_REF 'no-such-branch' is not a branch, tag or commit of origin"

setup "the build-<sha> tags of the releases"
git -C "$CASE/author" tag "build-$A" "$A"
git -C "$CASE/author" tag kept-tag "$A"
git -C "$CASE/author" push --quiet origin "build-$A" kept-tag
run
check "are not fetched" [ -z "$(git -C "$FILONE_CHECKOUT" tag --list 'build-*')" ]
check "while other tags are" [ "$(git -C "$FILONE_CHECKOUT" tag --list)" = kept-tag ]

setup "another gh version on PATH"
serve_pinned_gh
run
check "exits zero" succeeded
check "downloads the pinned gh" downloaded "cli/cli/releases/download/v2.107.0/gh_2.107.0_linux_amd64.tar.gz"
check "installs it" [ "$(cat "$CASE/installed/gh")" = "the pinned gh" ]
check "makes it executable" [ -x "$CASE/installed/gh" ]

setup "a pinned gh that cannot be installed"
serve_pinned_gh
rmdir "$CASE/installed"
run
check "exits non-zero" failed
check "installs no build" [ ! -e "$FILONE_CHECKOUT/bin/filone-host-$A" ]
check "runs nothing" ran_nothing

setup "a pinned gh whose archive cannot be downloaded"
echo "gh version 2.0.0 (2021-08-24)" >"$STUB_STATE/gh-version"
run
check "exits non-zero" failed
check "runs nothing" ran_nothing

setup "a gh archive that does not match its pinned checksum"
echo "gh version 2.0.0 (2021-08-24)" >"$STUB_STATE/gh-version"
mkdir -p "$STUB_STATE/releases/v2.107.0"
echo "not gh" >"$STUB_STATE/releases/v2.107.0/gh_2.107.0_linux_amd64.tar.gz"
run
check "exits non-zero" failed
check "says so" said "does not match the checksum pinned in scripts/host/gh.env"
check "installs nothing" [ ! -e "$CASE/installed/gh" ]
check "runs nothing" ran_nothing

setup "the pinned gh on PATH"
run
check "downloads no gh" [ -z "$(grep -F cli/cli "$STUB_STATE/downloads" || true)" ]

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
