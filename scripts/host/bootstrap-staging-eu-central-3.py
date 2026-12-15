#!/usr/bin/env python3
"""Prepare the staging/eu-central-3 host. See filone/scripts/bootstrap_staging_eu_central_3.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.bootstrap_staging_eu_central_3 import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
