# Postgres's WAL archive on `prod/us-east-2`, built and switched off

[RFC 37]'s "Archive" bullet asks for continuous WAL archiving with `archive_timeout = 60s` and
scheduled base backups, sent to the backup target, unencrypted at first
([FIL-1599](https://linear.app/filecoin-foundation/issue/FIL-1599)). This record covers how
`prod/us-east-2` does it. WAL-G v3.0.10 archives each WAL segment from `archive_command`, and a
daily timer takes a base backup. Both go to central's backup bucket under the node's prefix. The
node ships the code switched off: `platform/versions.env` sets `POSTGRES_ARCHIVE_MODE=off`, and
turning it on is a separate change, made once the preconditions below are met.

Staging gets none of this. It has no WAL-G pin in its `node.env`, so every function in
`scripts/host/lib/walg.sh` returns before it reads anything, and its Compose files are unchanged.
The base backup's unit files reach it, as every unit in the checkout reaches every node, but nothing
enables them there, and the script exits straight away on a node that does not archive.

[RFC 37]: https://github.com/fil-one/RFC/blob/9bdff0d3f9e0cd46932d77ed17275c01d7a4b209/rfcs/2026-10-appliance-layout-and-disaster-recovery.md

## Before it is turned on

Turning it on is two lines in `nodes/prod/us-east-2/platform/versions.env`,
`POSTGRES_ARCHIVE_MODE=on` and `POSTGRES_ARCHIVE_TIMEOUT=60`. That change waits for four things:

1. **Central's writer policy grants the base backup's sentinel check.** Before it uploads anything,
   WAL-G v3.0.10's `backup-push` checks whether the backup's stop sentinel,
   `<region>/postgres/<archive>/basebackups_005/base_<segment>_backup_stop_sentinel.json`, already
   exists. The check is a HEAD, which needs `s3:GetObject`. Central grants that only on
   `<region>/postgres/*.history*`, so every base backup fails at once with a 403. With
   `s3:GetObject` on `<region>/postgres/*_backup_stop_sentinel.json` it succeeds. A sentinel holds
   the backup's name, LSNs, sizes and timestamps, and no table data. v3.0.9 does not make the check
   and works under today's policy, sending `Content-MD5` where v3.0.10 sends a CRC32 checksum; Object
   Lock accepts either. The pin stays on v3.0.10, the current release.
2. **Someone runs `scripts/host/install-tools.sh` on prod**, which installs the pinned WAL-G. The
   deploys never download anything.
3. **The WAL-rate figures have been read.** `postgres_wal_position_bytes` has run on prod since
   the WAL-rate change. Its peak two-hour rate gives the upload bandwidth the archive needs and how
   fast `pg_wal` grows while archiving fails, and its daily increase gives what the archive takes in.
4. **A decision on encryption.** RFC 37 sends the archive unencrypted at first. Encryption with only
   the public key on the node does not work through a timeline change; see
   [Encryption](#encryption-is-blocked-on-the-history-overwrite-check).

Once the first base backup has landed, the node goes into infra-central's
`appliance_postgres_archive_appliances`, so that the three archive alerts cover it. The list starts
empty: a node with archiving off reports none of the series, and the base backup alert fires for a
listed node with no stamp.

## The archive is named after the cluster

Each cluster archives under `<region>/postgres/<system identifier>/`, in the backup bucket central
gives the node. `initdb` picks the identifier, and it stays with the cluster through restarts,
restores and a standby's promotion. A cluster initialised again, after the control volume was lost,
starts its WAL at the segment names the earlier cluster used. Under a shared prefix, its uploads
would become the current versions of the earlier cluster's segments, and a restore of the earlier
cluster would read them. infra-central's
[backup target decision](https://github.com/fil-forge/infra-central/blob/main/docs/decisions/2026-11-appliance-backup-target.md)
records the same layout.

With encryption, the archive is `<system identifier>-pgp-<16 hex digits>`, from the SHA-256 of the
public key. A new key, or the switch to encryption, starts a new archive with its own base backup.
Otherwise one archive would mix segments that need two keys, or none, to read.

The config is rendered into `/run/fil-one/walg/<system identifier>.json` from
`filone/backup-target` in the node's OpenBao. That happens on every reconcile pass and every
platform deploy. Only the container's `postgres` user (uid 999) can read the file. The wrapper reads
the file named for the cluster it runs in, so a config left over from an earlier cluster is never
used.

## WAL-G runs from the host, inside Postgres's own image

WAL-G is one static binary. `install-tools.sh` installs it under
`/usr/local/lib/fil-one/wal-g/<version>/`, checksum-verified against the pin in `node.env`. Compose
binds that directory into the Postgres container read-only. No custom image is built, and the
Postgres image stays the published one its digest pins. The asset is WAL-G's Ubuntu 22.04 build,
which needs glibc 2.34, and `postgres:18-bookworm` has 2.36.

`archive_command` is `config/postgres/wal-push.sh`, mounted as `/usr/local/bin/filone-wal-push`.
For each segment it reads the WAL-G version to run from `/etc/wal-g/wal-g-version`, which the
reconcile pass writes once that version is installed. A new pin therefore needs no restart, and the
old version goes on archiving until the new one is in place. Each version stays installed until it
is removed by hand.

v3.0.10 sends a CRC32 checksum on every PUT and every multipart part, which the bucket's Object Lock
accepts in place of `Content-MD5`. The config pins `AWS_REQUEST_CHECKSUM_CALCULATION=WHEN_SUPPORTED`,
which is the SDK's default today, so that a later default cannot drop the checksum. It also sets
`S3_ENABLE_VERSIONING=disabled`. Without it, WAL-G first asks whether the bucket keeps versions,
which the writer key may not ask. The refusal has the same effect.

### One upload at a time for `wal-push`

The wrapper runs `wal-push` with `WALG_UPLOAD_CONCURRENCY=1`. At any higher value, WAL-G uploads
ready segments in the background beside the one it was given. When the given segment is a timeline
history file, the background uploads inherit the history file's overwrite check. They then GET
ordinary segments, which the writer key may not read, and fail with a 403.

The lower value also bounds memory, and `wal-push` runs inside Postgres's own cgroup, which is
capped at 4 GiB. In the Docker test, one `wal-push` peaked at about 86 MiB with nothing waiting.
While it drained a backlog, peak resident memory was 105 MiB at a concurrency of 1, 163 MiB at 2,
315 MiB at 4 and 1,001 MiB at 16, WAL-G's default.

## Base backups run in a container of their own

`filone-postgres-backup.timer` fires daily, with up to 30 minutes of random delay. It runs
`scripts/host/backup-postgres.sh`, which starts `wal-g backup-push` in a container named
`filone-postgres-backup`. That container uses the Postgres container's own image and its mounts
read-only (`--volumes-from <postgres>:ro`). It joins Postgres's network namespace, so it reaches
the server on 127.0.0.1, which the image's `pg_hba.conf` trusts without a password. It runs as uid
999 with a read-only root filesystem, 1 GiB of memory without swap, two CPUs and an upload
concurrency of 2. A `timeout` inside the container ends it before the unit's 12-hour start timeout,
and the unit removes the container when it stops.

Running it in Postgres's container instead would count its memory against Postgres's limit, and
its CPU against Postgres's 16 CPUs, which Ingot's queries already use. Running it from the host
would need a Postgres client and a route to the server.

In the Docker test, a 4.9 GB cluster was backed up in 25 to 26 seconds at a concurrency of 1, 18 to
22 at 2, and 19 at 4 and at 16. Peak resident memory was 170 to 227 MiB at 1, about 208 MiB at 2,
253 MiB at 4 and 310 MiB at 16. A concurrency of 2 is close to the fastest and stays well inside
the 1 GiB limit. The limit counts page cache too, which the kernel reclaims under it.

Until the running cluster's archive has a base backup, every reconcile pass starts one, so the first
backup follows within a pass of archiving being turned on, and a first backup that fails is retried
within a pass. `/run/fil-one/walg/basebackup-archive` records the archive the last good backup went
to. Anything that leaves a gap in the archive drops the record, so a new base backup follows: the
off switch, the node or the running server not archiving, and a reboot, since the record is on
tmpfs with the switch. A reboot therefore costs a base backup, kept for 35 days like the rest.

## `archive_timeout` moves with the mode

PostgreSQL 18 applies `archive_timeout` whether or not archiving is on. Set to 60 while archiving
was off, it switched segments every minute in the Docker test, and each switch would move
`postgres_wal_position_bytes` to the next 16 MiB boundary. That counter measures the WAL the node
writes, before archiving is turned on, so `versions.env` keeps the timeout at 0 while the mode is
off and sets both together.

## The off switch

The file `/run/fil-one/walg/discard-wal` makes the wrapper report every segment as archived without
uploading it. `pg_wal` then stops growing, at the cost of a gap in the archive. It is for an archive
that fails faster than it can be fixed, on a control volume that would fill before then. Setting it
needs no restart, which matters on this node, because every restart of Postgres waits for each
Piri's proving gate and stops the apps.

Two alternatives were rejected. Setting `archive_mode=off` recreates Postgres. So would a different
`archive_command`, because both are on the container's command line, where an `ALTER SYSTEM` would
be overridden.

The file is on tmpfs, so a reboot clears it, and the node archives again. While it is set, each pass
reports `postgres_wal_archive_discarding_since_timestamp` and drops the record of the last base
backup. A new base backup therefore starts after the switch is cleared, since no restore can replay
WAL across the gap. The record sits on the same tmpfs, so a switch that a reboot clears before any
pass has seen it takes the record with it.

A base backup running while the switch is set may lack WAL it needs. Each run places a claim beside
the record before it starts, then checks the switch, and a pass that finds the switch set drops the
claim with the record. A run whose claim has gone, or that finds the switch set when it finishes,
records nothing and fails. A pass that finds archiving off drops both too. One case is left: a
switch set and cleared between two passes, five minutes apart, while a backup runs. The runbook's
step for clearing the switch takes a new base backup, which covers it.

## Encryption is blocked on the history overwrite check

The node can encrypt. An optional `pgp_public_key` field in `filone/backup-target` becomes
`WALG_PGP_KEY`. Only one ASCII-armoured public key block is accepted; WAL-G would accept a private
key just as well, and the node must never hold one. No node sets the field.

In the Docker test, `wal-push` and `backup-push` worked with the public key alone, and a restore
needed the private key, as RFC 37 intends. A timeline change behaved differently:

- **The first upload of a history file** (`00000002.history` after a promotion) worked. WAL-G
  looked for an existing copy, got a 404 for each compression extension, uploaded the file, and the
  timeline 2 segments followed.
- **The same history file pushed again**, with the object already in the bucket, failed on every
  retry with `Couldn't check whether there is an overwrite attempt due to inner error: failed to
  init decrypt reader: openpgp: incorrect key`. The archive stalled behind it, and later segments
  piled up in `pg_wal`. With the private key, WAL-G found the content equal and went on. Postgres
  pushes the same history file again when it stops after the upload and before it marks the file
  done.
- **A second promotion onto an existing history key with different content** failed with the
  public key alone for the same reason. With the private key, it failed by design with `already
  archived, contents differ, unable to overwrite`, as it does without encryption.

Only one operation needs the private key: `wal-push`'s overwrite check on a `.history` file whose
key already exists. It downloads the existing object and decrypts it to compare. Ordinary segments
are not checked, and base backups never read anything back.

So the hook stays unused until that is resolved, for example by a WAL-G change that compares
history files without decrypting them, or by an accepted runbook step for the stall. Setting
`pgp_public_key` would start an encrypted archive under the `-pgp-` name with a base backup of its
own.

## What restarts Postgres

- **Merging this change.** The Postgres service gains a `command` and three binds, so its
  definition hash changes. The next platform deploy recreates Postgres once, behind every Piri's
  proving gate, with the apps stopped. Archiving is still off afterwards.
- **Turning archiving on**, and turning it off again. Both settings are on the command line.
- **Nothing else this adds.** A new WAL-G pin, a new backup key, a new public key and the off switch
  are all read per segment from the tmpfs directory.

## Restores

A restore runs into a scratch cluster from the same image, started with `archive_mode=off`. The
scratch cluster has the production cluster's system identifier. If it archived, it would push into
the production archive, and after its promotion it would push a timeline history file there. The
writer key cannot read the archive, so the restore needs a credential that can, from central. The
Docker test restored a base backup and replayed the archive to a target time with `wal-g
backup-fetch` and a `restore_command` of `wal-g wal-fetch %f %p`.
