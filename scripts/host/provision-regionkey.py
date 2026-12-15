#!/usr/bin/env python3
"""Provision the region key. See filone/scripts/provision_regionkey.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.provision_regionkey import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
