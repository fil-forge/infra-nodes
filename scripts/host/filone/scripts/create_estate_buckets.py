"""Create the estate's buckets on this node's Ingot, set each one's default
encryption to "none" and read it back, and write the list the import service
assigns accounts from into the node's OpenBao at import-service#buckets.

The buckets are estate-p<first> onward, three digits each, <count> of them.
The count comes from the estate's size, which this node cannot read, so it is
an argument: docs/runbook/set-up-estate-buckets.md says how to work it out.

It runs with the tenant's short-lived admin key, read from the JSON Hilt
printed when it created the key, and refuses to start without one, with one
that never expires, or with one that lacks a permission it needs. The S3
calls run in a throwaway container of the import service's image on the
filone network, which reaches Ingot as the service does; the key goes in by
name, never in an argument. Each bucket's space comes from Ingot's own
database, where Hilt's answer to the creation was recorded.

Idempotent. A bucket the tenant already holds is left as it is, its
encryption set only when it does not already read "none", and a run that
stopped part way is finished by running it again. The list in OpenBao only
grows: a run whose list would drop, reorder or re-space a bucket already
listed stops before it creates anything, and an unchanged list is not
written. A bucket another tenant holds stops the run.

--dry-run makes only the reads: it lists the tenant's buckets and reads their
encryption and spaces, says what it would create, set and write, and changes
nothing. It needs the admin key all the same.

The service reads the list once, at start: scripts/host/deploy-import.py
renders it and recreates the service.

Usage:
  scripts/host/create-estate-buckets.py --count <n> --admin-key-file <file> [--first <n>] [--dry-run]
"""  # noqa: E501

from __future__ import annotations

from filone import estate, import_service, openbao
from filone.node import BAO_MOUNT, Node
from filone.system import DEVNULL, PASS, Die, Host

USAGE = (
    "usage: create-estate-buckets.py --count <n> --admin-key-file <file> [--first <n>] [--dry-run]"
)
PATH = estate.ESTATE_BUCKETS_BAO_PATH
FIELD = estate.ESTATE_BUCKETS_BAO_FIELD


def _tail(text: str, count: int) -> str:
    """$(tail -n <count> file) of a file holding text."""
    if not text:
        return ""
    body = text[:-1] if text.endswith("\n") else text
    return "\n".join(body.split("\n")[-count:]).rstrip("\n")


def main(h: Host, argv: list[str]) -> int:
    count = ""
    first = "1"
    key_file = ""
    dry_run = False
    args = list(argv)
    while args:
        arg = args[0]
        if arg in ("--count", "--first", "--admin-key-file"):
            # ${2:?$usage}: a missing or empty value stops the script with the
            # usage. Bash printed it as "<script>: line <n>: 2: <usage>".
            if len(args) < 2 or not args[1]:
                raise Die(USAGE)
            if arg == "--count":
                count = args[1]
            elif arg == "--first":
                first = args[1]
            else:
                key_file = args[1]
            args = args[2:]
        elif arg == "--dry-run":
            dry_run = True
            args = args[1:]
        elif arg in ("-h", "--help"):
            h.write_out(__doc__ or "")
            return 0
        else:
            raise Die(f"unexpected argument '{arg}'\n       {USAGE}")
    if not count:
        raise Die(USAGE)
    if not key_file:
        raise Die(f"no admin key. {USAGE}")

    names = estate.estate_bucket_names(first, count)
    if names is None:
        raise Die(
            f"--first {first} --count {count} does not name estate-p001 to estate-p999:"
            " both are whole\n"
            "       numbers from 1, and the last bucket's number has three digits."
        )
    names_text = "\n".join(names)

    # Before anything on the node is touched.
    key = estate.estate_admin_key_read(h, key_file)
    if not key.ok:
        raise Die(f"refusing to run with the admin key in {key_file}: {key.problem}")

    n = Node.load(h)

    h.say(f"=== estate buckets ({n.name}){': dry run' if dry_run else ''} ===")
    h.say(f"  admin key {key.key_id}, expiring {key.expires}")

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run deploy-platform.py first")
    if not openbao.bao_path_exists(n, PATH):
        raise Die(
            f"OpenBao has no {BAO_MOUNT}/{PATH} yet. Store the import service's\n"
            "       secrets first: docs/runbook/set-up-import-service.md."
        )

    image = import_service.import_service_image(n)
    if not h.run("docker", "image", "inspect", image, stdout=DEVNULL, stderr=DEVNULL).ok:
        raise Die(
            f"the import service's image {image} is not on this host;"
            " run scripts/host/deploy-import.py\n"
            "       first, which pulls it."
        )

    # The list already stored, if any. Checked by name before anything is
    # created, so a --first or --count that would drop or reorder a listed
    # bucket stops here.
    listed = ""
    if openbao.bao_has(n, PATH, FIELD):
        listed = openbao.bao_get(n, PATH, FIELD)
        why = estate.bucket_list_valid(listed)
        if why is not None:
            raise Die(f"OpenBao's {BAO_MOUNT}/{PATH}#{FIELD} is not a bucket list: {why}")
    # A valid list has a bucket on every line; an empty one has no names.
    listed_names = [estate.awk_fields(line)[0] for line in listed.split("\n") if listed]
    if not estate.bucket_list_extends("\n".join(listed_names), names_text):
        raise Die(
            f"OpenBao lists {len(listed_names)} buckets, from {listed_names[0]}\n"
            f"       to {listed_names[-1]}, and this run's {names[0]} to\n"
            f"       {names[-1]} does not keep them at its start."
            " The list only grows: start --first at\n"
            "       the list's first bucket and take a --count that reaches past its last."
        )

    h.say(f"  buckets {names[0]} to {names[-1]}, {len(names)} of them")

    # --- 1. Buckets and their encryption ------------------------------------

    h.say("[1/3] Buckets and their encryption")
    # The program's errors are kept in memory, where the bash version kept
    # them in a file in the secrets directory.
    s3 = estate.estate_s3(n, key.key_id, key.secret, dry_run, names)
    key.secret = ""
    results = s3.out
    if results:
        for line in results.split("\n"):
            # `while read -r line`: leading and trailing blanks go.
            h.say("  " + line.strip(" \t"))
    if not s3.ok:
        raise Die(
            f"the run stopped: {_tail(s3.stderr, 5)}\n"
            "       The buckets above are done, and running this again carries on from there."
        )
    answered = estate.count_lines(results)
    if answered != len(names):
        raise Die(f"the S3 calls answered for {answered} of {len(names)} buckets")

    # --- 2. Spaces ----------------------------------------------------------

    h.say("[2/3] Spaces")
    # A bucket a dry run would create has no space yet.
    present: list[str] = []
    for line in results.split("\n"):
        fields = estate.awk_fields(line)
        if fields and (len(fields) < 2 or fields[1] != "would-create"):
            present.append(fields[0])
    rows = estate.estate_bucket_spaces(h, present) if present else []

    entries: list[str] = []
    tenants: list[str] = []
    for bucket in present:
        row = next((row for row in rows if estate.awk_fields(row)[:1] == [bucket]), None)
        if row is None:
            raise Die(
                f"Ingot's database has no row for {bucket}, which the S3 calls report it holds"
            )
        _, space, tenant = estate.read_fields(row, 3)
        if not estate.SPACE_DID.fullmatch(space):
            raise Die(f"Ingot records '{space}' as {bucket}'s space, which is not a DID")
        entries.append(f"{bucket} {space}")
        tenants.append(tenant)
    listing = "\n".join(entries)

    if tenants:
        # sort -u, then $(...): an empty tenant sorts first and counts for nothing.
        unique = "\n".join(sorted(set(tenants))).rstrip("\n")
        if estate.count_lines(unique) != 1:
            raise Die(
                "the buckets belong to more than one tenant: " + (unique + "\n").replace("\n", " ")
            )
        if not unique.startswith("did:plc:"):
            raise Die(f"Ingot records the buckets' tenant as {unique}, which is not a Hilt tenant")
        h.say(f"  {len(present)} buckets, all of tenant {unique}")

    # --- 3. The list --------------------------------------------------------

    h.say(f"[3/3] The list in {BAO_MOUNT}/{PATH}#{FIELD}")
    if dry_run:
        would = sum(
            1 for line in results.split("\n") if estate.awk_fields(line)[1:2] == ["would-create"]
        )
        h.say(f"  dry run: would create {would} buckets and list {len(names)}; OpenBao lists")
        h.say(f"  {estate.count_lines(listed)} now. Nothing was created, set or written.")
        return 0

    why = estate.bucket_list_valid(listing)
    if why is not None:
        raise Die(f"the list this run made is not one the import service would read: {why}")
    if not estate.bucket_list_extends(listed, listing):
        raise Die(
            "a bucket OpenBao lists now has another space in Ingot, so the list would change"
            " what the\n"
            "       ledger has already assigned. Nothing was written. Compare\n"
            f"       'bao kv get -mount={BAO_MOUNT} -field={FIELD} {PATH}'\n"
            "       with Ingot's ingot.buckets before going on."
        )

    if listing == listed:
        h.say(f"  unchanged: {estate.count_lines(listing)} buckets")
        return 0

    # patch, so the service's other secrets at this path stay. The list goes
    # in over stdin.
    written = openbao.bao(
        n,
        "kv",
        "patch",
        f"-mount={BAO_MOUNT}",
        PATH,
        f"{FIELD}=-",
        input=listing,
        stdout=DEVNULL,
        stderr=PASS,
    )
    if not written.ok:
        raise Die(f"could not write {BAO_MOUNT}/{PATH}#{FIELD}")
    openbao.mark_openbao_written(n)
    openbao.request_openbao_snapshot(n)

    h.say(f"  written: {estate.count_lines(listing)} buckets.")
    h.say("  Next: scripts/host/deploy-import.py, which renders the list and restarts the service.")
    return 0
