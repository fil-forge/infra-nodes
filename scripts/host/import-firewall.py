#!/usr/bin/env python3
"""The import service's nftables table. See filone/scripts/import_firewall.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.import_firewall import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
