package provisionhosttoken

// usage is the script's header comment, which -h prints.
const usage = `Give this node a new host token: the OpenBao token every deploy, reconcile
pass and snapshot runs as, under the filone-host policy.

provision-platform.sh mints one on a new node. Run this by hand, by an
operator in an SSM session, on a node that holds a token from before the
policy covered snapshots (its policy is filone-deploy, and the snapshot job
says so), to rotate the token, or after a restore from a snapshot older than
the token's 72-hour period.

It needs the root token, because writing a policy and minting an orphan token
are both outside what the host token is granted.

Safe to re-run. The new token replaces the old one in /etc/fil-one/bao-token
before the old one is revoked, and the filone-deploy policy is deleted.

Usage:
  scripts/host/provision-host-token.sh
`
