#!/usr/bin/env python3
"""Give this node a new OpenBao host token. See filone/scripts/provision_host_token.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.provision_host_token import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
