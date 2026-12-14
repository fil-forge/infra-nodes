#!/usr/bin/env python3
"""Report the import service's certificate expiries. See filone/scripts/report_import_certs.py."""

import sys

sys.dont_write_bytecode = True

from filone.scripts.report_import_certs import main  # noqa: E402
from filone.system import entrypoint  # noqa: E402

entrypoint(main)
