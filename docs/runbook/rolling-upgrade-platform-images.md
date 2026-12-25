# Upgrade a platform image one machine at a time

On a node with machines, a platform image can change on one machine before the other. The new pin
goes in the standby's `nodes/<node>/machines/<letter>/platform-versions.env` first, which overrides
`platform/versions.env` on that machine alone. A commit there redeploys that machine and nothing
else. [The machines record](../decisions/2026-12-machines-of-a-node.md) says why.

`platform-versions.env` may only pin images, as `NAME_IMAGE=...` lines. Any other line stops the
deploy. Postgres moves this way by minor versions only: streaming replication needs both machines
on one major version, so a major upgrade is its own procedure.

1. Pin the new image on the standby, staging's machine `b` today. For a Postgres image, first put
   a hold on the primary, so that the standby's restart does not stall the node's writes
   ([Before stopping a standby on purpose](seed-postgres-standby.md#before-stopping-a-standby-on-purpose)):

   ```sh
   # nodes/staging/eu-central-3/machines/b/platform-versions.env
   OPENBAO_IMAGE=openbao/openbao:2.7.4
   ```

   Merge. Within five minutes `b`'s reconcile pass redeploys its platform with the new image, and
   `a`'s finds nothing to do.

2. Check the standby. Its container runs the new image, its reconcile passes exit 0, and, for
   OpenBao, the Raft peers on the leader still list it as a non-voter:

   ```sh
   docker ps --format '{{.Names}} {{.Image}}'
   journalctl -u filone-reconcile.service -n 50
   ```

3. Swap roles, so that the machine still on the old image becomes the standby. Until the
   switchover exists ([story 1551](https://app.shortcut.com/filone/story/1551)), skip this step:
   the next one then upgrades the machine that serves, in place, as a single-machine node would.

4. Pin the same image on the other machine, in its own `platform-versions.env`, and merge. Check it
   as in step 2.

5. Fold the pin back. Set the image in `platform/versions.env` and empty the machines'
   `platform-versions.env` files, leaving their comment, in one commit. Both machines then resolve
   to the image they already run, so neither recreates anything.

To back out after step 1, delete the line from the standby's `platform-versions.env` and merge. The
standby redeploys with the node's image.
