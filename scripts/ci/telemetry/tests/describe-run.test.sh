#!/usr/bin/env bash
# Tests for scripts/ci/telemetry/describe-run.sh, run from any machine:
#
#   scripts/ci/telemetry/tests/describe-run.test.sh
#
# A stub gh on PATH answers the two API calls the script makes, so no network
# or token is needed. Needs bash and jq, as the script does.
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
SCRIPT="$HERE/../describe-run.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/describe-run-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

mkdir "$WORK/bin"
# The stub prints what each call's --jq expression would yield. COMPLETED is
# the completed-run count; "fail" makes that call exit non-zero. Every call's
# arguments are logged, so a test can check the count is a GET.
cat >"$WORK/bin/gh" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"$GH_LOG"
case "$2" in
  */actions/runs/*)
    echo '{"workflow_id":42,"head_branch":"main","name":"Test nodes"}' ;;
  */actions/workflows/42/runs)
    [ "$COMPLETED" = fail ] && { echo "HTTP 502" >&2; exit 1; }
    echo "$COMPLETED" ;;
  *) echo "unexpected call: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$WORK/bin/gh"

failures=0

pass() { printf '  ok   %s\n' "$1"; }
flunk() {
  printf '  FAIL %s\n' "$1"
  failures=$((failures + 1))
}

# describe <run id> <completed> — the outputs the script writes, one per line.
describe() {
  : >"$WORK/output"
  : >"$WORK/gh.log"
  PATH="$WORK/bin:$PATH" GH_LOG="$WORK/gh.log" COMPLETED="$2" RUN_ID="$1" \
    GITHUB_REPOSITORY=fil-forge/infra-nodes GITHUB_OUTPUT="$WORK/output" \
    bash "$SCRIPT" 2>/dev/null || return
  cat "$WORK/output"
}

expected_outputs() {
  printf 'workflow_name=Test nodes\nhead_branch=main\nfirst_run=%s\n' "$1"
}

# <description>|<completed>|<expected first_run>
cases=(
  'the first completed run on the branch|1|true'
  'a run with no completed run before it|0|true'
  'a later run on the branch|7|false'
  'a run whose completed runs could not be counted|fail|'
)

echo "The outputs"
for case in "${cases[@]}"; do
  IFS='|' read -r description completed expected <<<"$case"
  got=$(describe 123 "$completed")
  if [ "$got" = "$(expected_outputs "$expected")" ]; then
    pass "$description: first_run='$expected'"
  else
    flunk "$description: expected first_run='$expected', got: $got"
  fi
done

echo "The API calls"
describe 123 3 >/dev/null
if grep -q -- '/actions/workflows/42/runs --method GET' "$WORK/gh.log"; then
  pass "counts the completed runs with a GET"
else
  flunk "counts the completed runs with a GET; gh got: $(cat "$WORK/gh.log")"
fi

echo "Inputs that fail loudly"
for run_id in '' 'abc' '123; rm -rf /' '12 34'; do
  if output=$(describe "$run_id" 1 2>&1); then
    flunk "rejects RUN_ID='$run_id': it passed with $output"
  else
    pass "rejects RUN_ID='$run_id'"
  fi
done

if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
