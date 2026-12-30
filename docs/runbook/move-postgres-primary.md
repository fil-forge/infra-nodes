# Move the Postgres primary between a node's machines

On a node with two machines, one machine's Postgres is the primary and the other's is a standby
that streams from it ([Seed a machine's Postgres as a standby](seed-postgres-standby.md)).
`appliancectl postgres` moves the primary. Each of its commands is one step, run as root on
the machine the step names. Each refuses, changing nothing, when the machine is not in the state
the step starts from, and each is safe to run again.

Each machine installs `appliancectl` by itself on a reconcile pass
([how it reaches a machine](../appliancectl.md#how-it-reaches-a-machine)). `appliancectl version`
says whether this one has.

The commands ask Postgres over [its socket on the host](../../README.md#postgress-socket), which its
container has once the platform has deployed with it. Before that, a command that has to ask a
running Postgres refuses and changes nothing, saying that it cannot connect to the socket. On the
primary and on a standby that streams, `scripts/host/deploy-platform.sh` recreates the container
with it. Like any platform change, that stops the apps and restarts Postgres, once on each machine.
On a machine whose Postgres is stopped, `rejoin` makes the container anew itself, without starting
it.

## Do not deploy a machine that stepped down

A platform deploy starts a stopped Postgres, and a reconcile pass deploys the platform when it finds
one. The cluster of a machine that stepped down, or that was replaced, has no `standby.signal` until
`rejoin` writes it, so a deploy brings it up **as a primary on the old timeline**. The node then has
two Postgres servers that take writes, and that cluster can no longer follow the new primary in
place: `rejoin` moves it aside and copies the whole cluster.

So keep passes out from before `step-down` until `rejoin` has finished:

```sh
systemctl stop filone-reconcile.timer
flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
```

`systemctl start filone-reconcile.timer` turns them on again.

The commands cover Postgres alone. OpenBao moves first, with its own scripts, and the apps follow
with `active-role.sh` ([the active role record](../decisions/2026-12-active-role.md)).

## A planned move

With both machines up, the primary moves with no lost write: the old primary stops cleanly, which
waits until the standby has received everything, and the standby is promoted only once it has. The
steps below move it from machine `a` to machine `b`.

1. [Switch over OpenBao](switch-over-openbao.md) to `b`.

2. On `a`, [keep reconcile passes out](#do-not-deploy-a-machine-that-stepped-down), give up the active
   role, which stops the apps, then stop Postgres:

   ```sh
   systemctl stop filone-reconcile.timer
   flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
   scripts/host/active-role.sh stand-down
   appliancectl postgres step-down
   ```

   `step-down` refuses while the machine still holds the role or no standby streams from it. It
   ends by printing the position of the shutdown checkpoint and the command for `b`.

3. On `b`, pull the blobs `a` wrote last, twice:

   ```sh
   systemctl start filone-blob-sync.service && systemctl start filone-blob-sync.service
   ```

   Go on only when both succeed: `b` then holds every blob
   ([A planned switchover](sync-piri-blobs.md#a-planned-switchover) says why it takes two). Nothing
   in the steps below checks how old `b`'s copy is, and once `b` holds the role, the next pass of
   `a` deletes every blob `b` does not have.

4. On `b`, promote with the position `a` printed, then take the role:

   ```sh
   appliancectl postgres promote --after <position>
   scripts/host/active-role.sh resume
   ```

   The promotion refuses until `b` has received the WAL past that position.

5. On `a`, make its Postgres the standby of `b`'s:

   ```sh
   appliancectl postgres rejoin b
   systemctl start filone-reconcile.timer
   ```

   A cluster that stepped down cleanly follows the new primary in place, within seconds. The
   watcher on `b` makes it synchronous again within a minute.

The node is without a standby from step 2 until step 5.

### When it fails

- **"did not shut down cleanly"** on `a`: Docker killed Postgres before it finished, or it had
  stopped some other way. Start it again with `docker start filone-platform-postgres-1` and run
  `step-down` once more; nothing has been promoted yet.
- **A blob pass fails** on `b`: `a` still holds every blob, and nothing has been promoted yet.
  [When the copy is behind](sync-piri-blobs.md#when-the-copy-is-behind) reads the failure. Do not
  promote until two passes in a row succeed, or go back as below.
- **"has not received the WAL up to"** on `b`: the standby lost its connection before the old
  primary stopped. Start the old primary's Postgres again, let the standby catch up, and step down
  once more.
- **To go back before the promotion:** on `a`, `docker start filone-platform-postgres-1` and
  `scripts/host/active-role.sh resume`, then start `filone-reconcile.timer`.

## After the primary is lost

1. Make sure the lost machine is off, or that its Postgres is stopped and stays stopped. The command
   probes the old primary's port and refuses while it answers, but it cannot tell a machine that is
   off from one that is cut off and still running. In a rehearsal that stops only the old primary's
   Postgres, stop that machine's `filone-reconcile.timer` first: reconcile starts a stopped platform
   container within five minutes.

2. Check whether the primary had fallen back to asynchronous replication when it was lost: the
   alert "Postgres primary commits without its standby", or `postgres_replication_synchronous == 0`
   for that machine. If it had, what it committed since the fallback is not on the standby. Decide
   now whether to promote without those writes or to replay the WAL archive first; a promotion
   cannot be taken back.

3. [Promote the standby's OpenBao](promote-openbao.md). The Postgres promotion refuses until this
   machine's OpenBao leads the node, because a machine that comes back asks the leading OpenBao
   whether it was replaced.

4. On the standby, as root:

   ```sh
   appliancectl postgres promote
   ```

   It records the positions the standby had received and replayed in `postgres-promotions.log` on
   the control volume, promotes, and clears the `synchronous_standby_names` the cluster inherited
   from the old primary. It takes a few seconds.

5. Decide about the blobs before this machine takes the role. Its copy is as old as its last pass
   that succeeded, and when the lost machine comes back, its first pass deletes every blob this one
   does not have. To keep them, [hold the blob sync](sync-piri-blobs.md#hold-the-sync) on this
   machine now. [After an unplanned failover](sync-piri-blobs.md#after-an-unplanned-failover) says
   how old the copy is and how to copy those blobs over later.

6. Take the active role, which starts the apps:

   ```sh
   scripts/host/active-role.sh resume
   ```

The new primary commits alone until a standby streams from it again, so "Postgres primary commits
without its standby" fires for it. That is the reminder that the node has no standby.

The old primary's cluster must not run as a primary again. Leave that machine's Postgres stopped
until it is brought back as the standby, below.

### When it fails

- **"machine a's Postgres still answers"**: the old primary is up. For a planned move it is stopped
  cleanly first; after a failure, stop its Postgres or power the machine off.
- **"this machine's OpenBao does not lead the node"**: step 3 has not run, or did not finish.
- **"did not finish the promotion within 60 seconds"**: Postgres is still replaying what it had
  received. Run the command again; it goes on from where Postgres is.
- **"it is not known whether it did"**: Postgres did not answer within 90 seconds, or the connection
  broke. It may have promoted, or may still do so. Run the command again: on a Postgres that is the
  primary it only clears the inherited setting.

## Bring the old primary back as the standby

For the machine that was the primary before a promotion, once it is up again and the other machine
holds the active role. The steps below bring machine `a` back after `b` was promoted.

1. [Rejoin its OpenBao](rejoin-openbao.md) as a non-voter. The Postgres step refuses before that,
   since it reads the replication password from OpenBao.

2. On `a`, as root:

   ```sh
   appliancectl postgres rejoin b
   ```

   It refuses while this machine holds the active role, while `b`'s Postgres does not answer, and
   while `b` is still on this cluster's timeline, which means it was never promoted. A Postgres
   that Docker started again here as a primary is stopped first. Then:

   - A cluster that stopped cleanly gets `standby.signal` and the connection to `b`, and is
     started. Postgres decides whether it can follow. A cluster that crashed, or was started again
     after the promotion, holds WAL that `b` never had, and does not start streaming.
   - Such a cluster is moved aside, to `postgresql-<version>-before-rejoin-<UTC time>` beside the
     directory Postgres is given, and [the seed](seed-postgres-standby.md) copies `b`'s cluster.
     Nothing is deleted. Where that directory is on another filesystem than the cluster, the move
     is a copy and takes as long.

   It moves a cluster only while no Postgres runs on it. Once it holds the deploy lock, it stops a
   Postgres that a reconcile pass started in the meantime, which it says with "stopping the Postgres
   that runs here", and decides between the two ways after that. It asks Docker once more right
   before the move.

   It ends with the slot left from when `a` was the primary dropped, so that it holds no WAL back.

3. Check it on `b`, as [the seed's runbook](seed-postgres-standby.md#check-it) shows. Delete the
   cluster that was moved aside once the new standby has stood for a while. It may hold writes the
   old primary made alone, after a fallback to asynchronous replication: look there before deleting
   if any were missed.

### When it fails

- **"has not been promoted"**: `b`'s Postgres is still a standby of this cluster. Promote it first,
  or start this machine's Postgres again with `docker start filone-platform-postgres-1`.
- **"Do not deploy it before that"**: the Postgres container predates the socket, and so does the
  checkout. Nothing was started. Update the checkout without deploying it, then run `rejoin` again.
- **"could not make the Postgres container anew"**: `docker compose` says why above it. Nothing was
  started. Fix that and run `rejoin` again.
- **"could not tell whether the Postgres that does not stream still runs"**: Docker did not answer
  after the attempt to follow in place. Nothing was moved, and that Postgres may still run as a
  standby. Once `docker ps` answers, run `rejoin` again: it keeps a Postgres that streams by then,
  and stops one that does not and goes on.
- **"could not tell whether Postgres is stopped"**: Docker did not answer right before the move.
  Nothing was moved. Run `rejoin` again once `docker ps` answers.
- **"Postgres runs again in container"**: something started Postgres after `rejoin` had stopped it,
  such as a person or a script that does not take the deploy lock. Nothing was moved. Find out what
  it was, then run `rejoin` again, which stops Postgres once more.
- **"the primary is here"**: a standby still streams from this machine. Nothing was replaced.
- **The copy failed**: the old cluster is where the command said. Fix what the seed reported and run
  `scripts/host/seed-postgres-standby.sh b`.

