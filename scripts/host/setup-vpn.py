#!/usr/bin/env python3
"""The node's half of the site-to-site VPN. See filone/scripts/setup_vpn.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.setup_vpn import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
