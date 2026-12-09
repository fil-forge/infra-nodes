# Staging moves straight to production's PostgreSQL 18, by a reset

`staging/eu-central-3` ran `postgres:16-alpine`. It moves to the Postgres `prod/us-east-2` runs:
`postgres:18-bookworm` at the digest prod pins, a cluster initialised with
`--locale-provider=builtin --locale=C.UTF-8 --encoding=UTF8`, and a bind at `/var/lib/postgresql`,
under which the image keeps the cluster in `18/docker`. Staging keeps its own sizing: its
`shared_buffers`, `shm_size`, `mem_limit` and `cpus` are unchanged.

Nothing is migrated. The move is an app reset of the node and of central's staging stage, after
which the apps are onboarded again on an empty cluster. The runbook's "Move staging's Postgres to
PostgreSQL 18" is the procedure.

This replaces [#293](https://github.com/fil-forge/infra-nodes/pull/293) and
[#294](https://github.com/fil-forge/infra-nodes/pull/294), which moved dev and staging to
`postgres:16-bookworm` with glibc's `C.UTF-8` by a dump and restore. The dev node was removed in
[#455](https://github.com/fil-forge/infra-nodes/pull/455).

## Why staging leaves Alpine

[Catalog database replication and point-in-time recovery](https://app.shortcut.com/filone/story/131)
archives the WAL with WAL-G, which publishes glibc builds only. `archive_command` runs inside the
Postgres container, and so does `restore_command` during a restore, so the image has to be one WAL-G
runs in. Alpine's C library is musl.

Staging is also where the standby ([story 327](https://app.shortcut.com/filone/story/327)) and the
restore drills ([story 329](https://app.shortcut.com/filone/story/329)) are rehearsed before
production. A drill on staging tests production's setup only when staging runs the same
image, major version, locale provider and data layout.

## Why straight to production's Postgres

- **Production never needs the Alpine migration.** It was created on PostgreSQL 18 with the builtin
  provider ([the prod record](2026-11-prod-us-east-2.md#platform-services)). Moving staging to 16 on
  Debian would build a migration for a state production never has.
- **One move instead of two.** #294 would have left staging on PostgreSQL 16 with glibc's `C.UTF-8`,
  and a later dump and restore would have moved it to 18 and the builtin provider: `pg_upgrade`
  keeps a cluster's locale provider.
- **The drills match production.** A standby cloned on staging, or a restore from its archive, runs
  the image, major version and provider a production standby or restore would.

The builtin provider is also what makes the sort order safe to carry across machines. PostgreSQL
records no collation version for glibc's `C.UTF-8`: it skips every libc locale named `C`, `C.*` or
`POSIX` (Miro's review of #293, 2026-11-19). glibc has sorted `C.UTF-8` by code point since 2.35,
but nothing in Postgres would notice a later C library that sorted it differently, so a node on it
has to keep the image's C library and the cluster together itself. The builtin provider sorts by
code point without the C library, and records a version: on the pinned image, `datcollversion` is
`1` for every database but `template0`, and empty for a database created with `LOCALE_PROVIDER libc
LOCALE 'C.UTF-8'`.

## Why a reset

Staging holds test data only, is reset on demand and may be rebuilt
([fil-one/RFC#43](https://github.com/fil-one/RFC/pull/43),
`rfcs/2026-11-continuous-deployment-to-staging.md`). A dump and restore keeps data nobody needs,
and #294 needed a 425-line migration script, its guards and a rollback to do it safely, all run
once. A reset uses what already exists and has been run before: `reset-apps.sh` on the node,
`make reset-apps` at central, and `provision-apps.sh` with onboarding to come back.

The cost is an ordinary app reset. Staging is down for about two hours, each Piri's old data set is
left faulting on chain with about 0.9 USDFC of the payer's lockup stranded in it (infra-central's
`docs/reset-apps.md`), and FilOne's staging tenants for the region are reset. Prod promotions and
the Fil One console's tests against staging wait until staging passes its tests again.

## The new directory

The cluster goes in a new directory, `/var/lib/fil-one/postgresql`, beside the Alpine cluster's
`/var/lib/fil-one/postgres`. The Alpine cluster stays on disk, minus the app databases the reset
drops, until someone removes it by hand. Reusing its directory was never an option: PostgreSQL 18's
image refuses to initialise a cluster when it finds an older one where it looks, at the root of
the bind among them.

The directory is `0755`, where the Alpine one is `0700`. The image creates `18/docker` inside it,
`0700` and owned by its `postgres` user, and that user has to pass through the directory to reach
it. In a `0700` directory owned by root, Postgres fails to start with `mkdir: cannot create
directory '/var/lib/postgresql': Permission denied`. Prod's, a ZFS dataset's mount point, already
lets it through.

`scripts/host/bootstrap-staging-eu-central-3.sh` creates the directory, as it does Ingot's, since
the bind sets `create_host_path: false` and `create_volume_dirs` creates only directories under
the control and data volumes. On the running host, the procedure creates it.

## The merge cannot start the apps on an empty cluster

A merge reaches staging within five minutes, by `filone-reconcile.timer`, whether or not anyone
has done the reset. Its platform deploy would recreate Postgres on the empty directory and start
the Piris and Ingot it stopped for that. Each Piri would come back with a config naming a proof set
its database has no record of, and Ingot with a catalog log its database knows nothing of. The
reset has to come first, whenever the merge lands.

So `deploy-platform.sh` calls `require_reset_for_postgres_18` (`scripts/host/lib.sh`) before it
starts, stops or renders anything. On staging, until the new cluster exists, it refuses the deploy
while any Piri's or Ingot's data directory holds data or is missing. `reset-apps.sh` empties them
and leaves them in place. Merged early, the change leaves staging running on the Alpine cluster:
every reconcile pass fails at the platform deploy with that refusal, "Appliance has stopped
reconciling" fires, Test nodes fails for staging, and no other platform change or restart of a
stopped platform container happens, while app image bumps still deploy. Merged after the reset, it
changes nothing until the operator deploys the platform, because `reset-apps.sh` disables the timer
and the apps stay stopped until `provision-apps.sh` starts them on the new cluster.

Two cheaper guards were considered. Stopping the timer before merging protects only a merge that
happens after it. Relying on the directory being missing, with `create_host_path: false`, holds
only until someone creates it, which bootstrap now does; and Docker's refusal comes after the
platform deploy has already waited for the proving gate and stopped the apps.

**On prod the guard does nothing.** Its first line returns unless `FILONE_NODE` is
`staging/eu-central-3`, and `filone_init` refuses to run when the checkout's `node.env` names
another node than `/etc/fil-one/node.conf`. `scripts/host/tests/lib.test.sh` checks that on
`prod/us-east-2` it passes without reading anything. On staging it returns once the new cluster's
`PG_VERSION` exists and the Postgres container does not bind the Alpine cluster's directory, so
after the move it costs a file test and a look at the Postgres container per platform deploy. A new
cluster left behind by a rollback does not switch it off while the Alpine container is there; the
runbook's rollback also deletes it. A revert removes the guard with the rest, so the runbook resets
the apps before a revert lands on apps that have run on the new cluster.

**Remove it** a week after the move, when the Alpine cluster's directory is deleted, in a pull
request of its own: the function, its call in `deploy-platform.sh`, its cases, stubs and header
sentences in `lib.test.sh` and `deploy-platform.test.sh`, the sentences about it in the comment on
Postgres in staging's `platform/compose.yml`, and the note on its refusal in
`docs/observability.md`. Until then the Alpine cluster is the way back, and a revert of this
change, guard included, is how to take it, as the runbook's rollback says. Once the change that
archives staging's WAL has merged, that revert also switches staging's archiving off. Nothing else
depends on the guard.

A new Postgres pin goes to staging's `platform/versions.env` first and to prod's after, like any
other change.
