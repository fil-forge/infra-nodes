# Rotate a machine's OpenBao peer certificate

Each machine on a node's OpenBao peer link serves a self-signed certificate on port 8210. Its peers
pin the copy committed as `nodes/<node>/machines/<letter>/openbao.crt`.
[The machines record](../decisions/2026-12-machines-of-a-node.md#the-openbao-peer-link) describes
the link.

Rotate when:

- `openbao_peer_tls_not_after_timestamp_seconds` says the certificate expires within 30 days. It is
  valid for two years.
- the machine's key may have leaked.

A machine whose address changes needs a new certificate too, but also a new Raft address and new
firewall peers: remove it and add it again, as [Add a machine to a node](add-machine-to-node.md)
describes.

The rotation carries two pins in the committed file, so that at every moment each peer trusts the
certificate the machine serves.

1. On the machine, generate the new key and certificate:

   ```sh
   scripts/host/openbao-peer-cert.sh init --replace
   ```

   It replaces the files in `openbao-tls/` on the control volume. The running OpenBao keeps serving
   the old certificate until it restarts.

   A machine that publishes Postgres to its peers serves the same certificate there, from a copy.
   Its next reconcile pass copies the new one and reloads Postgres, which serves it at once. Until
   step 2 has reached the peers, a standby that reconnects is refused; it retries every five
   seconds and streams again once its pins arrive. Do step 2 without delay.

2. Commit both certificates in `openbao.crt`, the new one first and the old one after it, and merge.
   Within five minutes every peer reconciles, and its `peers.crt` trusts both. On each peer, check
   that its checkout has the merge and that reconcile wrote the new pins since:

   ```sh
   git -C "$(. /etc/fil-one/node.conf; echo "$FILONE_CHECKOUT")" merge-base --is-ancestor <merge commit> HEAD && echo merged
   journalctl -u filone-reconcile.service --since '<merge time>' | grep 'peer pins written'
   ```

   `openbao_peer_pin_match` cannot show this step: the machine still serves the old certificate,
   which both pins accept, so it reads 1 before and after.

3. Restart the machine's OpenBao, so it serves the new certificate:

   ```sh
   docker restart filone-openbao
   ```

   On the leader this pauses the node's OpenBao for 15 to 30 seconds, until it is active again.
   Restart a standby first where both are due.

4. Commit `openbao.crt` with the new certificate alone, and merge. The old one is no longer
   trusted anywhere.

## What the pin alert means

`openbao_peer_pin_match{peer="<letter>"} == 0` on a machine means that machine cannot verify the
peer's listener against the committed pin. One of these holds:

- **The peer is down, or its firewall drops this machine.** Nothing answered within ten seconds.
  On the peer, check `docker ps` and `scripts/host/openbao-firewall.sh status`.
- **The peer serves a certificate that is not committed.** A rotation's step 1 ran without step 2.
  Commit the certificate the peer serves.
- **The peer has no committed certificate yet, or has not joined.** A machine added to `machines/`
  reports 0 until its certificate is committed and its OpenBao serves port 8210, from the join on.

Replication between machines already joined goes on, on OpenBao's own cluster certificates. A join,
and a client a standby redirects to the peer, fail until the pin matches again.
