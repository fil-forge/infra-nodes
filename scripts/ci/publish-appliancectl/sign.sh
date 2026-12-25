#!/usr/bin/env bash
# Sign an image as the workflow run this is part of. Sigstore records the
# workflow's file and ref in the signature, which install-appliancectl.sh checks.
#
#   scripts/ci/publish-appliancectl/sign.sh <image>@<digest>
#
# Needs the job's id-token permission, and Docker logged in to the registry.
set -euo pipefail

[[ "$#" -eq 1 && "$1" == *@sha256:* ]] || {
  echo "usage: $0 <image>@<digest>" >&2
  exit 2
}
# shellcheck source=/dev/null
. "$(dirname "$0")/../../host/cosign.env"

# As this user, who alone can read the login.
docker run --rm --user "$(id -u):$(id -g)" --tmpfs /tmp:mode=1777 -e HOME=/tmp \
  -e ACTIONS_ID_TOKEN_REQUEST_URL -e ACTIONS_ID_TOKEN_REQUEST_TOKEN \
  -v "${DOCKER_CONFIG:-$HOME/.docker}/config.json:/docker/config.json:ro" -e DOCKER_CONFIG=/docker \
  "$COSIGN_IMAGE" sign --yes --oidc-provider github-actions "$1"
