#!/usr/bin/env bash
# Put the build of the commit this node tracks in place, then run it.
#
# Started by filone-reconcile.service every five minutes. The host commands are
# one Go program, filone-host, and CI publishes a build of it for every commit:
# the release build-<sha> of this repository. This script is the part that has
# to work before any build is on the node:
#
#   1. fetch, and resolve FILONE_GIT_REF to a commit
#   2. download that commit's build and verify that this repository's check
#      workflow built it from exactly that commit
#   3. point bin/filone-host at it
#   4. run `filone-host reconcile`, handing it the commit to check out
#
# The checkout itself is not touched here: the reconcile command resets it, so
# the commit and its build arrive together.
#
# A commit whose build is not published yet leaves the node where it is: the
# installed build runs a pass on the commit already checked out, so stopped
# containers still come back and the tokens are still renewed.
# host_binary_pending_since_timestamp says since when the node has waited. A
# build that fails verification, or a release that is incomplete, fails the
# pass.
#
# Verification needs no GitHub token. The attestation is the release's own
# provenance.sigstore.jsonl, checked against the Sigstore trusted root
# committed beside this script, read from the commit being installed.
# docs/decisions/2026-12-host-binary-distribution.md says why.
#
#   scripts/host/reconcile.sh [arguments for filone-host reconcile]
#   scripts/host/reconcile.sh install
#
# `install` is for a host that is not a node yet: it installs the build of the
# commit this checkout is at as bin/filone-host and runs nothing, so bootstrap,
# which is a filone-host command, has a program to run from.
#
# Needs bash, git, curl, tar and sha256sum. It installs the gh it needs itself,
# pinned in gh.env.
set -euo pipefail

REPO=fil-forge/infra-nodes
# The job that builds and attests lives in this workflow. A build signed by any
# other workflow of this repository is refused.
SIGNER_WORKFLOW="$REPO/.github/workflows/check.yml"
TRUSTED_ROOT_PATH=scripts/host/sigstore-trusted-root.jsonl

die() {
  echo "ERROR: $*" >&2
  exit 1
}

main() {
  case "$(uname -m)" in
    x86_64) ARCH=amd64 ;;
    aarch64 | arm64) ARCH=arm64 ;;
    *) die "unsupported host architecture '$(uname -m)'; expected x86_64 or aarch64" ;;
  esac

  if [ "${1:-}" = install ]; then
    install_only
    return
  fi

  # systemd passes node.conf as the environment; a run by hand reads it here.
  # shellcheck source=/dev/null
  [ -n "${FILONE_CHECKOUT:-}" ] || . /etc/fil-one/node.conf
  [ -n "${FILONE_CHECKOUT:-}" ] || die "FILONE_CHECKOUT not set in /etc/fil-one/node.conf"
  [ -n "${FILONE_NODE:-}" ] || die "FILONE_NODE not set in /etc/fil-one/node.conf"
  CHECKOUT="$FILONE_CHECKOUT"
  local ref="${FILONE_GIT_REF:-main}"
  start_work

  # Refuse to move a checkout with hand edits, before the build is swapped:
  # the reconcile command refuses too, and by then a new build would be
  # running the old commit's files.
  if ! git -C "$CHECKOUT" diff --quiet || ! git -C "$CHECKOUT" diff --cached --quiet; then
    git -C "$CHECKOUT" status --short --untracked-files=no >&2
    die "$CHECKOUT has uncommitted changes to tracked files; not reconciling"
  fi

  # Branches and tags, without the build-<sha> tag every release leaves behind:
  # one per commit, and nothing on a node reads them. --no-tags stops git from
  # following them on its own; the refspec brings the other tags.
  git -C "$CHECKOUT" fetch --quiet --force --no-tags origin \
    '+refs/heads/*:refs/remotes/origin/*' '+refs/tags/*:refs/tags/*' '^refs/tags/build-*'

  # origin/<ref> for a branch. A tag or a commit sha has no origin/ prefix.
  local target
  target="$(git -C "$CHECKOUT" rev-parse --verify --quiet "origin/$ref^{commit}" ||
    git -C "$CHECKOUT" rev-parse --verify --quiet "$ref^{commit}")" ||
    die "FILONE_GIT_REF '$ref' is not a branch, tag or commit of origin"

  # The pass matters more than its report, so every stamp below only warns.
  METRICS_DIR="$(metrics_dir)"

  local commit="$target"
  if [ -x "$BIN_DIR/filone-host-$target" ]; then
    # Verified when it was installed.
    stamp_pending 0
  elif build_published "$target"; then
    install_build "$target"
    echo "  installed the build of ${target:0:8}"
    stamp_pending 0
  else
    commit="$(active_commit)"
    [ -n "$commit" ] ||
      die "no build of ${target:0:8} is published yet and none is installed; https://github.com/$REPO/actions/workflows/check.yml shows whether it is on its way"
    echo "WARNING: no build of ${target:0:8} is published yet; staying on ${commit:0:8}" >&2
    stamp_pending "$(pending_since)"
  fi

  if [ "$commit" = "$target" ]; then
    activate "$target"
  fi

  rm -rf "$WORK"
  trap - EXIT
  FILONE_RECONCILE_COMMIT="$commit" exec "$BIN_DIR/filone-host" reconcile "$@"
}

# install_only: `reconcile.sh install`, for a host that is not a node yet.
# Bootstrap is a filone-host command and writes node.conf, so the first build
# has to arrive without either: this installs the build of the commit this
# checkout is at, and runs nothing.
install_only() {
  CHECKOUT="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)"
  start_work
  local commit
  commit="$(git -C "$CHECKOUT" rev-parse HEAD)"
  if [ ! -x "$BIN_DIR/filone-host-$commit" ]; then
    build_published "$commit" ||
      die "no build of ${commit:0:8} is published; https://github.com/$REPO/actions/workflows/check.yml shows whether it is on its way"
    install_build "$commit"
  fi
  activate "$commit"
  echo "installed $BIN_DIR/filone-host, the build of ${commit:0:8}"
}

start_work() {
  BIN_DIR="$CHECKOUT/bin"
  mkdir -p "$BIN_DIR"
  WORK="$(mktemp -d "$BIN_DIR/.fetch.XXXXXX")"
  trap 'rm -rf "$WORK"' EXIT
}

# build_published <commit>: download the commit's build. Fails when the commit
# has no release yet, and exits on any other answer.
#
# Only this much is asked as a question. A function called as an `if`
# condition runs without errexit, so install_build, where every step has to
# succeed, is called as a plain statement.
build_published() {
  local commit="$1" asset="filone-host-linux-$ARCH"
  local url="https://github.com/$REPO/releases/download/build-$commit/$asset" status
  status="$(download "$url" "$WORK/$asset")" || exit 1
  case "$status" in
    200) return 0 ;;
    404) return 1 ;;
    *) die "downloading $url answered HTTP $status" ;;
  esac
}

# install_build <commit>: verify the build build_published downloaded and keep
# it as bin/filone-host-<commit>.
install_build() {
  local commit="$1" asset="filone-host-linux-$ARCH"
  local base="https://github.com/$REPO/releases/download/build-$commit" status

  status="$(download "$base/provenance.sigstore.jsonl" "$WORK/provenance.sigstore.jsonl")"
  [ "$status" = 200 ] ||
    die "the release build-$commit has no provenance.sigstore.jsonl (HTTP $status); not installing its build"

  git -C "$CHECKOUT" show "$commit:$TRUSTED_ROOT_PATH" >"$WORK/trusted-root.jsonl" ||
    die "commit ${commit:0:8} has no $TRUSTED_ROOT_PATH to verify its build against"

  ensure_gh
  mkdir -p "$WORK/gh-config" "$WORK/gh-cache"
  # No login and no token, whatever the caller's environment holds.
  env -u GH_TOKEN -u GITHUB_TOKEN -u GH_ENTERPRISE_TOKEN \
    GH_CONFIG_DIR="$WORK/gh-config" XDG_CACHE_HOME="$WORK/gh-cache" \
    gh attestation verify "$WORK/$asset" \
    --repo "$REPO" \
    --signer-workflow "$SIGNER_WORKFLOW" \
    --source-digest "$commit" \
    --deny-self-hosted-runners \
    --bundle "$WORK/provenance.sigstore.jsonl" \
    --custom-trusted-root "$WORK/trusted-root.jsonl" ||
    die "the build in release build-$commit is not one $SIGNER_WORKFLOW made from $commit; not installing it"

  chmod 0755 "$WORK/$asset"
  mv -f "$WORK/$asset" "$BIN_DIR/filone-host-$commit"
}

# active_commit: the commit of the build bin/filone-host points at, which is
# the commit the installed build can run. Empty when none is installed.
active_commit() {
  local build
  build="$(readlink "$BIN_DIR/filone-host" 2>/dev/null || true)"
  case "$build" in
    filone-host-*) [ ! -x "$BIN_DIR/$build" ] || printf '%s' "${build#filone-host-}" ;;
  esac
}

# metrics_dir: where Alloy's textfile collector reads. The control volume is
# named in the node's node.env, which only filone-host reads in full.
metrics_dir() {
  local control
  # shellcheck source=/dev/null
  control="$(. "$CHECKOUT/nodes/$FILONE_NODE/node.env" >/dev/null 2>&1 && printf '%s' "${FILONE_CONTROL_DIR:-}")" || true
  printf '%s/state/metrics' "${control:-/mnt/fil-one/control}"
}

# download <url> <file>: prints the HTTP status. A request that gets no answer
# at all fails the pass.
download() {
  curl --silent --show-error --location --max-time 300 --output "$2" --write-out '%{http_code}' "$1" ||
    die "could not reach $1"
}

# activate <commit>: point bin/filone-host at that build with one rename, so a
# unit starting at that moment runs either the old build or the new one. Then
# drop every build but this one and the one before it.
activate() {
  local commit="$1" previous build
  previous="$(readlink "$BIN_DIR/filone-host" 2>/dev/null || true)"
  [ "$previous" = "filone-host-$commit" ] && return 0

  ln -s "filone-host-$commit" "$WORK/filone-host"
  mv -f "$WORK/filone-host" "$BIN_DIR/filone-host"

  for build in "$BIN_DIR"/filone-host-*; do
    case "${build##*/}" in
      "filone-host-$commit" | "$previous") ;;
      *) rm -f "$build" ;;
    esac
  done
}

# pending_since: when this node first found the build it wants missing. Kept
# in a file so the clock runs across passes, and across commits: a build
# pipeline that is broken stays broken for the next commit too.
pending_since() {
  [ -s "$BIN_DIR/.pending-since" ] || date +%s >"$BIN_DIR/.pending-since"
  cat "$BIN_DIR/.pending-since"
}

# stamp_pending <unix time | 0>: for Alloy's textfile collector. 0 while the
# node runs the build of the commit it tracks. A warning when it cannot be
# written.
stamp_pending() {
  local since="$1" name=host_binary_pending_since_timestamp
  [ "$since" != 0 ] || rm -f "$BIN_DIR/.pending-since"
  # Created by filone-host on its first pass, with the volume checks that
  # belong to it.
  [ -d "$METRICS_DIR" ] || return 0
  {
    printf '# HELP %s Unix time since which the node has waited for the build of the commit it tracks, 0 when it runs it.\n' "$name"
    printf '# TYPE %s gauge\n' "$name"
    printf '%s %s\n' "$name" "$since"
  } >"$WORK/host-binary.prom"
  chmod 0644 "$WORK/host-binary.prom"
  mv -f "$WORK/host-binary.prom" "$METRICS_DIR/host-binary.prom" ||
    echo "WARNING: could not write $METRICS_DIR/host-binary.prom" >&2
}

# ensure_gh: install the gh pinned in gh.env unless that version is the one on
# PATH. Fetched from its release and checksum-verified, as install-tools does
# for the node's other tools, but here, because this script has to verify a
# build before filone-host exists on the node.
ensure_gh() {
  local GH_VERSION GH_SHA256_LINUX_AMD64 GH_SHA256_LINUX_ARM64
  # shellcheck source=/dev/null
  . "$CHECKOUT/scripts/host/gh.env"

  local installed
  installed="$(gh --version 2>/dev/null | head -n 1 || true)"
  case "$installed" in "gh version $GH_VERSION "*) return 0 ;; esac

  local sha256="$GH_SHA256_LINUX_AMD64"
  [ "$ARCH" = amd64 ] || sha256="$GH_SHA256_LINUX_ARM64"
  local archive="gh_${GH_VERSION}_linux_${ARCH}.tar.gz" status
  local url="https://github.com/cli/cli/releases/download/v$GH_VERSION/$archive"

  echo "  installing gh $GH_VERSION"
  status="$(download "$url" "$WORK/$archive")"
  [ "$status" = 200 ] || die "downloading $url answered HTTP $status"
  local actual
  actual="$(sha256sum "$WORK/$archive")"
  [ "${actual%% *}" = "$sha256" ] ||
    die "$archive does not match the checksum pinned in scripts/host/gh.env"
  tar -xzf "$WORK/$archive" -C "$WORK" "${archive%.tar.gz}/bin/gh"
  install -m 0755 "$WORK/${archive%.tar.gz}/bin/gh" "${FILONE_GH_INSTALL_DIR:-/usr/local/bin}/gh"
}

main "$@"
