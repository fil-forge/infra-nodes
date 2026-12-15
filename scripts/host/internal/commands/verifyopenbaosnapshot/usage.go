package verifyopenbaosnapshot

// usage is the script's header comment, which -h prints.
const usage = `Check that an OpenBao snapshot restores, unseals and holds this node's
identities, without touching the node's own OpenBao.

Restores the snapshot into a throwaway OpenBao container, filone-openbao-verify,
started from the node's pinned image with the node's own bao.hcl and seal
token. The container's storage is a scratch directory on the /run tmpfs and it
publishes no ports. It unseals through central exactly as the node's OpenBao
would after a restore, so a snapshot that passes here restores on the node.

Then asks for the root token from 1Password that was valid when the snapshot
was taken, and compares each Piri's and Ingot's DID in the snapshot with the one
the node's OpenBao holds. Exits non-zero when an identity differs or is
missing from the snapshot, because a restore from it would lose that identity.

Runs while the node keeps serving: it never stops a container, touches the
live store or the timers, or uploads anything. The throwaway container, its
scratch directory and the copy of the seal token are removed on exit, whether
the check passed, failed or was interrupted. The snapshot file is left for the
operator to delete.

Usage:
  scripts/host/verify-openbao-snapshot.sh <snapshot file>
`
