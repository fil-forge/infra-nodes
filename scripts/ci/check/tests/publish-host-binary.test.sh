#!/usr/bin/env bash
# Tests for scripts/ci/check/publish-host-binary.sh, run from any machine:
#
#   scripts/ci/check/tests/publish-host-binary.test.sh
#
# A stub gh first on PATH stands in for GitHub: it answers the release lookups
# from files in a temporary directory, publishes into them, and appends every
# call to a log the assertions read.
#
# Plain bash 4.4 or later and jq.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/../publish-host-binary.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/publish-host-binary-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

export GITHUB_REPOSITORY=fil-forge/infra-nodes
COMMIT=$(printf 'a%.0s' {1..40})
TAG="build-$COMMIT"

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

# --- Stub --------------------------------------------------------------------

mkdir -p "$WORK/stubs"
cat >"$WORK/stubs/gh" <<'STUB'
#!/usr/bin/env bash
echo "gh $*" >>"$STUB_STATE/calls"
# The value following a flag, empty if the flag is absent.
arg() {
  local flag=$1
  shift
  while [ $# -gt 0 ]; do
    [ "$1" = "$flag" ] && { echo "${2-}"; return; }
    shift
  done
}
answer() { # answer <json file> <all arguments...>: through --jq when given
  local file="$1" filter
  shift
  filter="$(arg --jq "$@")"
  if [ -n "$filter" ]; then jq -r "$filter" "$file"; else cat "$file"; fi
}
case "$1 $2" in
  "release create") exit 0 ;;
  "release edit")
    printf '{"published_at":"2026-12-15T08:00:00Z","immutable":%s}\n' "$(cat "$STUB_STATE/immutable")" \
      >"$STUB_STATE/release.json"
    exit 0
    ;;
esac
[ "$1" = api ] || exit 1
if [ -e "$STUB_STATE/api-down" ]; then
  echo '{"message":"Server Error"}'
  echo "gh: Server Error (HTTP 500)" >&2
  exit 1
fi
for path in "$@"; do
  case "$path" in
    repos/*/releases/tags/*)
      if [ -e "$STUB_STATE/release.json" ]; then
        answer "$STUB_STATE/release.json" "$@"
        exit 0
      fi
      echo '{"message":"Not Found","status":"404"}'
      echo "gh: Not Found (HTTP 404)" >&2
      exit 1
      ;;
    repos/*/releases\?*) answer "$STUB_STATE/releases.json" "$@"; exit 0 ;;
    repos/*/releases/[0-9]*) exit 0 ;;
  esac
done
exit 1
STUB
chmod +x "$WORK/stubs/gh"

# --- Fixture -----------------------------------------------------------------

# setup <case name>: a dist directory holding the three assets, and a GitHub
# with no release and no draft for the commit, where releases are immutable.
case_count=0
setup() {
  current="$1"
  CASE="$WORK/case-$((++case_count))"
  export STUB_STATE="$CASE/state"
  mkdir -p "$STUB_STATE" "$CASE/dist"
  for asset in filone-host-linux-amd64 filone-host-linux-arm64 provenance.sigstore.jsonl; do
    echo "$asset" >"$CASE/dist/$asset"
  done
  echo '[]' >"$STUB_STATE/releases.json"
  echo true >"$STUB_STATE/immutable"
  : >"$STUB_STATE/calls"
}

run() { # run [commit]
  status=0
  PATH="$WORK/stubs:$PATH" bash "$SCRIPT" "${1:-$COMMIT}" "$CASE/dist" >"$CASE/out" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/out"; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
created_nothing() { ! grep -q '^gh release' "$STUB_STATE/calls"; }

# --- Cases -------------------------------------------------------------------

setup "a commit with no release"
run
check "exits zero" succeeded
check "creates a draft at that commit" called "gh release create $TAG --draft --target $COMMIT"
check "uploads both builds and the bundle" called "$CASE/dist/filone-host-linux-amd64 $CASE/dist/filone-host-linux-arm64 $CASE/dist/provenance.sigstore.jsonl"
check "publishes it" called "gh release edit $TAG --draft=false"
check "says so" said "published $TAG"

setup "a commit that already has its release"
echo '{"published_at":"2026-12-15T07:00:00Z","immutable":true}' >"$STUB_STATE/release.json"
run
check "exits zero" succeeded
check "creates nothing" created_nothing
check "says when it was published" said "$TAG was published at 2026-12-15T07:00:00Z; nothing to do"

setup "a draft left by a run that died"
printf '[{"id":7,"draft":true,"tag_name":"%s"},{"id":8,"draft":true,"tag_name":"build-other"},{"id":9,"draft":false,"tag_name":"%s"}]\n' \
  "$TAG" "$TAG" >"$STUB_STATE/releases.json"
run
check "exits zero" succeeded
check "removes it" called "gh api --method DELETE repos/fil-forge/infra-nodes/releases/7"
check "leaves another commit's draft" [ -z "$(grep -F releases/8 "$STUB_STATE/calls" || true)" ]
check "leaves a published release" [ -z "$(grep -F releases/9 "$STUB_STATE/calls" || true)" ]
check "then publishes" called "gh release edit $TAG --draft=false"

setup "GitHub answering with an error"
touch "$STUB_STATE/api-down"
run
check "exits non-zero" failed
check "creates nothing" created_nothing
check "says why" said "could not ask whether $TAG is published"

setup "a repository whose releases are not immutable"
echo false >"$STUB_STATE/immutable"
run
check "exits non-zero" failed
check "says what to turn on" said "turn on release immutability"

for asset in filone-host-linux-amd64 filone-host-linux-arm64 provenance.sigstore.jsonl; do
  setup "a dist directory without $asset"
  rm "$CASE/dist/$asset"
  run
  check "exits non-zero" failed
  check "creates nothing" created_nothing
done

setup "a commit that is not a full sha"
run abc123
check "exits non-zero" failed
check "creates nothing" created_nothing

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
