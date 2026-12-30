# Promote a standby's OpenBao

On a node with two machines, the active machine's OpenBao is the leader and the only Raft voter,
and the standby's is a non-voter. When the active machine is lost, the standby's OpenBao keeps
answering reads and transit operations from its own copy and refuses every write. A promotion makes
it the leader and the only voter. [The machines record](../decisions/2026-12-machines-of-a-node.md#moving-the-leader)
says why it works the way it does.

A promotion covers OpenBao alone. Postgres, the apps and the entry point move in steps of their own.

To move the leader away from a machine that still works, [switch over](switch-over-openbao.md)
instead.

## Before a node needs it

The promotion ends with a call the host token makes, which the `filone-host` policy has to allow.
A store whose policy was written before promotions existed lacks that line, and only the root token
can add it, through a leader. Once per node, on either machine, while the leader is up:

```sh
scripts/host/provision-host-token.sh
```

The standby's [readiness checks](decide-failover.md#read-the-checks) report a policy that lacks the
line as `tokens`, and a Raft entry this promotion would refuse as `openbao_addresses`.

## Promote

1. Make sure the lost machine is stopped and stays stopped. The script cannot see a leader that is
   running and cut off from the standby. An old leader that starts on its old store takes
   leadership back within a minute and serves what it held when it stopped, and the writes the
   promoted machine took in between are refused there. In a rehearsal that stops only the old
   leader's OpenBao, stop that machine's `filone-reconcile.timer` first: reconcile starts a stopped
   platform container within five minutes. [Rejoin the machine that led before](rejoin-openbao.md)
   brings it back as a non-voter on an empty store.

2. On the standby, as root:

   ```sh
   scripts/host/promote-openbao.sh
   ```

   It needs no root token and asks nothing. It refuses when a write still finds a leader. It takes
   under a minute, most of it the wait for a leader that does not answer.

   It ends by naming the machine as the leader and only voter, which it has checked.
   `openbao_raft_voters` on that machine stays 1.

A write the lost leader acknowledged in its last moments may be missing: it commits a write on its
own vote, before the standby has it. Reconcile repeats the token renewals. An operator's change made
just before the loss, such as a secret or a new version of the region key, has to be checked on the
promoted machine.

The promoted machine's next reconcile pass, within five minutes, enables its daily snapshot,
`filone-openbao-snapshot.timer`, and takes a first one. It needs `filone-reconcile.timer` running
there.

## When it fails

Running the script again is safe at every point.

- **"OpenBao accepted a write".** A leader is working. Nothing was changed.
- **"OpenBao has not taken peers.json".** OpenBao is sealed or did not start. It stays sealed on a
  file it cannot read, and retries every five seconds, so fixing the file's owner is enough:
  `chown --reference=<control dir>/openbao/raft <control dir>/openbao/raft/peers.json`. A sealed
  OpenBao that reaches the file may instead be unable to reach central for its unseal;
  `docker logs filone-openbao` says which.
- **"does not lead as the only voter".** OpenBao rewrote its configuration from the file and nobody
  leads. `not part of stable configuration` in `docker logs filone-openbao` means OpenBao runs under
  another node id than the one in its configuration, which is `OPENBAO_NODE_ID` in the machine's
  `machine.env`. Correct it there and run the script again.
- **"the host token may not correct autopilot's record".** The machine leads. Run
  `provision-host-token.sh` with the root token, then the script again.
