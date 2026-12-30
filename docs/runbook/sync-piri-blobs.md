# Sync the Piri blobs to the standby

On a node of two machines whose Piris keep their blobs on local disk, the machine without the
[active role](../decisions/2026-12-active-role.md) keeps a copy of those blobs, so that a failover
finds them where Piri starts next. It pulls them from the other machine with `rsync` over SSH. A
node whose Piris keep their blobs in object storage, as `prod/us-east-2`'s does, needs none of this.

The pulls go to the other machine's `OPENBAO_ADDRESS`, which is public, so they cross the internet,
and each machine has to reach the other's port 22.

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
