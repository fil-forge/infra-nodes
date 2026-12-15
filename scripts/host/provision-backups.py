#!/usr/bin/env python3
"""Store this node's backup key and check it can write. See filone/scripts/provision_backups.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.provision_backups import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
