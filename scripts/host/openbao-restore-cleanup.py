#!/usr/bin/env python3
"""Clean up after an OpenBao restore. See filone/scripts/openbao_restore_cleanup.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.openbao_restore_cleanup import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
