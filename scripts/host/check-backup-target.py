#!/usr/bin/env python3
"""Check the backup key can write to its target. See filone/scripts/check_backup_target.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.check_backup_target import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
