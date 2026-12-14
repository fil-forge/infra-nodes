#!/usr/bin/env python3
"""Bring the platform project to what the checkout says. See filone/scripts/deploy_platform.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.deploy_platform import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
