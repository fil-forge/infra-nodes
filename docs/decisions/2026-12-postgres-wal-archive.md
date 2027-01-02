# Postgres's WAL archive: on for `staging/eu-central-3` and `prod/us-east-2`

[RFC 37]'s "Archive" bullet asks for continuous WAL archiving with `archive_timeout = 60s` and
scheduled base backups, sent to the backup target, unencrypted at first
([FIL-1599](https://linear.app/filecoin-foundation/issue/FIL-1599)). This record covers how the
appliances do it. WAL-G v3.0.10 archives each WAL segment from `archive_command`, and a daily timer
takes a base backup. Both go to central's backup bucket under the node's prefix.

Staging goes first. `staging/eu-central-3` archives with it switched on: its `platform/versions.env`
sets `POSTGRES_ARCHIVE_MODE=on` and `POSTGRES_ARCHIVE_TIMEOUT=60`, RFC 37's 60 seconds.
`prod/us-east-2` was built with the same code switched off, and was switched on on 2026-12-13,
before staging's restore drill; [Prod switched on early](#prod-switched-on-early) records why and
which preconditions below were met. Each node pins WAL-G in its own `node.env` and has its own copy of
the Compose changes and the `archive_command` wrapper, since each node owns its files; the scripts
in `scripts/host/`, the base backup's units and infra-central's alerts serve both.

[RFC 37]: https://github.com/fil-one/RFC/blob/9bdff0d3f9e0cd46932d77ed17275c01d7a4b209/rfcs/2026-10-appliance-layout-and-disaster-recovery.md

## Staging first

A mechanism that runs only in production is one nobody has tested, and an archive is known to work
only once something has been restored from it. Staging holds test data only, so it archives first,
takes its base backups and has the first point-in-time restore from a real archive. Prod archives
only after that restore has worked.

Staging can run WAL-G only once it is on the image prod pins. The WAL-G build both nodes use needs
glibc, and staging ran `postgres:16-alpine`, whose C library is musl.
[fil-forge/infra-nodes#492](https://github.com/fil-forge/infra-nodes/pull/492) moves staging to
`postgres:18-bookworm` by a reset of its apps. The changes therefore merge in this order:

1. [fil-forge/infra-nodes#493](https://github.com/fil-forge/infra-nodes/pull/493), which reports
   each node's WAL position and which this change carries.
2. fil-forge/infra-nodes#492, with staging's reset, the runbook's "Move staging's Postgres to
   PostgreSQL 18".
3. This change.

This change carries #492's commits too. Merged before the reset, it still archives nothing from the
Alpine cluster: only a platform deploy restarts Postgres with archiving on, and #492's guard refuses
every platform deploy on staging until the reset. Once this has merged, whether or not staging
has archived anything yet, going back to the Alpine cluster means switching staging's archiving off
in the revert of #492, or reverting this change first, as the runbook's rollback for #492 says: the
Alpine cluster cannot run WAL-G's glibc build.

**Staging's Postgres restarts once when this change deploys.** Its service gains the three archive
settings on its command line and three binds, so the platform deploy that follows the merge
recreates Postgres, behind each Piri's proving gate with the apps stopped, and it comes back
archiving. [What restarts Postgres](#what-restarts-postgres) has the rest.

**Staging archives unencrypted.** It holds test data only, and its Piris' wallets are on the
Filecoin Calibration testnet, so its archive holds nothing encryption would protect. Encryption is
blocked in any case; see [Encryption](#encryption-is-blocked-on-the-history-overwrite-check).
Whether prod's archive is encrypted stays one of prod's preconditions.

**Staging keeps its backups 7 days, and prod 35.**
[fil-forge/infra-central#588](https://github.com/fil-forge/infra-central/pull/588) set staging's
retention when it applied on 2026-12-09; what staging wrote before then keeps prod's 35-day lock. A
restore from staging's archive reaches back as far as its oldest base backup, so at most a week.

**Its base backups fail until central grants the sentinel check**, the first precondition below. Its
WAL pushes work under today's writer policy, so its archive fills from the first segment. A
point-in-time restore needs a base backup to replay that WAL onto, though, so staging's restore
test, and with it prod's switch-on, waits for that grant. Meanwhile every reconcile pass on
staging, every 5 minutes, starts a base backup, as it does for any archive that has none yet, and
each fails on the 403: about 288 a day, each in `filone-postgres-backup.service`'s journal. By the
time it fails, an attempt has started the backup in Postgres, which switches to a new WAL segment
and takes an immediate checkpoint, and has written a small reservation marker that the bucket locks
for its retention. Staging holds test data only, so the attempts do no harm there, but applying
the grant before this change merges avoids them altogether.

Staging also needs, besides the merge:

- **Someone to run `scripts/host/install-tools.sh` on staging** once the merge is in its checkout.
  The deploys never download WAL-G. Until it is installed, every segment waits in `pg_wal` on the
  host's root filesystem, and each reconcile pass warns.
- **A journal source for `filone-postgres-backup.service` in the staging host's Alloy**, as it has
  for the OpenBao snapshot unit. The host owns that config; the runbook's staging section gives the
  source.
- **A credential from central that can read staging's bucket**, for the restore test. The node's
  writer key cannot read the archive.

## Before prod turns it on

Turning it on for prod is two lines in `nodes/prod/us-east-2/platform/versions.env`,
`POSTGRES_ARCHIVE_MODE=on` and `POSTGRES_ARCHIVE_TIMEOUT=60`, as staging's read. That change waits
for five things:

1. **Base backups pass WAL-G's sentinel check.** WAL-G v3.0.10's `backup-push` starts the backup in
   Postgres (`pg_backup_start`, a segment switch and an immediate checkpoint) and reserves its name
   with a conditional PUT (`If-None-Match: *`) of
   `<region>/postgres/<archive>/backup_reservations/basebackups_005/<name>.json`, which it leaves in
   place. Then, before it uploads any of the data directory, it checks whether the backup's stop
   sentinel, `<region>/postgres/<archive>/basebackups_005/base_<segment>_backup_stop_sentinel.json`,
   already exists. The check is a HEAD, which needs `s3:GetObject`. Central's writer policy grants
   that only on `<region>/postgres/*.history*`, so every base backup fails there with a 403, on
   staging from its first. Central grants `s3:GetObject` on
   `<region>/postgres/*_backup_stop_sentinel.json` in
   [fil-forge/infra-central#590](https://github.com/fil-forge/infra-central/pull/590), and the pins
   stay on v3.0.10, the current release. With that grant a base backup succeeds against MinIO.
   Whether real S3 takes the conditional PUT on the Object Lock bucket, and answers a missing
   sentinel with a 404 rather than a 403, is untested. The history file check, which archiving needs
   after a promotion, relies on the same 404. Central's access check tests these once the grant
   applies, and staging's first base backup after it shows them. A sentinel holds backup metadata
   (LSNs, sizes, times, the host name and data directory) and no table data. v3.0.9 does not make
   the check and works under today's policy, sending `Content-MD5` where v3.0.10 sends a CRC32
   checksum, but pinning it would only put the check off to the next upgrade. Central's writer
   policy comes from one module for every stage, so the grant covers both nodes. WAL pushes are
   unaffected.
2. **Staging has archived, and a point-in-time restore from staging's archive has worked**, by the
   runbook's "Restore Postgres from the archive into a scratch cluster". The restore needs a base
   backup in staging's archive, so this waits for the first item.
3. **Someone runs `scripts/host/install-tools.sh` on prod**, which installs the pinned WAL-G. The
   deploys never download anything.
4. **The WAL-rate figures have been read.** `postgres_wal_position_bytes` has run on prod since
   the WAL-rate change. Its peak two-hour rate gives the upload bandwidth the archive needs and how
   fast `pg_wal` grows while archiving fails, and its daily increase gives what the archive takes
   in.
5. **A decision on encryption for prod.** RFC 37 sends the archive unencrypted at first, and
   staging's is. Encryption with only the public key on the node does not work through a timeline
   change; see [Encryption](#encryption-is-blocked-on-the-history-overwrite-check).

Once a node's first base backup has landed, it goes into infra-central's
`appliance_postgres_archive_appliances`, so that the three archive alerts cover it: staging once
the grant has applied, prod once it archives. The list starts empty: a node with archiving
off reports none of the series, and the base backup alert fires for a listed node with no stamp.
Until staging is listed, nothing pages for its archive, and its series and logs are read in Grafana
([observability.md](../observability.md#the-postgres-wal-archive)).

## Prod switched on early

On 2026-12-13 the owner switched prod's archive on before the preconditions above were all met.
Production capture for IST-1 starts on this node's Ingot, whose catalog lives in this Postgres, and
until then the node had no Postgres backup at all. An archive that has not yet been restored from
is better than none. Where each precondition stood:

| # | Precondition | State at switch-on |
|---|---|---|
| 1 | Base backups pass the sentinel check | Met for prod: infra-central's access check passed 19 of 19 for `prod us-east-2` on 2026-12-13, including the conditional PUT and the 404 for a missing sentinel on the real bucket |
| 2 | A point-in-time restore from staging's archive | Not yet. Accepted as a risk. Met later on 2026-12-13: staging's first base backup restored to a named restore point, every table's row count matching the live cluster's at that point |
| 3 | `install-tools.sh` on prod | Run with the switch-on |
| 4 | The WAL-rate figures read | Not read. Prod's apps were reset on 2026-12-12, so its database is small and its WAL rate low; the archive alerts and `pg_wal` growth are watched instead |
| 5 | Encryption | Decided: no client-side encryption for now. The archive relies on the bucket's SSE-S3 (AES-256), so anyone who can read central's backup bucket can read it. Client-side encryption waits for a fix to the history check or a replacement for WAL-G |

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
which needs glibc 2.34, and `postgres:18-bookworm`, which both nodes pin, has 2.36.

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
capped at 16 GiB on prod and 32 GiB on staging. In the Docker test, one `wal-push` peaked at about
86 MiB with nothing waiting. While it drained a backlog, peak resident memory was 105 MiB at a
concurrency of 1, 163 MiB at 2, 315 MiB at 4 and 1,001 MiB at 16, WAL-G's default.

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
its CPU against Postgres's CPUs, 16 on prod and 8 on staging, which Ingot's queries already use.
Running it from the host would need a Postgres client and a route to the server.

In the Docker test, a 4.9 GB cluster was backed up in 25 to 26 seconds at a concurrency of 1, 18 to
22 at 2, and 19 at 4 and at 16. Peak resident memory was 170 to 227 MiB at 1, about 208 MiB at 2,
253 MiB at 4 and 310 MiB at 16. A concurrency of 2 is close to the fastest and stays well inside
the 1 GiB limit. The limit counts page cache too, which the kernel reclaims under it.

Until the running cluster's archive has a base backup, every reconcile pass starts one, so the first
backup follows within a pass of archiving being turned on, and a first backup that fails is retried
within a pass. `/run/fil-one/walg/basebackup-archive` records the archive the last good backup went
to. Anything that leaves a gap in the archive drops the record, so a new base backup follows: the
off switch, the node or the running server not archiving, and a reboot, since the record is on
tmpfs with the switch. A reboot therefore costs a base backup, kept as long as the rest: 35 days on
prod and 7 on staging.

The stamp of the last good base backup, `postgres-backup.prom`, is on the control volume and
survives a reboot. A standby, or any machine that stopped taking base backups, keeps exporting the
stamp of its last one, so the node's last base backup is the newest stamp across its machines.

## `archive_timeout` moves with the mode

PostgreSQL 18 applies `archive_timeout` whether or not archiving is on. Set to 60 while archiving
was off, it switched segments every minute in the Docker test, and each switch would move
`postgres_wal_position_bytes` to the next 16 MiB boundary. That counter measures the WAL the node
writes, before archiving is turned on, so `versions.env` keeps the timeout at 0 while the mode is
off and sets both together.

## The off switch

The file `/run/fil-one/walg/discard-wal` makes the wrapper report every segment as archived without
uploading it. `pg_wal` then stops growing, at the cost of a gap in the archive. It is for an archive
that fails faster than it can be fixed, on a volume that would fill before then. Setting it needs no
restart, which matters on both nodes, because every restart of Postgres waits for each Piri's
proving gate and stops the apps.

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
records nothing and fails. A pass that finds archiving off drops both too, as does a platform deploy
that turns it off. One case is left: a switch set and cleared between two passes, five minutes
apart, while a backup runs. The runbook's step for clearing the switch takes a new base backup,
which covers it.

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

- **Merging this change**, once on each node. Prod's Postgres service gains a `command` and three
  binds, and staging's gains the archive settings on its command line and the same binds, so each
  one's definition hash changes. The next platform deploy recreates Postgres once, behind every
  Piri's proving gate, with the apps stopped. Prod's switch-on reached the node in the same deploy, so prod's Postgres restarted once, with archiving on. Staging's
  comes back archiving; under the merge order above, that deploy follows #492's reset.
- **Turning archiving on**, and turning it off again. Both settings are on the command line.
- **Nothing else this adds.** A new WAL-G pin, a new backup key, a new public key and the off switch
  are all read per segment from the tmpfs directory.

## Restores

A restore runs into a scratch cluster from the same image, started with `archive_mode=off`. The
scratch cluster has the production cluster's system identifier. If it archived, it would push into
the production archive, and after its promotion it would push a timeline history file there. The
writer key cannot read the archive, so the restore needs a credential that can, from central. The
Docker test restored a base backup and replayed the archive to a target time with `wal-g
backup-fetch` and a `restore_command` of `wal-g wal-fetch %f %p`. The first restore from a node's
archive is staging's; prod switched on before it ran.
