#!/usr/bin/env bash
# Print what each Piri's owner wallet holds and needs: its address, whether it
# is registered in the provider registry, its balance, and how much to send it.
#
# Read-only. It reads each address from OpenBao, never a wallet's key, asks the
# chain, and sends nothing. The addresses that need funds are listed last, one
# per line, and on Calibration it says how to claim tFIL for each from the
# faucet.
#
# Run it before onboarding, which onboarding-request.sh does, and whenever a
# Piri stops adding pieces or proving: every PDP transaction a Piri sends is
# paid from its owner wallet, and nothing pages when one runs low.
#
# Env (lib.sh's piri_wallets_report says what each is for). sudo drops the
# caller's environment, so pass them after it:
# `sudo PIRI_WALLET_LOW=3 scripts/host/check-piri-wallets.sh`.
#   PIRI_WALLET_RPC_URL   JSON-RPC endpoint; default Glif's public one for CHAIN_ID
#   PIRI_WALLET_REGISTER  FIL an unregistered Piri needs (default 6)
#   PIRI_WALLET_LOW       FIL under which a registered Piri's wallet is low (default 1)
#   PIRI_WALLET_TOP_UP    FIL a low wallet is topped up to (default 2)
#
# Exits 1 when it could not read some wallet.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

filone_init

bao_is_unsealed || die "OpenBao is sealed; run provision-platform.sh first"

piri_services="$(piri_services)"
# shellcheck disable=SC2206 # one service name per word
piris=($piri_services)

echo "=== Piri owner wallets ($FILONE_NODE) ==="
echo
piri_wallets_report "${piris[@]}"
