#!/usr/bin/env python3
"""Bring a new node's platform up for the first time. See filone/scripts/provision_platform.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.provision_platform import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
