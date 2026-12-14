#!/usr/bin/env python3
"""Start the apps on a new node for the first time. See filone/scripts/provision_apps.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.provision_apps import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
