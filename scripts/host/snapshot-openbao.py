#!/usr/bin/env python3
"""Snapshot OpenBao to the backup target. See filone/scripts/snapshot_openbao.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.snapshot_openbao import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
