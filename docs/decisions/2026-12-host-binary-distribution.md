# A node downloads the build of the commit it tracks, and verifies where it came from

The host commands are one Go program, `filone-host`. A node needs a compiled build of it for the
commit it is about to run. CI publishes one for every commit as an immutable GitHub release,
`build-<sha>`, with an attestation that this repository's `check` workflow built it from that
commit. `scripts/host/reconcile.sh` on the node downloads the build of the commit its ref points at,
verifies the attestation, and only then runs it.

## What the node trusts

Before this, a node trusted one thing: the git ref it tracks, which the ruleset on `main` protects.
That stays the only thing a person can use to change what a node runs.

A node never asks for "the latest release". Anyone with write access can publish a release, and
immutability stops edits to an existing release but does nothing about a new one. The node resolves
its ref to a commit and looks up that commit's release by name.

The download is then checked with `gh attestation verify`, pinned three ways:

- `--repo fil-forge/infra-nodes`: the attestation was made by a workflow run of this repository.
- `--signer-workflow …/.github/workflows/check.yml`: by the workflow that holds the build job.
- `--source-digest <sha>`: from exactly the commit the node is about to check out.

The commit pin carries the weight. The workflow pin matches a path and not a branch: the same
workflow run on another branch produces a valid attestation, signed at that branch, and only the
commit pin refuses it for a node tracking `main`. A binary built by hand has no attestation at all.

GitHub's own release attestation, which every immutable release gets, says only that an asset is the
one that was published. It says nothing about how the asset was built, so the node does not use it.

## No GitHub token on the node

`gh attestation verify` refuses to run without a login when it fetches the attestation itself. With
the attestation and the Sigstore trusted root both on disk it needs neither a token nor the network.

- The build job uploads the attestation as a release asset, `provenance.sigstore.jsonl`, beside the
  binaries, so the node fetches all of it with `curl` from a public release.
- The trusted root is committed as `scripts/host/sigstore-trusted-root.jsonl` and read from the
  commit being installed. It is reviewed like any other change, and a refreshed root reaches the
  nodes by being merged.

## The commit and its build arrive together

`reconcile.sh` does not reset the checkout. It fetches, resolves the ref, installs the build, and
runs `filone-host reconcile` with `FILONE_RECONCILE_COMMIT` set to the commit it verified.
The reconcile command resets the checkout to that commit and no other. Without the handoff, a merge
between the script's fetch and the command's own would leave a build running a newer commit's
configuration.

A commit whose release does not exist yet, because CI is still running or a check failed, leaves
the node on the commit it has: the installed build runs a normal pass there, so tokens are renewed
and stopped containers come back. A build that fails verification, or a release without its
attestation, fails the pass.

Builds live in the checkout's `bin/`, one file per commit, and `bin/filone-host` is a symlink
replaced with a rename. The other units start `bin/filone-host` at their own times, and each gets
either the old build or the new one. The build before the current one is kept, for a command still
running from it.

A host that is not a node yet has no `node.conf`, and bootstrap is itself a `filone-host` command.
`scripts/host/reconcile.sh install` covers that: it installs the build of the commit the clone is
at and runs nothing.

## Alternatives

- **Pin the binary's checksum in git, as the image digests are pinned.** A build cannot carry its
  own checksum in the commit it is built from, so every change would need a second commit, and
  between the two a node would run the old build against the new configuration.
- **Build on the node.** Nothing new to trust, but it puts a Go toolchain on every node and moves
  compile failures onto production hosts.
- **An OCI image on ghcr.** It reuses the pin machinery and has the same second commit. A program
  that manages the host would have to be copied out of the image to run.
- **Workflow artifacts.** Downloading one needs a token, and they expire.

## What it costs

- **`gh` on every node.** `reconcile.sh` installs the version pinned in `scripts/host/gh.env`,
  checksum-verified, because it has to verify a build before `filone-host` and its `install-tools`
  exist on the node.
- **A build per commit, and a tag per build.** The job runs on every push to `main`, including
  commits that change no Go, since the node looks a build up by commit. `build-*` tags are permanent;
  the node's fetch leaves them out.
- **A release can be blocked.** Anyone with write access can delete a release, or create
  `build-<sha>` first, and GitHub never lets that tag name be used again. The node fails closed and
  stays on its previous commit, and the way out is a new commit. A tag ruleset limiting `build-*` to
  the workflow would close this; it is not in place.
- **A pass now needs GitHub before it does anything.** The reconcile command reports Postgres's
  WAL position before its own fetch, so that a pass that fails later still measures it. The script's
  fetch comes first now, and a pass that cannot reach GitHub ends before that report.
- **The trusted root goes stale.** Sigstore rotates its keys rarely. When it does, new builds fail
  verification until `scripts/host/sigstore-trusted-root.jsonl` is regenerated and merged. The
  runbook says how.

## What was tested

The flow was first run in a scratch repository: a published release refused a replaced asset, an
added asset, and a moved or deleted tag; a locally built binary and a build from another branch
both failed verification against `main`'s commit; and verification passed with no token and no
network.
