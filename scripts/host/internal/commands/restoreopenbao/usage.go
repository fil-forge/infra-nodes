package restoreopenbao

// usage is the script's header comment, which -h prints.
const usage = `Restore this node's OpenBao from a raft snapshot, into an empty raft
directory.

For a node whose OpenBao store is lost: the control storage failed, the raft
directory is corrupt, or the host was rebuilt. Restores the store and nothing
else. provision-platform.sh, run next, brings back what lives outside it: the
host token, a snapshot of the restored store, Ingot's region-key token, and
the platform.

The snapshot file has to be in /run/fil-one/bao, the tmpfs mounted into the
OpenBao container as /openbao/logs, so it never lands on a disk on this host.
It is deleted once the restore succeeds. The raft directory has to be empty or
missing, unless --move-aside-damaged-store is given: the store in it then moves
to openbao.damaged-<UTC timestamp> next to it, once OpenBao has stopped.
openbao-restore-cleanup.sh deletes it once the node checks out. Nothing here
deletes a store.

What it does, in order:
  1. Disables the reconcile, snapshot and seal-token-renew timers. It never
     re-enables them, so a half-restored node takes no snapshot and no deploy.
  2. Stops the apps and the OpenBao container, and moves the damaged store
     aside when asked to.
  3. Claims a seal token from central when none is on disk. This one prompt
     is the only one, and it comes only after an outage of 72 hours or more,
     or on a rebuilt host.
  4. Starts OpenBao on the empty directory, initialises a throwaway store,
     restores the snapshot over it and waits until the snapshot's store is
     unsealed. The throwaway store's credentials are never printed.
  5. Moves aside a host token the restored store rejects, so
     provision-platform.sh mints a new one.

Uploads nothing: the first snapshot of the restored store is the one
provision-platform.sh takes, once the host token works again.

Usage:
  scripts/host/restore-openbao.sh [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>
`
