#!/usr/bin/env bash
# Build appliancectl for both appliance platforms into appliancectl/dist. The
# binaries are static, so they run on any appliance's distribution.
#
#   scripts/ci/publish-appliancectl/build.sh <version, which `appliancectl version` prints>
set -euo pipefail

[ "$#" -eq 1 ] || {
  echo "usage: $0 <version>" >&2
  exit 2
}
cd "$(dirname "$0")/../../../appliancectl"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOWORK=off \
    go build -trimpath -ldflags "-s -w -X main.version=$1" -o "dist/linux_$arch/appliancectl" .
done
