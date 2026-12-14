#!/usr/bin/env python3
"""Deploy the import service. See filone/scripts/deploy_import.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.deploy_import import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
