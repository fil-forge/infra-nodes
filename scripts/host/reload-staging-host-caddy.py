#!/usr/bin/env python3
"""Validate and reload the staging host's Caddy. See filone/scripts/reload_staging_host_caddy.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.reload_staging_host_caddy import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
