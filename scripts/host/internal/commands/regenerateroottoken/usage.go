package regenerateroottoken

// usage is the script's header comment, which -h prints.
const usage = `Generate a new root token for this node's OpenBao from its recovery key, when
no valid root token exists. docs/runbook/replace-openbao-root-token.md says
when to run it.

OpenBao 2.6 serves root generation only to an authenticated caller, so this
runs as the host token, whose filone-host policy allows the attempt. Only the
recovery key completes it. Paste it from 1Password, or from central's copy.

It refuses to run while an attempt it did not start is in progress: whoever
started that attempt chose its one-time password, and a recovery key given to
it would hand them the new root token.

Prints the new root token once. Store it in 1Password and at central, together
with the unchanged recovery key.

Usage:
  scripts/host/regenerate-root-token.sh
`
