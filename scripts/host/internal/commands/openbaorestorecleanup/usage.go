package openbaorestorecleanup

// usage is the script's header comment, which -h prints.
const usage = `Delete what an OpenBao restore or a restore drill left on this node, once it
runs on a restored store again:

- the openbao.damaged-* directories the damaged store was moved to before a
  restore;
- the openbao-drill-* directories simulate-openbao-loss.sh created;
- the seal-token.expired-* and bao-token.rejected-* files moved aside during a
  restore.

A damaged or drill directory may hold the only copy of a store, and a drill
directory also holds the rollback.sh that puts that store back. The script
therefore refuses unless OpenBao runs unsealed on a raft directory that is not
empty, lists what it will delete, and asks the operator to type the node's
name first.

A drill's marker object sits in a staging bucket, not on the node, and is
deleted from the laptop as docs/runbook/restore-openbao-from-snapshot.md
describes.

Usage:
  scripts/host/openbao-restore-cleanup.sh
`
