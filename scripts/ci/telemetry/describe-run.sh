#!/usr/bin/env bash
# Describe the workflow run that CI telemetry reports on, as step outputs for
# .github/workflows/telemetry.yml.
#
# Usage:
#   RUN_ID=<run id> GITHUB_REPOSITORY=<owner/repo> GITHUB_OUTPUT=<file> \
#     scripts/ci/telemetry/describe-run.sh
#
# Writes to GITHUB_OUTPUT:
#
#   workflow_name  the workflow's name, such as "Test nodes"
#   head_branch    the branch the run ran on
#   first_run      true when this is the first completed run of the workflow
#                  on that branch, false when it is not, and empty when the API
#                  call that counts the runs failed. A pull request's first run
#                  starts with cold caches, so its durations are kept apart.
#
# Also appends a short summary to GITHUB_STEP_SUMMARY when that is set.
# Needs gh and jq, with GH_TOKEN able to read the repository's actions.
set -euo pipefail

: "${RUN_ID:?RUN_ID must be set to the workflow run to describe}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must be set}"
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT must be set}"

# The run id arrives in a repository_dispatch payload, which anyone who can
# write the repository controls.
if [[ ! "$RUN_ID" =~ ^[0-9]+$ ]]; then
  echo "RUN_ID must be a number, got: $RUN_ID" >&2
  exit 1
fi

run=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$RUN_ID" \
  --jq '{workflow_id, head_branch, name}')
workflow_id=$(jq -r .workflow_id <<<"$run")
head_branch=$(jq -r .head_branch <<<"$run")
workflow_name=$(jq -r .name <<<"$run")

# Best-effort: a failure leaves first_run empty rather than failing the report.
completed=$(gh api "repos/$GITHUB_REPOSITORY/actions/workflows/$workflow_id/runs" \
  --method GET -f "branch=$head_branch" -f status=completed -f per_page=1 \
  --jq .total_count) || completed=""
first_run=""
if [[ "$completed" =~ ^[0-9]+$ ]]; then
  if ((completed <= 1)); then first_run=true; else first_run=false; fi
else
  echo "Could not count the completed runs of workflow $workflow_id on $head_branch" >&2
fi

{
  echo "workflow_name=$workflow_name"
  echo "head_branch=$head_branch"
  echo "first_run=$first_run"
} >>"$GITHUB_OUTPUT"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "## Reported workflow run"
    echo "- **Run:** $RUN_ID"
    echo "- **Workflow:** $workflow_name (id: $workflow_id)"
    echo "- **Branch:** $head_branch"
    echo "- **First run on the branch:** ${first_run:-unknown}"
  } >>"$GITHUB_STEP_SUMMARY"
fi
