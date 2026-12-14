#!/usr/bin/env python3
"""Renew the token this node's OpenBao unseals with. See filone/scripts/renew_seal_token.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.renew_seal_token import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
