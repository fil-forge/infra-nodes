#!/usr/bin/env bash
# Install the latest appliancectl built from main.
#
#   sudo scripts/host/install-appliancectl.sh
#
# Every reconcile pass runs this. CI publishes an image on each merge that
# changes appliancectl/ and moves its `main` tag; this pulls that tag and, when
# it is not the installed image, installs it. The ref this machine's checkout
# tracks plays no part.
#
# Only an image signed by the publish workflow running on main is installed. One
# that cannot be verified, because it is not signed by that or because the
# signing service does not answer, is refused.
#
# When the image cannot be had or is refused, the installed binary stays in
# place and this exits non-zero; the next pass tries again. appliancectl.prom,
# for Alloy's textfile collector, says which commit is installed, when a check
# last succeeded and whether the latest image was refused.
#
# The binary is not run here. docs/appliancectl.md says what a machine trusts
# when it installs one.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  "") ;;
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "usage: install-appliancectl.sh" ;;
esac

# shellcheck source=cosign.env
. "$(dirname "$(readlink -f "$0")")/cosign.env"

IMAGE=ghcr.io/fil-forge/infra-nodes/appliancectl
REPOSITORY=fil-forge/infra-nodes
WORKFLOW=.github/workflows/publish-appliancectl.yml
REF=refs/heads/main
VERSIONS=/usr/local/lib/fil-one/appliancectl
LINK=/usr/local/bin/appliancectl

filone_init
take_deploy_lock

PROM="$FILONE_METRICS_DIR/appliancectl.prom"

# The digest of the image the installed binary came from, which names its
# directory. The commit it was built from is in a file beside the binary.
installed_digest() {
  local target
  if target="$(readlink "$LINK")" && [ -s "$target" ]; then
    basename "$(dirname "$target")"
  else
    echo none
  fi
}
installed_commit() { cat "$VERSIONS/$(installed_digest)/commit" 2>/dev/null || echo none; }

# Written aside and moved, so a scrape never reads half a file. What this pass
# did not find out keeps its last value, and 0 without one.
last_reported() { awk -v name="$1" '$1 == name { print $2 }' "$PROM" 2>/dev/null || true; }
checked_at=""
refused=""
report() {
  local tmp
  [ -n "$checked_at" ] || checked_at="$(last_reported filone_appliancectl_last_check_timestamp)"
  [ -n "$refused" ] || refused="$(last_reported filone_appliancectl_refused)"
  tmp="$(mktemp "$FILONE_METRICS_DIR/.appliancectl.XXXXXX")"
  {
    echo "# HELP filone_appliancectl_info The commit the installed appliancectl was built from."
    echo "# TYPE filone_appliancectl_info gauge"
    echo "filone_appliancectl_info{commit=\"$(installed_commit)\"} 1"
    echo "# HELP filone_appliancectl_last_check_timestamp Unix time this machine last had the latest appliancectl from main."
    echo "# TYPE filone_appliancectl_last_check_timestamp gauge"
    echo "filone_appliancectl_last_check_timestamp ${checked_at:-0}"
    echo "# HELP filone_appliancectl_refused Whether the latest image was refused, because it could not be verified as built from main."
    echo "# TYPE filone_appliancectl_refused gauge"
    echo "filone_appliancectl_refused ${refused:-0}"
  } >"$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$PROM"
}

# Each call to Docker has a deadline: reconcile holds the deploy lock meanwhile.
image_id() { timeout -k 5 30 docker image inspect -f '{{.Id}}' "$IMAGE:main" 2>/dev/null; }

container=""
staging=""
old_image=""
finish() {
  [ -z "$container" ] || timeout -k 5 30 docker rm "$container" >/dev/null || true
  [ -z "$staging" ] || rm -rf "$staging"
  [ -z "$old_image" ] || [ "$old_image" = "$(image_id)" ] ||
    timeout -k 5 30 docker image rm "$old_image" >/dev/null 2>&1 || true
  report
}
trap finish EXIT

# Whether the publish workflow, running on main in this repository, signed the
# image. The identity is the workflow file and ref the job was defined in; the
# last two are the repository and ref of the run, which differ from it only if
# that workflow ever becomes callable from others.
verify() { # verify <digest>
  timeout -k 5 180 docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp -e HOME=/tmp "$COSIGN_IMAGE" verify --timeout 60s \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity "https://github.com/$REPOSITORY/$WORKFLOW@$REF" \
    --certificate-github-workflow-repository "$REPOSITORY" \
    --certificate-github-workflow-ref "$REF" \
    "$IMAGE@sha256:$1" >/dev/null
}

previous="$(installed_digest)"
# The pulled image stays, so a pass with nothing new fetches no layers.
old_image="$(image_id)" || old_image=""
pulled="$(timeout -k 5 120 docker pull "$IMAGE:main")" ||
  die "could not pull $IMAGE:main; the installed appliancectl stays: $(installed_commit)"
latest="$(sed -n 's/^Digest: sha256://p' <<<"$pulled")"
# It names a directory below.
[[ "$latest" =~ ^[0-9a-f]{64}$ ]] || die "docker pull did not say which digest $IMAGE:main has"

if [ "$latest" != "$previous" ]; then
  verify "$latest" || {
    refused=1
    die "refused $IMAGE@sha256:$latest: could not verify that $WORKFLOW built it on main.
       The installed appliancectl stays: $(installed_commit)"
  }
  # By digest from here on, so that what is installed is what was verified.
  commit="$(timeout -k 5 30 docker image inspect \
    -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$IMAGE@sha256:$latest")" ||
    die "could not inspect $IMAGE@sha256:$latest"
  [[ "$commit" =~ ^[0-9a-f]{40}$ ]] || die "$IMAGE@sha256:$latest does not say which commit it was built from"
  echo "==> installing appliancectl ${commit:0:8}"
  # The image has no command of its own, and create wants one. It never runs.
  container="$(timeout -k 5 30 docker create "$IMAGE@sha256:$latest" /appliancectl)" ||
    die "could not open $IMAGE@sha256:$latest"
  install -d -m 0755 "$VERSIONS"
  staging="$(mktemp -d "$VERSIONS/.new.XXXXXX")"
  timeout -k 5 30 docker cp "$container:/appliancectl" "$staging/appliancectl" >/dev/null ||
    die "could not copy appliancectl out of $IMAGE@sha256:$latest"
  [ -s "$staging/appliancectl" ] || die "appliancectl in $IMAGE@sha256:$latest is empty"
  echo "$commit" >"$staging/commit"
  chmod 0755 "$staging/appliancectl" "$staging"
  rm -rf "${VERSIONS:?}/$latest"
  mv "$staging" "$VERSIONS/$latest"
  staging=""
  # Replaced in one step, so a command started meanwhile finds one or the other.
  ln -sfn "$VERSIONS/$latest/appliancectl" "$LINK.new"
  mv -f "$LINK.new" "$LINK"

  # Keep the version just replaced, for an operator to go back to by hand, and
  # no older one.
  for old in "$VERSIONS"/*/; do
    old="$(basename "$old")"
    [ "$old" = "$latest" ] || [ "$old" = "$previous" ] || rm -rf "${VERSIONS:?}/$old"
  done
fi
refused=0
checked_at="$(date +%s)"
