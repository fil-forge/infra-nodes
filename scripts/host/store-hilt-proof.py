#!/usr/bin/env python3
"""Store hilt's delegation to this node's Ingot. See filone/scripts/store_hilt_proof.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.store_hilt_proof import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
