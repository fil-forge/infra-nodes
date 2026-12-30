# Switch over OpenBao

A switchover hands the leadership of the node's OpenBao from the machine that leads to a standby,
which becomes the only Raft voter. It is for a planned move, with both machines up, such as before
maintenance on the leader's machine. [The machines record](../decisions/2026-12-machines-of-a-node.md#moving-the-leader)
says why it works the way it does.

A switchover covers OpenBao alone. Postgres, the apps and the entry point move in steps of their own.

When the leader is lost, [promote the standby's OpenBao](promote-openbao.md) instead.

## Switch over

1. Have the node's root token from 1Password at hand.

2. On the machine whose OpenBao leads, as root, with the letter of the machine to hand over to:

   ```sh
   scripts/host/switchover-openbao.sh b
   ```

   It asks for the root token, and takes about half a minute. Reads and transit operations go on
   throughout, on both machines. Writes fail for a second or two around the step-down.

   It ends by naming the other machine as the leader and only voter, which it has checked. The
   machine that led before replicates the store as a non-voter and needs no rejoin.

For about fifteen seconds in the middle the node has two voters, and `openbao_raft_voters` reads 2.
The alert on it waits ten minutes.

The daily snapshot moves with the leadership: the next reconcile pass on each machine, within five
minutes, enables `filone-openbao-snapshot.timer` on the one that leads now, takes a first snapshot
there, and disables the timer on the other.

## When it fails

Running the script again, on the same machine, is safe at every point: it reads who leads and who
votes, and does only the steps still missing.

- **"does not list" the other machine.** It never joined. `join-openbao.sh` on that machine joins
  it.
- **"autopilot does not report ... as healthy".** The other machine is behind or unreachable.
  Nothing was changed. `bao operator raft autopilot state` on the leader says which.
- **"is still a non-voter".** Autopilot did not apply the change in a minute. Nothing else was
  changed. Run the script again.
- **"refused the step-down".** This machine still leads and the node has two voters. Run the script
  again.
- **"kept the leadership after 3 step-downs".** The other machine did not take the leadership. The
  script made it a non-voter again, so the node is as it was. If the message says the node has two
  voters instead, run the command it names: with two voters the node's OpenBao needs both machines
  for every write.
- **"no machine became active after the step-down"**, or **"neither this machine nor machine ... is
  the active OpenBao"**. Rare, and its cause is not known. The node has two voters and no active
  OpenBao, so every write fails; reads and transit operations go on. `docker logs filone-openbao`
  on each machine says which one is the Raft leader (`entering leader state`, with no later
  `entering follower state`). Restart OpenBao on that machine with `docker restart filone-openbao`,
  then run the script again where it was run. If that machine is lost, the last entry applies.
- **"this machine is still a voter"**. The other machine leads and the node has two voters. Run the
  script again.
- **A machine is lost while the node has two voters.** No write goes through on the machine that is
  left, whether it led or not, and the script cannot finish. [Promote the OpenBao](promote-openbao.md)
  of the machine that is left: it becomes the leader and only voter. The lost machine needs a
  [rejoin](rejoin-openbao.md) before its OpenBao runs again.
