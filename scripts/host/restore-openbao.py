#!/usr/bin/env python3
"""Restore this node's OpenBao from a raft snapshot. See filone/scripts/restore_openbao.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.restore_openbao import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
