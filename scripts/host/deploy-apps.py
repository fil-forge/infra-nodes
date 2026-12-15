#!/usr/bin/env python3
"""Deploy the apps project. See filone/scripts/deploy_apps.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.deploy_apps import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
