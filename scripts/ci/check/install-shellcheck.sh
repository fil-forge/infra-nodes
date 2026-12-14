#!/usr/bin/env bash
# Install the shellcheck release that SHELLCHECK_VERSION names and put it on the
# PATH of the job's later steps.
#
# Usage, from a GitHub Actions step:
#   SHELLCHECK_VERSION=0.12.0 scripts/ci/check/install-shellcheck.sh
#
# Into RUNNER_TEMP rather than /usr/local/bin, which needs sudo. The release
# publishes no checksum file.
set -euo pipefail

: "${SHELLCHECK_VERSION:?SHELLCHECK_VERSION must name a shellcheck release, such as 0.12.0}"
: "${RUNNER_TEMP:?RUNNER_TEMP is unset; run this from a GitHub Actions step}"
: "${GITHUB_PATH:?GITHUB_PATH is unset; run this from a GitHub Actions step}"

release="shellcheck-v${SHELLCHECK_VERSION}"
curl -fsSL "https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/${release}.linux.x86_64.tar.xz" |
  tar -xJ -f - -C "$RUNNER_TEMP" "${release}/shellcheck"
echo "$RUNNER_TEMP/${release}" >>"$GITHUB_PATH"

# GITHUB_PATH applies to later steps, so a bare `shellcheck` here would report
# the runner image's 0.9.0 instead.
"$RUNNER_TEMP/${release}/shellcheck" --version
