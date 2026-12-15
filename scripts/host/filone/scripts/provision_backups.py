"""Store the access key this node writes its Postgres and OpenBao backups with,
and where it writes them, then check that the key can write there.

Central mints the key and hands back a single-use wrapping token, as it does
for the seal token. This script asks for that token, exchanges it at the
central OpenBao, and stores what comes back in this node's own OpenBao at
filone/backup-target: the key pair (access_key_id, secret_access_key) and the
target central minted it for (bucket, key_prefix, aws_region). The backup jobs
read all five from there, so the key and the target cannot disagree, and the
key exists on disk only under the node's seal.

It then runs check-backup-target.py, which writes a small object with the
stored key, so a key that cannot write fails here rather than at the first
backup. Once that write succeeds it uploads the first OpenBao snapshot with
snapshot-openbao.py and enables filone-openbao-snapshot.timer, which takes
one daily from then on.

provision-platform.py runs this on a new node. Run it by hand, as root in an
SSM session or on the host, to add the key to a node provisioned before it
existed, or with --replace after central reissued the key.

Does nothing on a node whose node.env sets FILONE_TAKES_BACKUPS=false. On a
node that already holds a key it stores nothing unless --replace is given, and
checks the key it holds.

Usage:
  scripts/host/provision-backups.py [--replace]
"""

from __future__ import annotations

import json
import re
from typing import Any

from filone import lib, node, openbao
from filone.node import Node
from filone.system import Die, Host

# The five fields central wraps, access_key_id first because it is the field
# bao_put_if_absent looks up.
FIELDS = ("access_key_id", "secret_access_key", "bucket", "key_prefix", "aws_region")


def run_script(n: Node, name: str) -> None:
    """Run another host script by its entry point, stopping where it fails, as set -e did.

    Bash exited with the script's status and only the script's own message;
    this adds an ERROR line naming it.
    """
    result = n.h.run(f"{n.checkout}/scripts/host/{name}", stdout="pass", stderr="pass")
    if not result.ok:
        raise Die(f"{name} failed (exit {result.status})", result.status)


def substituted(n: Node, path: str, field: str) -> str:
    """bao_get as `echo "... $(bao_get ...)"` saw it.

    A die inside $(...) ended only the subshell: its ERROR line went to
    stderr and the echo went on with an empty value.
    """
    try:
        return openbao.bao_get(n, path, field)
    except Die as error:
        n.h.warn(f"ERROR: {error.message}")
        return ""


def check_and_start_snapshots(n: Node) -> None:
    """Check the stored key can write, take the first snapshot, and enable the daily one.

    Once the stored key has written to the target, and not before: a timer
    enabled on a node whose key cannot write would fail every day until the
    stale-snapshot alert noticed. The first snapshot runs here, in the
    foreground, so a host token that cannot take one stops this script at the
    prompt, and the alert has a value to watch from the start.
    """
    h = n.h
    run_script(n, "check-backup-target.py")
    run_script(n, "snapshot-openbao.py")
    # The timer may not be on the box yet: this can run before the first
    # reconcile pass has installed the checkout's units.
    node.sync_systemd_units(h, n.checkout)
    timer = openbao.SNAPSHOT_TIMER
    if not h.run("systemctl", "enable", "--now", timer, stdout="devnull", stderr="pass").ok:
        raise Die(f"could not enable {timer}")
    h.say(f"  {timer} enabled")


def unwrapped_fields(h: Host, body: str, region_label: str | None) -> list[str] | None:
    """The five fields of central's response as name/value pairs, or None after saying why.

    The key prefix has to be this node's region: central's writer for a region
    can write only under that region's key prefix, so a key minted for another
    region is a token delivered to the wrong node. The bucket and AWS region
    end up in the upload URL, so they are held to the forms S3 accepts.

    The bash version ran a python3 one-liner whose stderr was the reason, a
    traceback where the response was not JSON at all, and whose NUL-separated
    output was read back into ten words; a value holding a NUL came back as
    more than ten, with no reason given.
    """
    try:
        data: Any = json.loads(body).get("data") or {}
        missing = [n for n in FIELDS if not isinstance(data.get(n), str) or not data[n]]
    except (ValueError, AttributeError) as error:
        h.warn(f"{type(error).__name__}: {error}")
        return None
    if missing:
        h.warn("the unwrapped response lacks " + ", ".join(missing))
        return None
    if region_label is None:
        h.warn("KeyError: 'REGION_LABEL'")
        return None
    if data["key_prefix"] != region_label + "/":
        h.warn(
            "central minted the key for key prefix "
            + data["key_prefix"]
            + ", but this node is "
            + region_label
            + " and writes only under "
            + region_label
            + "/"
        )
        return None
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]", data["bucket"]):
        h.warn("central sent a bucket name S3 does not accept: " + data["bucket"])
        return None
    if not re.fullmatch(r"[a-z]{2}(-[a-z]+)+-[0-9]", data["aws_region"]):
        h.warn("central sent an AWS region that is not one: " + data["aws_region"])
        return None
    if any("\0" in data[n] for n in FIELDS):
        return None
    pairs: list[str] = []
    for name in FIELDS:
        pairs += [name, data[name]]
    return pairs


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the wrapping token; openbao.read_secret, the terminal, by default."""
    replace = False
    for arg in argv:
        if arg == "--replace":
            replace = True
        elif arg in ("-h", "--help"):
            h.write_out(__doc__ or "")
            return 0
        else:
            raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    if not node.node_takes_backups(n):
        h.say(
            f"  {n.node_dir}/node.env sets FILONE_TAKES_BACKUPS=false,",
            "  so this node takes no backups and needs no backup key",
        )
        return 0

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    path = lib.BACKUP_PATH

    if openbao.bao_has(n, path, "access_key_id") and not replace:
        h.say(
            f"  backup key already stored: access key {substituted(n, path, 'access_key_id')}",
            "  run with --replace after central reissues it",
        )
        check_and_start_snapshots(n)
        return 0

    h.say(
        "  Central runs 'make mint-appliance-credentials' in infra-central and hands back a",
        "  wrapping token for the backup key. Paste it here; it is not echoed.",
        "  Exchanging it spends it, and what comes back is stored in this node's OpenBao.",
    )
    wrapping_token = (reader or openbao.read_secret)(h, "backup-key wrapping token: ")
    h.say("")
    if not wrapping_token:
        raise Die("no wrapping token given")

    # On success this holds the secret access key, so it is never printed.
    body = openbao.unwrap_at_central(n, wrapping_token, "--reissue-backup-key")
    del wrapping_token

    # All five fields are stored, as name/value pairs for the KV write.
    fields = unwrapped_fields(h, body, h.env.get("REGION_LABEL"))
    del body
    if fields is None:
        raise Die(
            "nothing was stored, for the reason above. The wrapping token is spent and\n"
            "       the key it carried is live in IAM, so ask central to re-mint the region it\n"
            "       was minted for with MINT_ARGS=--reissue-backup-key, which deletes it."
        )

    if replace:
        openbao.bao_replace_fields(n, path, *fields)
    else:
        openbao.bao_put_if_absent(n, path, *fields)
    del fields

    # One echo of four substitutions, each run before it prints.
    access_key = substituted(n, path, "access_key_id")
    bucket = substituted(n, path, "bucket")
    key_prefix = substituted(n, path, "key_prefix")
    aws_region = substituted(n, path, "aws_region")
    h.say(f"  stored access key {access_key} for s3://{bucket}/{key_prefix} in {aws_region}")

    check_and_start_snapshots(n)
    return 0
