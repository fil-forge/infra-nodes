package simulateopenbaoloss

// usage is the script's header comment, which -h prints.
const usage = `Put a staging node into the state a lost OpenBao store leaves it in,
for a restore drill. Moves things aside and deletes nothing, and prints the
commands that put them back.

Without options it simulates a failed control storage on a node that comes
back within hours: the raft directory is moved aside and an empty one takes
its place, while the seal token and the host token on the root disk stay
where they are.

With --lose-root-disk-tokens it simulates an outage of 72 hours or more, or a
rebuilt host: both tokens are moved aside too. The restore then needs a seal
token reissued by central, and provision-platform.sh mints a new host token.

Everything moved goes into $FILONE_CONTROL_DIR/openbao-drill-<UTC timestamp>/,
together with rollback.sh, which puts the original store back. A copy of the
host token goes there in either mode, because the restore can replace it and a
rollback to the original store needs the one that store issued.
openbao-restore-cleanup.sh deletes these directories once the drill is over.

Disables the reconcile, snapshot and seal-token-renew timers and stops the
apps and OpenBao. Asks the operator to type the node's name before it changes
anything.

Usage:
  scripts/host/simulate-openbao-loss.sh [--lose-root-disk-tokens]
`
