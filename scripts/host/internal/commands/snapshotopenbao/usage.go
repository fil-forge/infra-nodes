package snapshotopenbao

// usage is the script's header comment, which -h prints.
const usage = `Take a raft snapshot of this node's OpenBao and push it to the backup target.

The snapshot goes up as OpenBao writes it. OpenBao encrypts every value before
it reaches raft, and central's appliance-unseal-<region> key wraps the root
key, so a snapshot cannot be read without the unseal key held at central.
Storage paths (mount paths, policy names, secret names) stay in plaintext.

Each snapshot goes to <key_prefix>openbao/<UTC timestamp>.snap under its own
key. The node's backup key can put but not read or delete. The bucket keeps
versions and locks each one in compliance mode, so a put to a key that already
exists adds a version and leaves the earlier one in place. Central sets how
long a snapshot is kept, as appliance_backups.retention_days in the stage's
platform config: 35 days on prod and 7 on staging, as
fil-forge/infra-central#588 sets it, after which the bucket expires it. A
staging snapshot taken before that change applied keeps its 35-day lock.

Runs from filone-openbao-snapshot.timer once a day, and from
request_openbao_snapshot after anything writes to OpenBao. Run it by hand, as
root, to take one now. It takes no deploy lock: deploys that hold the lock
start it, and it reads OpenBao without changing the checkout or the node.
Runs take a lock of their own instead, so one started by hand or by
provision-backups.sh waits for the timer's rather than overlapping it.

Usage:
  scripts/host/snapshot-openbao.sh
`
