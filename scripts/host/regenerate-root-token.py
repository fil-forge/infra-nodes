#!/usr/bin/env python3
"""Generate a new OpenBao root token. See filone/scripts/regenerate_root_token.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.regenerate_root_token import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
