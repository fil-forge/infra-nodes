#!/usr/bin/env python3
"""Deploy Bucket Intelligence. See filone/scripts/deploy_rag.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.deploy_rag import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
