# Sync the Piri blobs to the standby

On a node of two machines whose Piris keep their blobs on local disk, the machine without the
[active role](../decisions/2026-12-active-role.md) keeps a copy of those blobs, so that a failover
finds them where Piri starts next. It pulls them from the other machine with `rsync` over SSH. A
node whose Piris keep their blobs in object storage, as `prod/us-east-2`'s does, needs none of this.

Both machines have to set `FILONE_ACTIVE_ROLE=true` in `/etc/fil-one/node.conf`: a machine without it
syncs nothing. [Put a running machine under the active role](put-machine-under-active-role.md) says
how to set it on one that already runs the apps.

The pulls go to the other machine's `OPENBAO_ADDRESS`, which is public, so they cross the internet,
and each machine has to reach the other's port 22.

The commands below that name a file on the control volume or in the data directory load the
machine's configuration with `filone_init`, as the host scripts do. So the directories are the ones
`appliancectl` uses, wherever the node sets them: in `machine.env`, in `node.env`, or nowhere, which
leaves the defaults. A command stops with an error, and changes nothing, when the configuration
cannot be read or the control volume is not mounted.

**Nothing here starts Piri, and nothing may.** A Piri that starts on a machine whose Postgres has
not been promoted finds no proof set in its database, and would create a second one on chain and
pay for it. The blobs being there is no sign that Piri may start: the failover's own steps decide
that, after the promotion.

## How a pass works

`filone-blob-sync.timer` runs `appliancectl blob-sync pull` on both machines, ten seconds after the
last pass ended. Reconcile enables the timer once a machine has its key and trusts the other's.

- On the machine that runs the apps a pass does nothing. On the other it makes this machine's copy
  of every Piri's `pdp/datastore` and `ipni` directories what the other machine's are: it copies
  what is new and deletes what that machine no longer has.
- A blob written during a pass arrives with the next one. `piri_blob_sync_complete_until_timestamp_seconds`
  is the start of the last pass that succeeded: the copy holds everything older.
- Piri writes a blob under a `staged-` name and renames it once it is whole, so on a store that
  takes writes a pass often lists a file that is gone when rsync comes to send it. That is not a
  failure: rsync ends with status 24, which `piri_blob_sync_last_pass_exit_code` then shows, and
  the pass counts as complete.
- The claim of the active role stops a pass in flight and holds the pass's lock before it opens the
  apps gate, so no pass deletes under a Piri that has just started.
- A machine that gave up the role holds the node's blobs until the other machine takes it, so it
  pulls nothing until then: before each pass it asks the other machine what it is. Once that
  machine holds the role, the next pass makes this one a copy of it. Every claim of the role is
  recorded in `active-role-claimed` on the control volume, and a pass that succeeds removes the
  record, so a machine that has it ran the apps last, however it gave the role up.
- A pass leaves 50 GiB free on the disk of the data directory, which the control volume may share
  with OpenBao and Postgres. Under that it copies nothing and only deletes what the other machine
  deleted, which may make room; a pass that reaches it while copying is stopped.
- A machine's first copy takes hours. A machine that never ran the apps holds `blob-sync-seeding`
  on its control volume from its first pass until one succeeds, and refuses to serve: a partial
  copy must not become the source that the full one is cut down to. A machine that ran the apps
  gets no marker from its first pass, so it serves its blobs again if it takes the role back.
- `blob-sync-hold` on a machine's control volume [stops the sync](#hold-the-sync) until an operator
  removes it.

## Set up the keys

Each machine has a key of its own, which never leaves it. Its public half and the machine's SSH host
key are committed, as its OpenBao certificate is, and the other machine trusts exactly those.

1. Both machines need `rsync` and the `rrsync` that Ubuntu's `rsync` package installs with it:

   ```sh
   command -v rsync rrsync
   ```

2. On each machine, as root:

   ```sh
   appliancectl blob-sync keygen
   ```

   It prints two files to commit, `blob-sync.pub` and `ssh_host_ed25519_key.pub`, both under
   `nodes/<node>/machines/<letter>/`. Running it again prints the same two.

3. Commit the four files and merge. Each machine's next reconcile pass trusts the other's.

4. Check it from each machine, with the other machine's address:

   ```sh
   ssh -i /etc/fil-one/blob-sync-key -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
     -o UserKnownHostsFile=/etc/fil-one/blob-sync-known-hosts root@<address> true
   ```

   `ERROR: this key only answers a blob-sync pull` is the answer of a machine that trusts the key.
   `Permission denied (publickey)` means it does not: its reconcile pass has not run since the
   merge, or its sshd does not read `authorized_keys2`, which the pass warns about.
   `Host key verification failed` means the committed host key is not the one the machine serves.

## What a key can do

Reconcile writes the other machine's key to `/root/.ssh/authorized_keys2`, a file it owns whole.
sshd reads that file next to `authorized_keys` by default, so the operators' keys are in a file
reconcile never opens.

- The key is accepted from the other machine's address alone, and runs one command whatever its
  holder asks for: `appliancectl blob-sync serve`.
- That command hands rsync a Piri's `pdp/datastore` and `ipni` directories, read-only, and nothing
  else in the data directory. A Piri's config, keystore and `allow-new-proof-set` marker never
  cross: a marker that did would let the other machine's Piri create a second proof set.
- It answers only on the machine that ran the apps last: the one that holds the active role, or one
  that claimed the role since it last pulled. A copy is never the source.

To stop trusting a machine, delete its two committed files; the next reconcile pass of the other
machine removes the trust. Deleting the node's whole `machines/` directory removes it on both. To
replace a machine's key, delete `/etc/fil-one/blob-sync-key` and `blob-sync-key.pub` on it, run
`keygen` again and commit what it prints. That machine's pulls fail until the other one has
reconciled the commit.

## A planned switchover

The blobs move with these steps; Postgres, OpenBao and the entry point have their own.

1. On the machine that runs the apps, once Piri may stop:

   ```sh
   scripts/host/active-role.sh stand-down
   ```

   It returns when the apps have stopped. The machine goes on serving its blobs, because it ran the
   apps last. Until the apps have stopped it refuses a pull, so that none passes for the last one
   while they still write: `systemctl stop filone-active.target` returns before they have.

   `stand-down` also returns without an error when an app could not be stopped. Then the machine
   refuses a pull for as long as a Piri runs, and step 2 fails with the name of its container:
   `docker stop` it, then run step 2 again.

2. On the other machine, twice:

   ```sh
   systemctl start filone-blob-sync.service && systemctl start filone-blob-sync.service
   ```

   Each call waits for a pass and fails if the pass failed. The first may only have waited for a
   pass that was already running, so the second is the one that started after the apps stopped.
   When both succeed, this machine holds every blob.

3. [Promote Postgres](move-postgres-primary.md#a-planned-move) and move the rest, then
   `scripts/host/active-role.sh resume` on this machine.

The machine that gave up the role pulls nothing until this one holds it, and is a copy of it from
its next pass on.

## After an unplanned failover

The promoted machine's copy is as old as its last pass that succeeded. On that machine:

```sh
bash -euc '. /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
  cat "$FILONE_CONTROL_DIR/blob-sync-pulled" || true; ls "$FILONE_CONTROL_DIR/blob-sync-seeding"'
```

The first file holds the start of that pass, in UTC. The second is there only if the machine's first
copy never finished.

Blobs written after that time were on the lost machine alone. Piri's database may still name them,
and Piri then fails to prove or serve them. On staging that loss is accepted.

When the lost machine comes back, it is the one without the role, so it pulls. Unless the sync is
held, its first pass deletes: about a minute after it boots, every blob the promoted machine does
not have is gone. To keep those blobs, with `a` the lost machine and `b` the promoted one:

1. On `b`, before it takes the active role, [hold the sync](#hold-the-sync). `a` pulls only from a
   machine that holds the role, so it cannot have deleted anything yet. Once `b` has the role, the
   passes of `a` fail with exit code 12 and delete nothing.

2. Once `a` is back, list the blobs only it has, from a computer that reaches both machines as root:

   ```sh
   data='set -euo pipefail; . /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
     cd "$FILONE_DATA_DIR"'
   list='find piri-*/pdp/datastore piri-*/ipni -type f ! -path "*/.temp/*" | LC_ALL=C sort'
   ssh root@<a> "bash -c '$data; $list'" >blobs-a &&
     ssh root@<b> "bash -c '$data; $list'" >blobs-b &&
     LC_ALL=C comm -23 blobs-a blobs-b >blobs-only-a
   wc -l blobs-only-a
   ```

   Some of them may be blobs `b` has deleted since. Copying those back costs only their space.

3. Copy them to `b`, or give them up and go on to step 4. Piri may go on running on `b`: each file
   appears there whole, and none that `b` has is replaced.

   ```sh
   ssh root@<a> "bash -c '$data; tar -cf - -T -'" <blobs-only-a |
     ssh root@<b> "bash -c '$data
       mkdir blobs-from-a; tar -xf - -C blobs-from-a
       cp -rl --update=none blobs-from-a/. .; rm -r blobs-from-a'"
   ```

   Then run step 2 again: it lists nothing once `b` has them all.

4. Lift the hold on `b`. The next pass of `a` deletes everything `b` does not have, and `a` is a
   copy again.

If `b` was held only after it took the role, a pass of `a` that had already started goes on, and it
deletes before it copies. What it deleted is gone.

## Hold the sync

On either machine:

```sh
bash -euc '. /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
  touch "$FILONE_CONTROL_DIR/blob-sync-hold"; ls "$FILONE_CONTROL_DIR/blob-sync-hold"'
```

It prints the file it made. The same with `rm` in place of `touch`, and without the `ls`, lifts it. It outlasts a reboot, and reconcile leaves it
alone. Stopping the timer does not hold the sync: the next reconcile pass starts it again.

- On the machine that pulls, every pass copies and deletes nothing, and fails with exit code -2. A
  pass that was already running goes on, unless `systemctl stop filone-blob-sync.service` stops it.
- On the machine that serves, the other machine's passes are refused before anything is listed or
  deleted. They fail there with exit code 12, and the journal there names the machine that holds
  the sync. A pass it was already serving goes on.

While the sync is held the node has no fresh second copy of its blobs, and the alert below fires
after fifteen minutes. A hold changes nothing about which machine may take the active role.

## When the copy is behind

The alert fires when a standby's copy is more than fifteen minutes behind, or has never been
complete. A first copy fires it for as long as it takes: the machine reports
`piri_blob_sync_seeding 1` from before its first transfer starts. On the machine that pulls:

```sh
journalctl -u filone-blob-sync.service -n 50
```

`piri_blob_sync_last_pass_exit_code` says how the last pass ended:

| Exit code | Meaning |
|---|---|
| 0, 24 | The pass succeeded. 24 means blobs were deleted on the other machine while it ran |
| -1 | The pass copied nothing. The journal says why: no key, the other machine's host key not installed, the data directory not mounted, a Piri running on a machine without the role, systemd giving no answer about the claim of the role, both machines saying that they ran the apps last, or less than the reserve free on the disk |
| -2 | The sync is [held](#hold-the-sync) on this machine, so the pass copied and deleted nothing |
| 20 | The pass was stopped because the disk reached its reserve while it copied, or could no longer be measured |
| 255 | SSH could not connect: port 22 is closed between the machines, the other machine does not trust this one's key, or it serves another host key than the committed one |
| 12 | The other machine refused. Its reason follows `refusing to serve blobs:` in the journal: it did not run the apps last, its apps are still stopping or its systemd does not say whether they have, a Piri runs on it without the role, the sync is [held](#hold-the-sync) on it, its first copy never finished, or a store has no `SHARDING` file |
| 23 | Some files could not be read or written, such as on a full disk |
| 30, 35 | The other machine went silent for two minutes |

A pass the other machine refuses deletes nothing, and so does one in which that machine could not
read some of its files: rsync then skips its deletions.

## Both machines say they ran the apps last

A machine that gave up the role counts as the one that ran the apps last until a pass of its own
succeeds. If none did while the other machine had the role, and that machine then gives it up too,
each holds blobs the other may lack, and both refuse to pull.

Decide which machine ran the apps last. On the other one, whose blobs are the older copy:

```sh
bash -euc '. /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
  rm "$FILONE_CONTROL_DIR/active-role-claimed"'
```

Its next pass mirrors the first machine, and deletes what that one does not have.

## Reseed a copy

To build a machine's copy again from nothing, on that machine, while it does not run the apps. Lift
a [hold](#hold-the-sync) on either machine first, or the emptied stores stay empty:

```sh
systemctl stop filone-reconcile.timer                  # a pass would enable the timer again
systemctl disable --now filone-blob-sync.timer
systemctl stop filone-blob-sync.service
bash -euc '. /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
  touch "$FILONE_CONTROL_DIR/blob-sync-seeding"
  find "$FILONE_DATA_DIR"/piri-*/pdp/datastore "$FILONE_DATA_DIR"/piri-*/ipni -mindepth 1 -delete'
systemctl start filone-reconcile.timer
```

The marker keeps the machine from serving, and from reporting a complete copy, until a pass
succeeds. The next reconcile pass enables the timer, and the node has no second copy until then.

A machine that was promoted while `blob-sync-seeding` was still there runs the apps on a partial
copy, and refuses to serve it. Deleting the marker makes that copy the node's blobs: the other
machine then mirrors it and deletes what it alone holds. Do it only once those blobs are given up,
or have been copied over by hand.
