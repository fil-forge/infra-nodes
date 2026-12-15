#!/usr/bin/env python3
"""Wait until restarting the named Piris will not cost a proof. See filone/scripts/pdp_gate.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.pdp_gate import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
