#!/usr/bin/env python3
"""Create the estate's buckets. See filone/scripts/create_estate_buckets.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.create_estate_buckets import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
