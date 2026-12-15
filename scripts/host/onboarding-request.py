#!/usr/bin/env python3
"""Print this node's onboarding request. See filone/scripts/onboarding_request.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.onboarding_request import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
