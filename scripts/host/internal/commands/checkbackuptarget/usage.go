package checkbackuptarget

// usage is the script's header comment, which -h prints.
const usage = `Check that this node's backup key can write to its backup target.

Reads the key pair and the target from filone/backup-target and puts a small
object at <key_prefix>provisioning-check/<UTC timestamp> with that key, over
the HTTPS endpoint the backup jobs use. A 200 means the key is live, the
bucket and AWS region are right, the writer's policy allows the key prefix,
and the put meets the bucket's TLS-only policy and Object Lock's demand for a
checksum.

The writer can neither read nor delete, so the object stays. Object Lock keeps
it for 35 days on prod and 7 on staging, and the bucket's lifecycle removes it
a day later, as it does every backup.

provision-backups.sh runs this after it stores the key, and on a node that
already holds one. Run it by hand, as root, to check the key at any time.

Usage:
  scripts/host/check-backup-target.sh
`
