package provisionbackups

// usage is the script's header comment, which -h prints.
const usage = `Store the access key this node writes its Postgres and OpenBao backups with,
and where it writes them, then check that the key can write there.

Central mints the key and hands back a single-use wrapping token, as it does
for the seal token. This script asks for that token, exchanges it at the
central OpenBao, and stores what comes back in this node's own OpenBao at
filone/backup-target: the key pair (access_key_id, secret_access_key) and the
target central minted it for (bucket, key_prefix, aws_region). The backup jobs
read all five from there, so the key and the target cannot disagree, and the
key exists on disk only under the node's seal.

It then runs check-backup-target.sh, which writes a small object with the
stored key, so a key that cannot write fails here rather than at the first
backup. Once that write succeeds it uploads the first OpenBao snapshot with
snapshot-openbao.sh and enables filone-openbao-snapshot.timer, which takes
one daily from then on.

provision-platform.sh runs this on a new node. Run it by hand, as root in an
SSM session or on the host, to add the key to a node provisioned before it
existed, or with --replace after central reissued the key.

Does nothing on a node whose node.env sets FILONE_TAKES_BACKUPS=false. On a
node that already holds a key it stores nothing unless --replace is given, and
checks the key it holds.

Usage:
  scripts/host/provision-backups.sh [--replace]
`
