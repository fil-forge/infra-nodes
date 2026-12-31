# Put a running machine under the active role

A machine is under the [active role](../decisions/2026-12-active-role.md) only while its
`/etc/fil-one/node.conf` sets `FILONE_ACTIVE_ROLE=true`. A machine set up before the role existed
runs the apps without it. The steps below switch such a machine over while it runs the apps.

A node needs this once, when it gets a standby:

- Without the switch, a machine that comes back after a failover starts the apps again by itself, next
  to the promoted machine.
- The [blob sync](sync-piri-blobs.md) pairs no machine without it, and says
  `no blob sync: FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf`.

The steps were run once, on staging. The cases under "When it fails" and "Going back" come from
reading the scripts, and have not been run.

## Do not let reconcile do it

Do not add the line to `node.conf` while `filone-reconcile.timer` runs. A pass that finds the switch
on tries to take the role. If it does not get it, for example because the other machine's OpenBao
gives no answer, the same pass **stops every app container and removes each one that has no gate**,
which on this machine is all of them. A pass that does get the role leaves the apps running without
their gate.

## What it interrupts

- **OpenBao on this machine restarts once.** It has a leader again after 15 to 30 seconds. Until
  then Ingot cannot wrap or unwrap object keys through it.
- **Each Piri restarts, one at a time**, once it reports that no proof is at risk. Then Ingot
  restarts, and after it Bucket Intelligence and the import service where the node runs them. S3 is
  down while Ingot restarts.
- **Postgres is not restarted**, and a standby goes on streaming.

On staging the role took 23 seconds and the apps about three minutes. A Piri in a challenge window
can add up to 45 minutes.

## Which machine goes first

The machine that runs the apps, with the steps below. Until it has the switch, no failover is safe:
it would start the apps again when it came back.

The other machine runs no apps, so nothing on it has to restart. Once the first one holds the role,
[add the switch there](#the-other-machine).

## What it needs

Run everything as root on the machine that runs the apps, in Bash (staging's login shell is Fish),
from the checkout.

- **`without-postgres.yml` in the node's platform directory.** The claim fails without it: until
  the machine holds the role, the platform project is read with that file.

  ```sh
  . /etc/fil-one/node.conf
  ls "nodes/$FILONE_NODE/platform/without-postgres.yml"
  ```

  `prod/us-east-2` has none yet. Commit one first, as staging's.

- **OpenBao leads and is unsealed.** Both of these have to hold, `Sealed` as `false` and `is_self` as
  `true`:

  ```sh
  docker exec -e BAO_ADDR=http://127.0.0.1:8200 filone-openbao bao status
  docker exec -e BAO_ADDR=http://127.0.0.1:8200 filone-openbao bao read sys/leader
  ```

- **A seal token that central still accepts.** OpenBao restarts, and does not unseal on an expired or
  revoked one. This renews it and prints `seal token renewed at ...`:

  ```sh
  scripts/host/renew-seal-token.sh
  ```

- **The other machine's OpenBao answers, as a non-voter**, or the node has no other machine. Step 2
  checks it.
- **Reconcile is up to date.** The last pass in `journalctl -u filone-reconcile.service -n 50` says
  `nothing to deploy`. Hold merges to the node until the end: the claim starts a pass, which deploys
  whatever was merged since.
- **A quiet moment**, since the Piris and Ingot restart.

## Switch it over

1. Stop reconcile, and wait for a pass in flight:

   ```sh
   systemctl stop filone-reconcile.timer
   flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
   ```

   Keep it stopped until step 7.

2. Ask whether the machine may take the role, with the switch on for this command alone:

   ```sh
   FILONE_ACTIVE_ROLE=true scripts/host/active-role.sh status
   ```

   It changes nothing. Go on only when it prints this, with no `NOTE` above it:

   ```
   this machine does not hold the active role
   and may take it with 'active-role.sh resume'
   apps gate: closed
   OpenBao gate: closed
   ```

   - `and may not take it: ...` gives the reason. [When it fails](#when-it-fails) lists them.
   - `NOTE: machine <letter>'s OpenBao does not say whether it leads` does not stop `resume`. Find
     out why first, and go on only once you know that machine is not running the apps.
   - `the active role is off on this machine` means that `node.conf` already has a
     `FILONE_ACTIVE_ROLE` line with another value, which wins over the command's. Delete that line.

3. Turn the switch on:

   ```sh
   echo FILONE_ACTIVE_ROLE=true >>/etc/fil-one/node.conf
   grep FILONE_ACTIVE_ROLE /etc/fil-one/node.conf
   ```

   It prints the one line. Nothing reads it yet.

4. Enable the unit that closes the gates at boot:

   ```sh
   systemctl enable --now filone-gates.service
   journalctl -u filone-gates.service -n 5
   ```

   The journal says `every gate stays closed`. No container has a gate yet, so nothing stops. The
   unit's first run comes before the claim because it deletes the gates that the claim opens.

5. Take the role:

   ```sh
   scripts/host/active-role.sh resume
   ```

   It ends with `this machine holds the active role`. The claim opens OpenBao's gate, recreates
   OpenBao's container with it and waits up to 90 seconds for a leader. Then it records the claim,
   opens the apps gate and starts a reconcile pass, which finds nothing to deploy.
   `journalctl -u filone-claim.service` has its output.

6. Recreate the apps with their gate. They still run in the containers from before the switch, which
   Docker would start at the next boot whether or not the machine holds the role:

   ```sh
   scripts/host/deploy-apps.sh
   ```

   It waits for the pass that step 5 started. It ends with `=== apps deploy complete ===`.

7. Start reconcile again:

   ```sh
   systemctl start filone-reconcile.timer
   ```

   Its next pass, about a minute later, says `nothing to deploy`.

**The next platform deploy restarts OpenBao once more, and the apps with it.** The claim does not
record the container it recreated, so that deploy counts OpenBao as changed: it waits until every
Piri is safe at once, stops Ingot and the Piris, recreates OpenBao and starts them again. It comes
with the next merge that touches the platform, `scripts/host/` or `node.env`. To have it in the same
quiet moment, run `scripts/host/deploy-platform.sh` between steps 6 and 7. That was not part of the
run on staging.

Running the node's bootstrap script again writes `node.conf` without the switch. Add the line back
before the next reconcile pass.

## Check it

```sh
scripts/host/active-role.sh status
```

It prints `this machine holds the active role`, and both gates as `open`.

Every app container binds the apps gate, and OpenBao its own:

```sh
for c in filone-openbao $(docker ps -a --filter label=com.docker.compose.project=filone-apps \
  --format '{{.Names}}'); do
  echo "$c: $(docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' "$c" |
    grep '^/run/fil-one/gate/')"
done
```

A line that ends after the colon is a container without a gate: run `deploy-apps.sh` again.

In Grafana, [`filone_active_role`](../observability.md#the-active-role) is 1 for this machine.

## The other machine

Its OpenBao has to be a non-voter, which [the join](add-machine-to-node.md#5-join) makes it. On it,
add the line as in step 3 and leave its reconcile timer running: there are no apps to stop. Its next
pass enables `filone-gates.service` and says `not taking the active role: ...` and why. Do not run
`resume` there.

Leave its `FILONE_POSTGRES=false` line until the switch is on: with neither, a machine runs the
apps. [Seeding its Postgres](seed-postgres-standby.md#before-you-start) is when that line goes.

## Going back

Only while `active-role.sh status` says the machine does not hold the role, and OpenBao's container
has no gate yet, which the loop in [Check it](#check-it) shows. The apps still run as before then,
and this undoes steps 3 and 4:

```sh
sed -i '/^FILONE_ACTIVE_ROLE=/d' /etc/fil-one/node.conf
systemctl disable --now filone-gates.service
systemctl start filone-reconcile.timer
```

Delete the line before you start the timer. The other order lets a pass stop the apps.

Once OpenBao has its gate, go forward: fix what failed and run `resume` again. With the switch off
nothing opens that gate after a reboot, and Docker then refuses to start OpenBao.

**Once the machine holds the role, do not stop `filone-active.target` or `filone-claim.service`, and
do not run `stand-down`.** Each gives the role up: it stops every app without waiting for a proving
window, removes those that have no gate, and stops OpenBao, because its member votes. If it happened,
`scripts/host/active-role.sh resume` takes the role again, and its reconcile pass deploys the apps.

## When it fails

While reconcile stays stopped, a `resume` that fails stops no app. Do not start the timer before the
machine holds the role or the switch is off again.

`refusing the active role: ...` from `resume` comes before anything is restarted. Fix the reason and
run it again, or [go back](#going-back):

- **"machine ... 's OpenBao leads the node, so machine ... was promoted"**: that machine's OpenBao
  leads or votes. If the leadership was moved there on purpose,
  [switch it over](switch-over-openbao.md) to this machine first. Otherwise find out which machine
  the node's data is on before anything else.
- **"this machine's OpenBao is a non-voter"**: the same, seen from this machine.
- **"holds standby.signal"**: this machine's Postgres is a replica, so it is the standby.
- **"expected one Postgres cluster under ..."**: the directory holds none, or more than one.
- **"this machine runs without Postgres"**: `node.conf` has `FILONE_POSTGRES=false`. This is not the
  machine that runs the apps.

`A dependency job for filone-active.target failed` means the claim had started.
`journalctl -u filone-claim.service -n 50` says where it stopped:

- **Docker Compose cannot open `without-postgres.yml`**: OpenBao was not touched.
  [Go back](#going-back), merge the file, and start over once a reconcile pass has brought it.
- **"no seal token at ..."**, or **"the nftables table that limits OpenBao's published ports to the
  peers is not loaded"**: OpenBao was not touched. Restore the token, or run
  `scripts/host/openbao-firewall.sh`, then `resume` again.
- **"this machine's OpenBao has no leader"**: OpenBao was recreated and is sealed or has not elected
  itself. The apps run, but Ingot cannot use its keys. `docker logs filone-openbao` says which.
  - If it was only slow, run `resume` again once the `sys/leader` command in
    [What it needs](#what-it-needs) says `is_self` is `true`.
  - If the seal token is refused, delete the switch from `node.conf` and disable
    `filone-gates.service`, as in [Going back](#going-back), but leave the timer stopped. Then
    [recover from an expired unseal token](recover-expired-unseal-token.md), which recreates OpenBao
    without the gate, and start over at step 1. With the switch still on, that procedure would deploy
    a platform without Postgres.
- **"a blob sync pass still holds ..."**: OpenBao is up with its gate, and the apps gate is closed.
  The message names the command that finds the process. Run `resume` again once it has ended.

After the machine holds the role:

- **`deploy-apps.sh` fails**, because a Piri found no safe window or did not come up healthy. The
  machine holds the role, and the message names the Piri. Run `deploy-apps.sh` again until it
  completes. Reconcile does not do it for you: no commit changed, so its passes say
  `nothing to deploy` while a container without the gate runs.
- **The apps were stopped by a reconcile pass** that ran with the switch on and without the role.
  Their data is on bind mounts and is untouched. Fix what kept the machine from the role and run
  `resume`: its pass deploys the apps, with their gate.
