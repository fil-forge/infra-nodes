#!/usr/bin/env bash
# Publish <dist dir>/* as the immutable release build-<commit>: the build of
# filone-host a node downloads for that commit.
#
#   GH_TOKEN, GITHUB_REPOSITORY  as GitHub Actions sets them
#   scripts/ci/check/publish-host-binary.sh <commit sha> <dist dir>
#
# Safe to re-run. A commit that already has its release is left alone: the
# release is immutable, and a second build could only differ from it. A draft
# left by a run that died before publishing is removed first, because a draft
# does not reserve the tag and `gh release create` would add another beside it.
#
# Fails when the published release is not immutable, which is a repository
# setting. A release that can be edited is one a node must not trust to stay
# what was built.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 <commit sha> <dist dir>" >&2
  exit 2
fi
commit="$1"
dist="$2"
tag="build-$commit"

[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || { echo "::error::'$commit' is not a full commit sha"; exit 1; }
for asset in filone-host-linux-amd64 filone-host-linux-arm64 provenance.sigstore.jsonl; do
  [ -s "$dist/$asset" ] || { echo "::error::$dist/$asset is missing or empty"; exit 1; }
done

# gh prints the error body on stdout, so the exit status decides, and only a
# 404 means the release does not exist yet.
if response="$(gh api "repos/$GITHUB_REPOSITORY/releases/tags/$tag" 2>&1)"; then
  echo "$tag was published at $(jq -er .published_at <<<"$response"); nothing to do"
  exit 0
elif ! grep -q 'HTTP 404' <<<"$response"; then
  echo "::error::could not ask whether $tag is published: $response"
  exit 1
fi

# Drafts are not found by tag. A leftover is recent, so the first page has it.
drafts="$(gh api "repos/$GITHUB_REPOSITORY/releases?per_page=100" \
  --jq ".[] | select(.draft and .tag_name == \"$tag\") | .id")"
for draft_id in $drafts; do
  echo "removing leftover draft $draft_id of $tag"
  gh api --method DELETE "repos/$GITHUB_REPOSITORY/releases/$draft_id"
done

# A draft first: an immutable release takes no assets once published.
gh release create "$tag" --draft --target "$commit" --title "$tag" \
  --notes "filone-host built from $commit. scripts/host/reconcile.sh installs it on a node." \
  "$dist"/filone-host-linux-amd64 "$dist"/filone-host-linux-arm64 "$dist"/provenance.sigstore.jsonl
gh release edit "$tag" --draft=false

immutable="$(gh api "repos/$GITHUB_REPOSITORY/releases/tags/$tag" --jq .immutable)"
if [ "$immutable" != true ]; then
  echo "::error::$tag was published but is not immutable; turn on release immutability in the repository's settings, then delete this release and re-run"
  exit 1
fi
echo "published $tag"
