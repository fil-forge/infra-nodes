#!/usr/bin/env bash
# Runs one *.test.sh for `make check-script-tests`, which starts one of these
# per test file and several at once:
#
#   scripts/ci/run-script-test.sh <test file> <run directory> <file count>
#
# The test's output goes to a log in the run directory. This prints one line
# when the test starts and one when it ends, numbered by how many tests have
# ended so far, and then the whole log if the test failed or VERBOSE=1. A lock
# file in the run directory keeps the lines and logs of tests that end together
# from interleaving. The shell creates it with noclobber, an exclusive open,
# rather than with mkdir: on GitHub's Ubuntu 26.04 runners, two processes
# passed a mkdir lock at once.
#
# It records the result in the run directory's `results` and exits zero either
# way: the Makefile reads the results to report every failed file once all have
# run, rather than stopping at the first.
set -euo pipefail

if [ $# -ne 3 ]; then
  echo "usage: $0 <test file> <run directory> <file count>" >&2
  exit 2
fi
test_file="$1"
run_dir="$2"
file_count="$3"
[ -f "$test_file" ] || { echo "$0: no test file $test_file" >&2; exit 2; }
[ -d "$run_dir" ] || { echo "$0: no run directory $run_dir" >&2; exit 2; }

log="$run_dir/logs/${test_file//\//_}.log"
lock="$run_dir/lock"

say_locked() { # say_locked <command...>
  until (set -o noclobber && : >"$lock") 2>/dev/null; do sleep 0.05; done
  trap 'rm -f "$lock"' EXIT
  "$@"
  rm "$lock"
  trap - EXIT
}

say_locked printf 'start        %s\n' "$test_file"

SECONDS=0
if bash "$test_file" >"$log" 2>&1; then result=ok; else result=FAIL; fi
elapsed=$SECONDS

report() {
  echo "$result $test_file" >>"$run_dir/results"
  local ended
  ended=$(($(wc -l <"$run_dir/results")))
  printf '[%2d/%d] %-4s %s (%ds)\n' "$ended" "$file_count" "$result" "$test_file" "$elapsed"
  if [ "$result" = FAIL ] || [ "${VERBOSE:-}" = 1 ]; then
    sed 's/^/    /' "$log"
  fi
}
say_locked report
