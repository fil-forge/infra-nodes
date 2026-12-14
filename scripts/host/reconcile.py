#!/usr/bin/env python3
"""Make the node match the ref it tracks. See filone/scripts/reconcile.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.reconcile import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
