#!/usr/bin/env python3
"""Install the tools pinned in node.env. See filone/scripts/install_tools.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.install_tools import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
