#!/usr/bin/env bash
# Build appliancectl, push it as an image for both appliance platforms, tagged
# with the commit it is built from, and sign it. Then move the `main` tag, which
# every machine follows.
#
#   scripts/ci/publish-appliancectl/publish.sh <image, without a tag>
#
# Only for a workflow run on main, which GITHUB_REF says. Docker has to be logged
# in to the image's registry.
set -euo pipefail

[ "$#" -eq 1 ] || {
  echo "usage: $0 <image, without a tag>" >&2
  exit 2
}
image="$1"
[ "${GITHUB_REF:-}" = refs/heads/main ] || {
  echo "ERROR: appliancectl is published from main only, not from ${GITHUB_REF:-outside a workflow run}" >&2
  exit 1
}
cd "$(dirname "$0")/../../.."

[ -z "$(git status --porcelain -- appliancectl)" ] || {
  echo "ERROR: appliancectl/ has uncommitted changes, so it is not what HEAD names" >&2
  exit 1
}
commit="$(git rev-parse HEAD)"
scripts/ci/publish-appliancectl/build.sh "$commit"

# Docker's default builder cannot push one image for two platforms.
builder="$(docker buildx create --driver docker-container)"
trap 'docker buildx rm "$builder" >/dev/null' EXIT
# install-appliancectl.sh reads the revision label.
docker buildx build --builder "$builder" --platform linux/amd64,linux/arm64 --push --tag "$image:$commit" \
  --label org.opencontainers.image.source=https://github.com/fil-forge/infra-nodes \
  --label "org.opencontainers.image.revision=$commit" \
  --metadata-file appliancectl/dist/image.json \
  --file appliancectl/Dockerfile appliancectl/dist
digest="$(jq -er '."containerimage.digest"' appliancectl/dist/image.json)"
scripts/ci/publish-appliancectl/sign.sh "$image@$digest"
echo "published $image:$commit, $digest"

# Re-running an old workflow run must not take every machine back to its build,
# so the tag moves only while main still has this appliancectl/.
git fetch --quiet --depth 1 origin refs/heads/main
if [ "$(git rev-parse HEAD:appliancectl)" = "$(git rev-parse FETCH_HEAD:appliancectl)" ]; then
  docker buildx imagetools create --tag "$image:main" "$image@$digest"
else
  echo "main has another appliancectl/ by now; leaving the main tag to that commit's build"
fi
