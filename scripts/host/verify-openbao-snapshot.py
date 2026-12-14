#!/usr/bin/env python3
"""Verify an OpenBao snapshot against this node. See filone/scripts/verify_openbao_snapshot.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.verify_openbao_snapshot import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
