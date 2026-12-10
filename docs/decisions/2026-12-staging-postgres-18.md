# Staging moves straight to production's PostgreSQL 18, by a reset

`staging/eu-central-3` ran `postgres:16-alpine`. It moves to the Postgres `prod/us-east-2` runs:
`postgres:18-bookworm` at the digest prod pins, with a cluster initialised with the builtin
`C.UTF-8` locale. Staging keeps its own sizing. Nothing is migrated: the apps are reset and
onboarded again on an empty cluster, by the runbook's "Move staging's Postgres to PostgreSQL 18".

This replaces [#293](https://github.com/fil-forge/infra-nodes/pull/293) and
[#294](https://github.com/fil-forge/infra-nodes/pull/294), which would have moved dev and staging
to `postgres:16-bookworm` with glibc's `C.UTF-8` by a dump and restore.

## Why production's Postgres

WAL-G, which archives the WAL for
[Catalog database replication and point-in-time recovery](https://app.shortcut.com/filone/story/131),
publishes glibc builds only, and it runs inside the Postgres container, so staging has to leave
Alpine. #294's PostgreSQL 16 on Debian would have been enough for that. But staging is where the
standby ([story 327](https://app.shortcut.com/filone/story/327)) and the restore drills
([story 329](https://app.shortcut.com/filone/story/329)) are rehearsed, and a rehearsal tests
production's setup only on the same image, major version, locale provider and data layout. Going
straight there also saves the second move, to 18 and the builtin provider, that #294 would have
needed.

## Why a reset

Staging holds test data only and is reset on demand
([fil-one/RFC#43](https://github.com/fil-one/RFC/pull/43)). A dump and restore would keep data
nobody needs, and #294 needed a 425-line migration script, with guards and a rollback, to run once.
A reset uses tools that have been run before: `reset-apps.sh` on the node, `make reset-apps` at
central, and `provision-apps.sh` with onboarding.

The cost is an ordinary app reset. Staging is down for about two hours, each Piri's old data set is
left faulting on chain with some of the payer's lockup stranded in it (infra-central's
`docs/reset-apps.md`), FilOne's staging tenants for the region are reset, and promotions to prod
and the console's tests against staging wait until staging passes its tests again.

## A new directory

The cluster goes in `/var/lib/fil-one/postgresql`, beside the Alpine cluster's
`/var/lib/fil-one/postgres`, which stays on disk as the way back until it is deleted a week after
the move. PostgreSQL 18's image refuses to initialise where it finds an older cluster, so the old
directory could not be reused. The new one is `0755`, not `0700`, so that the image's `postgres`
user can reach the `18/docker` directory it creates inside.

## A guard until the reset

A merge reaches staging within five minutes, reset or not, and its platform deploy would start the
Piris and Ingot on an empty cluster that knows nothing of their proof sets and catalog logs. So
`deploy-platform.sh` calls `require_reset_for_postgres_18`, which on staging refuses the deploy
while the apps still hold data and the new cluster does not exist yet. On prod it returns at once.
Merged before the reset, the change leaves staging serving from the Alpine cluster, with every
reconcile pass failing at the platform deploy until the reset (`docs/observability.md`). Stopping
the timer before the merge would protect only a merge that comes after it.

The guard is removed in a pull request of its own when the Alpine cluster is deleted; the runbook's
last step lists what that touches. Until then, the runbook's way back is a revert of this change,
after another app reset if the apps have run on the new cluster. Once the change that archives
staging's WAL has merged, the revert also switches archiving off.
