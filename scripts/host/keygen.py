#!/usr/bin/env python3
"""Generate this node's identities, wallet and passwords. See filone/scripts/keygen.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.keygen import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
