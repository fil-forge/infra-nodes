#!/usr/bin/env python3
"""Prepare the prod/us-east-2 host. See filone/scripts/bootstrap_prod_us_east_2.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.bootstrap_prod_us_east_2 import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
