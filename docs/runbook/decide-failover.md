# Decide whether to fail over

On a node of two machines, one holds the [active role](../decisions/2026-12-active-role.md) and runs
the apps, and the other is its standby. This page is for deciding whether the standby takes over.
Below, machine `a` holds the role and machine `b` is the standby.

Open it when machine `a` does not answer, or when one of these alerts fires: "Standby cannot take
over", "Postgres standby is not streaming from its primary", "Standby readiness report is missing or
stale".

**Ready is not safe.** `standby status` says whether machine `b` could take over. It cannot see
whether machine `a` still runs. Before any promotion machine `a` has to be stopped and stay stopped:
with both running the apps, each takes writes the other never sees.

## Look

On the standby, as root:

```sh
appliancectl standby status
```

It changes nothing, takes up to half a minute, and exits 0 only when every check passes. When systemd
gives no answer about `filone-claim.service` it shows no screen and fails with that: the machine
cannot tell whether it is the standby.

```
Machine b of staging/example-1, 2026-12-25 14:05:12 UTC

Paths to machine a
  public endpoint    DOWN     no answer
  private link       DOWN     Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  Management path down too: machine a is dead, hung, powered off or cut off.
    Fail over, after making sure machine a is stopped and stays stopped.
    Machine b does not pass its checks: fix every FAIL below that machine a being down does not cause, or do not promote it.
  Management path up: machine a is alive. Do not promote.

Can machine b take over?  NO, 1 of 12 checks fail
  FAIL  postgres_streaming    Postgres's WAL receiver is not running
  ...
  ok    postgres_synchronous  machine a named this machine at 2026-12-25 14:01:09 UTC
  ...

What a promotion keeps
  WAL received 3/7A0001C8, replayed 3/7A0001C8, last transaction 2026-12-25 14:02:31 UTC
  Machine a's last answer on its synchronous standby, at 2026-12-25 14:01:09 UTC (4 min ago), named this machine
```

That is a lost active machine: there is nothing to stream from. Ten minutes after machine `a`'s last
answer `postgres_synchronous` and `commit` fail too, and say what the answer was.

The line under "Fail over" is there whenever a check fails, and on a lost active machine one always
does: the screen cannot tell which failures stand in the way. Those three fail because machine `a` is
down, and so does `blob_copy` once its last pass is fifteen minutes old. Read each of them all the
same, since `postgres_streaming` also fails on a Postgres that "is a primary" and `blob_copy` on a
copy that is seeding. Two more failures need machine `a` to fix and do not stop a promotion:
`openbao_addresses` when it names machine `a`'s entry alone, and `tokens` when it says only that the
host token "may not make this machine a voter". Any other `FAIL` has to be fixed before machine `b`
is promoted ([Read the checks](#read-the-checks)). A machine that was replaced and came back cut off shows the
same paths and advice about the machine that took over: its failing checks are what says not to
promote it.

## Read the paths

Test the management path yourself, then find the row:

| Public endpoint | Management path | Private link | Machine `a` | Decision |
|---|---|---|---|---|
| down | down | down | is dead, hung, powered off or has lost all its network | fail over, after making sure it is stopped and stays stopped |
| down | down | up | is alive and lost its uplink | do not promote; reach it through machine `b` |
| down | up | up | is alive, and the entry point failed | repair in place |
| down | up | down | is alive | do not promote |
| up | any | down or `UNKNOWN` | is alive; the private link failed and replication fell back | change no role; repair the link |
| up | any | up | is alive | nothing to decide |
| `HERE` or `OTHER` | any | down or `UNKNOWN` | may be alive | do not promote until it is known to be stopped |
| down | any | `UNKNOWN` | may be alive | do not promote until machine `b`'s private link is repaired, or machine `a` is known to be stopped |
| `HERE` | any | up | is alive | do not promote; route clients back to it |
| `OTHER` | any | up | is alive, and the entry point fails | do not promote; repair in place |

- `HERE` means that this machine answers at the public name. `OTHER` means that something else took the
  connection: a proxy with a 404 or a 502, a certificate that has expired or is not trusted, or a
  server that says nothing. It also means that a host refuses the connection: the host is up, and
  nothing listens there. `DOWN` means that DNS gave an address and nothing at it answered.
  `UNKNOWN` means that this machine could not ask, for example because DNS gave no address in time or
  this machine has no route to the address, so test the public name from elsewhere before you read
  the table. On staging `HERE` and `OTHER` both
  mean that machine `a`'s host is up.
  [Switch staging's entry point](switch-staging-entry-point.md) routes clients back from `HERE`.
- `PART` for the private link means that machine `a`'s host answers and not every service does: do not
  promote. Either Postgres or OpenBao answers and the other does not, or a port "refuses the
  connection", because the host is up and that service is down. A port that accepts connections counts
  as an answer, also when OpenBao "did not say whether it leads". `DOWN` means that neither port
  accepts or refuses a connection. `UNKNOWN` means that this machine "could not send": it has no
  route to machine `a`'s address, no address to send from, or its interface is down, so nothing was
  asked of machine `a`.
- A machine that is off and a network that drops the question look the same from here: both are
  `DOWN`. So is "no route to host", which a neighbour that does not answer gives, whether that is
  machine `a` or this machine's own gateway, and so is "network is unreachable" from a router on the
  way. The management path tells them apart.

## Read the checks

| Check | What a failure means, and what to do |
|---|---|
| `postgres_streaming` | The copy of Postgres stands still. Expected once machine `a` is down. With `a` up, look at `docker logs` of the Postgres container; a standby that cannot catch up is [seeded again](seed-postgres-standby.md#a-standby-that-fell-too-far-behind). "is a primary" means it was promoted already |
| `openbao_unsealed` | No secret can be read, so nothing deploys. [Recover from an expired unseal token](recover-expired-unseal-token.md) when `docker logs filone-openbao` says the seal token was refused |
| `openbao_addresses` | The Raft configuration lists a member at another address than its `machine.env`, or does not list this machine. This machine's own entry stops a promotion here. Machine `a`'s stops a switchover, and a promotion drops it. Correct either while machine `a` is up: [the entry under "When it fails"](switch-over-openbao.md#when-it-fails) says how |
| `tokens` | A token is close to expiring, or central refused to renew the seal token. A promotion restarts OpenBao, which then cannot unseal. Start `filone-reconcile.service` for the host token and `filone-seal-token-renew.service` for the seal token, and read why they failed. "may not make this machine a voter" means the `filone-host` policy predates promotions: run `provision-host-token.sh` with the root token while machine `a` is up. With `a` lost, a promotion still makes this machine the leader and then stops at its last step: run `provision-host-token.sh` on it then, and the promotion again |
| `images` | The apps' first deploy would pull the listed images. `docker pull` them now, while the registry answers |
| `certificates` | Clients would get an expired certificate, or the peers would refuse this OpenBao. See Caddy's log, or [rotate the peer certificate](rotate-openbao-peer-certificate.md) |
| `storage` | Fix the mount, the space or the pool first: the apps write here from their first minute. "which ingot binds, does not exist" names a directory that only the machine's bootstrap creates; create it as the bootstrap does, since Ingot cannot start without it |
| `blob_copy` | Blobs newer than the time it gives are missing here. "holds the role" means this machine ran the apps last and has pulled nothing since the other took over. [When the copy is behind](sync-piri-blobs.md#when-the-copy-is-behind) |
| `postgres_synchronous` | Machine `a` may have acknowledged writes that machine `b` lacks. See the next section |
| `commit` | The machines run different configuration. Wait one reconcile pass, then read the journal of `filone-reconcile.service` on the machine behind |
| `chain_rpc` | Piri could not prove from here. 403 is a refused token: "A Piri crash-loops on the chain endpoint" in the [runbook](../RUNBOOK.md) |
| `registrar` | Piri could not register from here. Check this machine's way out to the internet |

Two limits:

- `openbao_unsealed`, `openbao_addresses` and `tokens` pass on a machine whose OpenBao is cut off from its leader, for about
  two days. The OpenBao peer alerts and a stale reconcile stamp show that.
- `images` fails after every change of a pin, because nothing pulls the apps' images on a machine that
  runs no apps. Pull each one by hand.

A failed check is a reason to wait only if waiting can bring machine `a` back or fix the check.

## Read what a promotion keeps

The last part of the screen gives how far machine `b`'s Postgres got, and machine `a`'s last answer
about its synchronous standby.

- **It named this machine.** At that moment every write machine `a` acknowledged was on machine `b`
  first. Writes from the time since may be missing, because `a` can have stopped waiting for `b`.
- **It named no standby, or gave a setting that does not wait for this machine.** Writes after "last
  named this machine" may be missing on `b`, and a promotion loses them. If machine `a`'s disks may
  survive, weigh bringing it back instead.
- **It has never said.** Nothing tells what is missing.

## Fail over

Each step is on its own page. Stop at the first one that fails. How machine `a` is stopped depends on
where clients arrive:

- **The address moves with the role.** Nothing of machine `a` is needed. Power it off.
- **The entry point is machine `a`'s own host, as on staging today.** While that host is off, clients
  reach neither machine. Either they stay down until it is back, or the host stays up with its
  containers stopped. For that, on machine `a`: `scripts/host/active-role.sh stand-down` stops the apps
  and its OpenBao, and its record keeps the machine from taking the role back. Then `docker stop` its
  Postgres container: a container stopped by hand stays stopped, and reconcile deploys nothing on a
  machine whose OpenBao may not start. To keep blobs that only machine `a` has,
  [hold the blob sync](sync-piri-blobs.md#hold-the-sync) on machine `b` before step 7, for the reason
  in step 8.

1. Stop machine `a` in one of these ways. Step 1 of
   [Promote a standby's OpenBao](promote-openbao.md#promote) says what an old leader does if it
   starts again.
2. Run `appliancectl standby status` once more, and save the screen. With `a`'s host left up, its Caddy
   still answers, so the paths go on advising against a promotion that you have now made safe.
3. [Promote machine `b`'s OpenBao](promote-openbao.md).
4. [Promote machine `b`'s Postgres](move-postgres-primary.md#after-the-primary-is-lost). Stop after its
   promotion: that page goes on to the blob sync's hold and the active role, which are steps 5 and 7
   here.
5. Read [After an unplanned failover](sync-piri-blobs.md#after-an-unplanned-failover) for the blobs.
6. Route clients to machine `b`: move the address, or on staging
   [switch the entry point](switch-staging-entry-point.md), once machine `a`'s host is up.
7. Take the role on machine `b`: `scripts/host/active-role.sh resume`. Reconcile then deploys the apps.
8. When machine `a` is started again, its first blob sync pass, about a minute after boot, deletes
   every blob that machine `b` lacks, unless machine `b` has held the blob sync since before step 7.
   The page in step 5 says how to copy them to machine `b` and lift the hold. Then
   [bring it back as the standby](move-postgres-primary.md#bring-the-old-primary-back-as-the-standby):
   first its OpenBao rejoins, then its Postgres.
