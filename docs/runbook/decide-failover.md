# Decide whether to fail over

On a node of two machines, one holds the [active role](../decisions/2026-12-active-role.md) and runs
the apps, and the other is its standby. This page is for deciding whether the standby takes over.
Below, machine `a` holds the role and machine `b` is the standby.

Open it when machine `a` does not answer, or when one of these alerts fires:

- "Standby cannot take over"
- "Postgres standby is not streaming from its primary"
- "Standby readiness report is missing or stale"

**Ready is not safe.** `standby status` says whether machine `b` could take over. It cannot see
whether machine `a` still runs. Before any promotion machine `a` has to be stopped and stay stopped:
with both running the apps, each takes writes the other never sees.

## Look

On the standby, as root:

```sh
appliancectl standby status
```

It changes nothing, takes up to half a minute, and exits 0 only when every check passes:

```
Machine b of staging/example-1, 2026-12-25 14:05:12 UTC

Paths to machine a
  public endpoint    DOWN   gave no answer within 10s
  private link       DOWN   Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  Management path down too: machine a is dead, hung, powered off or cut off.
    Fail over, after making sure machine a is stopped and stays stopped.
  Management path up: machine a is alive. Do not promote.

Can machine b take over?  YES, all 11 checks pass
  ok    postgres_streaming    streaming from the primary
  ...
```

On the machine that holds the role it says so and exits 1.

## Read the paths

Test the management path yourself, then find the row:

| Public endpoint | Management path | Private link | Machine `a` | Decision |
|---|---|---|---|---|
| down | down | down | is dead, hung, powered off or has lost all its network | fail over, after making sure it is stopped and stays stopped |
| down | down | up | is alive and lost its uplink | do not promote; reach it through machine `b` |
| down | up | up | is alive, and the entry point failed | repair in place |
| down | up | down | is alive | do not promote |
| up | any | down | is alive; the private link failed and replication fell back | change no role; repair the link |
| up | any | up | is alive | nothing to decide |

- `HERE` for the public endpoint means that clients already reach machine `b`. It says nothing about
  machine `a`, so read the row as down.
- `PART` for the private link means that Postgres or OpenBao answers and the other does not. Machine
  `a` is alive: do not promote.

## Read the checks

| Check | What a failure means, and what to do |
|---|---|
| `postgres_streaming` | The copy of Postgres stands still. Expected once machine `a` is down. With `a` up, look at `docker logs` of the Postgres container; a standby that cannot catch up is seeded again, on the page about seeding a Postgres standby. "is a primary" means it was promoted already |
| `openbao_unsealed` | No secret can be read, so nothing deploys. [Recover from an expired unseal token](recover-expired-unseal-token.md) when `docker logs filone-openbao` says the seal token was refused |
| `tokens` | A token is close to expiring, or central refused to renew the seal token. A promotion restarts OpenBao, which then cannot unseal. Start `filone-reconcile.service` for the host token and `filone-seal-token-renew.service` for the seal token, and read why they failed |
| `images` | The apps' first deploy would pull the listed images. `docker pull` them now, while the registry answers |
| `certificates` | Clients would get an expired certificate, or the peers would refuse this OpenBao. See Caddy's log, or [rotate the peer certificate](rotate-openbao-peer-certificate.md) |
| `storage` | Fix the mount, the space or the pool first: the apps write here from their first minute |
| `blob_copy` | Blobs newer than the time it gives are missing here. "holds the role" means this machine ran the apps last and has pulled nothing since the other took over. [When the copy is behind](sync-piri-blobs.md#when-the-copy-is-behind) |
| `postgres_synchronous` | Machine `a` may have acknowledged writes that machine `b` lacks. See the next section |
| `commit` | The machines run different configuration. Wait one reconcile pass, then read the journal of `filone-reconcile.service` on the machine behind |
| `chain_rpc` | Piri could not prove from here. 403 is a refused token: "A Piri crash-loops on the chain endpoint" in the [runbook](../RUNBOOK.md) |
| `registrar` | Piri could not register from here. Check this machine's way out to the internet |

Two things a passing or failing check does not tell:

- `openbao_unsealed` and `tokens` pass on a machine whose OpenBao is cut off from its leader, for about
  two days. The OpenBao peer alerts and a stale reconcile stamp show that.
- `images` fails after every change of a pin, because nothing pulls the apps' images on a machine that
  runs no apps. Pull each one by hand.

A failed check is a reason to wait only if waiting can bring machine `a` back or fix the check. The
checks that need machine `a` fail ten minutes after its last answer, whatever state `b` is in.

## Read what a promotion keeps

The last part of the screen gives how far machine `b`'s Postgres got, and machine `a`'s last answer
about its synchronous standby.

- **It named this machine.** At that moment every write machine `a` acknowledged was on machine `b`
  first. `a` can have stopped waiting for `b` after that answer, so writes from the time since may
  be missing.
- **It named no standby, or another.** Writes that `a` acknowledged after "last named this machine"
  may be missing on `b`, and a promotion loses them. If machine `a`'s disks may survive, weigh
  bringing it back instead.
- **It has never said.** Nothing tells what is missing.

## Fail over

Each step is on its own page. Stop at the first one that fails.

1. Make sure machine `a` is stopped and stays stopped: power it off through its provider. Step 1 of
   [Promote a standby's OpenBao](promote-openbao.md#promote) says what an old leader does if it
   starts again.
2. Run `appliancectl standby status` once more, and save the screen.
3. [Promote machine `b`'s OpenBao](promote-openbao.md).
4. Promote machine `b`'s Postgres, on the page about moving the Postgres primary.
5. Read [After an unplanned failover](sync-piri-blobs.md#after-an-unplanned-failover) for the blobs.
6. Route clients to machine `b`. On staging that is
   [the entry point's target](switch-staging-entry-point.md), which needs machine `a`'s host up.
7. Take the role on machine `b`: `scripts/host/active-role.sh resume`. Reconcile then deploys the apps.
8. Before machine `a` starts again, [rejoin its OpenBao](rejoin-openbao.md) and seed its Postgres
   again, on the page about seeding a Postgres standby. It then is the standby.
