"""Check that this node's backup key can write to its backup target.

Reads the key pair and the target from filone/backup-target and puts a small
object at <key_prefix>provisioning-check/<UTC timestamp> with that key, over
the HTTPS endpoint the backup jobs use. A 200 means the key is live, the
bucket and AWS region are right, the writer's policy allows the key prefix,
and the put meets the bucket's TLS-only policy and Object Lock's demand for a
checksum.

The writer can neither read nor delete, so the object stays. Object Lock keeps
it for 35 days on prod and 7 on staging, and the bucket's lifecycle removes it
a day later, as it does every backup.

provision-backups.py runs this after it stores the key, and on a node that
already holds one. Run it by hand, as root, to check the key at any time.

Usage:
  scripts/host/check-backup-target.py
"""

from __future__ import annotations

import random
import string
import time

from filone import lib, openbao
from filone import node as node_mod
from filone.system import Die, Host


def main(h: Host, argv: list[str]) -> int:
    first = argv[0] if argv else ""
    if first in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if first:
        raise Die(f"unknown option: {first}")

    n = node_mod.load(h)

    if not node_mod.node_takes_backups(n):
        raise Die(
            f"{n.node_dir}/node.env sets FILONE_TAKES_BACKUPS=false, so this node has\n"
            "       no backup target to check"
        )
    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    target = lib.load_backup_target(n)

    timestamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime(h.clock()))
    object_key = f"{target.key_prefix}provisioning-check/{timestamp}"

    # Where mktemp put it. The body holds nothing secret.
    body_file = _temp_name(h)
    try:
        h.files.write(body_file, f"provisioning check from {n.name} at {timestamp}", 0o600)

        h.say(
            f"  putting s3://{target.bucket}/{object_key} in {target.aws_region}"
            f" with access key {target.access_key_id}"
        )

        put = lib.s3_put_file(h, target, body_file, object_key, "text/plain")
    finally:
        h.files.remove(body_file)
    access_key_id, bucket = target.access_key_id, target.bucket
    del target

    if put.ok:
        h.say("  the backup key can write to its target")
        return 0

    if put.status == "403":
        if put.error.startswith("InvalidAccessKeyId"):
            raise Die(
                f"S3 does not know access key {access_key_id}: {put.error}\n"
                "       Central deleted it, most likely by reissuing the backup key:"
                " claim the new\n"
                "       one with scripts/host/provision-backups.py --replace."
            )
        raise Die(
            f"S3 refused the put (HTTP 403, {put.error or 'no error code'}).\n"
            f"       Central's writer for {n.var('REGION_LABEL')} cannot write"
            f" s3://{bucket}/{object_key}.\n"
            "       Check the writer's policy with scripts/check-appliance-backup-access.sh in\n"
            "       infra-central."
        )
    raise Die(
        f"S3 answered HTTP {put.status} ({put.error or 'no error code'}) to the put to\n"
        f"       s3://{bucket}/{object_key}"
    )


def _temp_name(h: Host) -> str:
    """A name mktemp would pick: tmp.XXXXXXXXXX in $TMPDIR, else /tmp, not yet taken."""
    directory = h.env.get("TMPDIR") or "/tmp"
    alphabet = string.ascii_letters + string.digits
    while True:
        path = f"{directory.rstrip('/')}/tmp.{''.join(random.choices(alphabet, k=10))}"
        if not h.files.exists(path):
            return path
