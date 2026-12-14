#!/usr/bin/env python3
"""Simulate a lost OpenBao store for a drill. See filone/scripts/simulate_openbao_loss.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.simulate_openbao_loss import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
