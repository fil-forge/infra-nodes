#!/usr/bin/env python3
"""Take a base backup of Postgres. See filone/scripts/backup_postgres.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.backup_postgres import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
