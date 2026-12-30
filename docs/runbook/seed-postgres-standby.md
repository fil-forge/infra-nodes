# Seed a machine's Postgres as a standby

A node's standby runs Postgres as a streaming replica of the machine that holds the active role
([sc-327](https://app.shortcut.com/filone/story/327)).
`scripts/host/seed-postgres-standby.sh` copies the primary's cluster and starts Postgres on the
copy. [The machines record](../decisions/2026-12-machines-of-a-node.md#postgres-on-the-peer-link)
describes the link the two use.

A seeded standby starts out asynchronous. Within a minute the primary's watcher, `postgres-sync.sh`,
makes it synchronous, and it falls back to asynchronous whenever the standby is away
([Postgres's replication mode](../observability.md#postgress-replication-mode)). Promoting a standby
is [sc-1545](https://app.shortcut.com/filone/story/1545).

The steps below seed staging's machine `b` from machine `a`.

## Before you start

- **Both machines set `POSTGRES_ADDRESS`** in their `machine.env`, and the primary has deployed
  its platform since. That deploy publishes Postgres on the address, creates the role `replicator`
  and admits both machines in `pg_hba.conf`. On the primary, the firewall names Postgres's port:

  ```sh
  scripts/host/openbao-firewall.sh status
  ```

- **The standby is under the runtime role.** Its `/etc/fil-one/node.conf` sets
  `FILONE_ACTIVE_ROLE=true` and has no `FILONE_POSTGRES=false` line. Without the role, a machine
  that runs Postgres runs the apps too. [The active role record](../decisions/2026-12-active-role.md)
  says when a machine may take the switch: once it is provisioned and its OpenBao has joined. On
  staging's machine `b`, replace the `FILONE_POSTGRES=false` line its bootstrap wrote, and let a
  reconcile pass finish before the seed. A later run of the bootstrap writes the old line back.
- **The standby's Postgres directory exists and is empty.** It is the directory the platform's
  `compose.yml` binds at `/var/lib/postgresql`. Staging's is `/var/lib/fil-one/postgresql`, and
  machine `b` keeps its data on `/mnt/dbstorage`, so the directory there is a link. A machine that
  never ran Postgres has no `/var/lib/fil-one` either:

  ```sh
  install -d -m 0755 /mnt/dbstorage/fil-one/postgresql /var/lib/fil-one
  ln -s /mnt/dbstorage/fil-one/postgresql /var/lib/fil-one/postgresql
  ```

  Docker follows the link, and refuses to start Postgres when the disk is not mounted.

## Seed it

On the standby, as root:

```sh
scripts/host/seed-postgres-standby.sh a
```

It refuses, changing nothing, when the standby's side of the list above does not hold, or when
the directory holds data that is not a standby's cluster. It never moves or deletes a cluster.
Then it:

1. loads the peer firewall table and copies the machine's key and its peers' pins for Postgres;
2. takes a base backup of the primary's cluster over TLS, holding the replication slot
   `machine_b`;
3. runs `deploy-platform.sh`, which starts Postgres on the copy, and waits until it streams.

A primary that is not ready fails step 2, with step 1 done and nothing copied.

The script is safe to run again. A base backup that failed by itself leaves nothing behind, and a
machine that is seeded already goes straight to the deploy. A base backup that was killed, by a
reboot or by hand, leaves a partial copy that the next run refuses: empty the directory first. The
script keeps a `seed-in-progress` file beside the cluster while the copy runs, because Postgres
marks a copy as a standby's before it has flushed it to disk. Neither this script nor a deploy
starts Postgres on a cluster that still has that file.

## Install WAL-G

On the standby, once it is seeded:

```sh
scripts/host/install-tools.sh
```

It installs the version `node.env` pins. Before the seed it installs no WAL-G: under the runtime
role it skips WAL-G on a machine that does not hold the role and whose cluster is not a standby's,
so the seed's deploy warns that WAL-G is missing. A standby archives nothing, but without WAL-G
every reconcile pass warns and the daily base backup unit fails, and the machine needs it the
moment it is promoted.

## Check it

On the primary, the standby is listed as streaming:

```sh
docker exec filone-platform-postgres-1 psql -U admin -d admin -c \
  "SELECT application_name, state, sync_state, client_addr FROM pg_stat_replication"
```

`sync_state` is `async` at first and `sync` within a minute, once the watcher has seen the standby
healthy for 30 seconds. `postgres_replication_standby_lag_bytes` on the primary is how far the
standby is behind ([Postgres's replication mode](../observability.md#postgress-replication-mode)).

On the standby, the receiver shows the connection it uses, which names `sslmode=verify-ca` and the
peers' pins:

```sh
docker exec filone-platform-postgres-1 psql -U admin -d admin -c \
  "SELECT status, slot_name, conninfo FROM pg_stat_wal_receiver"
```

The standby's `postgresql.auto.conf` can hold more than one `primary_conninfo` line. The base backup
copies the primary's file, which keeps the line from when that machine was itself a standby, and
adds its own at the end. Postgres uses the last one.

## Before stopping a standby on purpose

A standby that stops while the primary is synchronous stalls every write on the node for 30 to 40
seconds, until the watcher falls back. A merge that recreates the standby's Postgres, such as a new
image or a changed setting, is such a stop: its next reconcile pass makes it. Before a planned stop
or reboot of the standby, or such a merge, put a hold on the primary, for longer than the work
takes:

```sh
scripts/host/postgres-sync.sh hold 30
```

The command returns once Postgres has applied the switch, which it confirms with a checkpoint, so
it can take as long as one does. From then the primary commits alone and stays that way for 30
minutes, whatever the standby does. If it fails, do not stop the standby: its message says whether
the hold was stored, and running it again until it succeeds is safe either way.
`scripts/host/postgres-sync.sh release` ends the hold sooner. After either, the primary waits for
the standby again once it has been healthy for 30 seconds. While the hold lasts, "Postgres primary
commits without its standby" fires: the writes made then are on the primary alone.

## A standby that fell too far behind

The primary keeps the WAL a missing standby still needs, up to `max_slot_wal_keep_size`. A standby
that was away for longer cannot catch up by streaming: its log says the requested WAL segment has
been removed, and its slot on the primary is lost. Seed it again:

1. The primary is asynchronous already, since its standby is away. If it is not, because the
   standby went away within the last minute, put a hold on it first: the copy streams under the
   standby's name, and the primary's commits would wait on it. On the standby, stop reconcile,
   which would start a stopped Postgres again, then stop Postgres and move its cluster aside. Move it within the volume it is on, so nothing is copied: on
   staging's machine `b` that is `/mnt/dbstorage`. Delete it once the new one streams.

   ```sh
   systemctl stop filone-reconcile.timer filone-reconcile.service
   docker stop filone-platform-postgres-1
   mv /mnt/dbstorage/fil-one/postgresql/18 /mnt/dbstorage/fil-one/postgresql-18-before-reseed
   ```

2. Run `scripts/host/seed-postgres-standby.sh a` again. It drops the lost slot and creates it
   anew.

3. Start reconcile again:

   ```sh
   systemctl start filone-reconcile.timer
   ```

## When the primary commits alone

`postgres_replication_synchronous == 0` on the primary means it has fallen back: the standby was
silent for 30 seconds, and commits no longer wait for it. Nothing is broken on the primary, and
it returns to synchronous replication by itself once the standby has been healthy for 30 seconds.

- **Find why the standby is away.** On the standby, `docker ps` and
  `docker logs filone-platform-postgres-1`; on the primary,
  `scripts/host/openbao-firewall.sh status` for the link.
- **Do not promote the standby as if it were current.** Every write since the fallback is on the
  primary alone. If the primary's machine is lost now, promoting the standby loses those writes
  unless the WAL archive is replayed past the standby's position first.
- **Watch the slot.** `postgres_replication_slot_retained_bytes` grows while the standby is away.
  Past `max_slot_wal_keep_size` the slot is lost and the standby is seeded again, as above.

`scripts/host/postgres-sync.sh`, run by hand as root, decides at once instead of at the timer's next
run. It prints a line only when it switches; its report is `state/metrics/postgres_replication.prom`
on the control volume.

## What the standby does not run

A standby runs no apps and creates no app database. `postgres-init` leaves its roles alone, since
a standby is read-only and has every role its primary has. It archives no WAL and takes no base
backup: Postgres archives only while it is a primary, and `backup-postgres.sh` exits on a standby.
