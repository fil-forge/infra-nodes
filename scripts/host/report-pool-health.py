#!/usr/bin/env python3
"""Report the ZFS pools' scrub results and errors. See filone/scripts/report_pool_health.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.report_pool_health import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
