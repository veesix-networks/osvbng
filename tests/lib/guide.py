#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Prints the configuration a guide under docs/guides prints, so a
guide's suite commits what an operator would copy from the page and
nothing kept beside it: a guide and its suite cannot drift apart.

  guide.py config docs/guides/ipoe.md
"""

import json
import re
import sys


def config(page):
    blocks = re.findall(r"```json\n(.*?)```", open(page).read(), re.S)
    if len(blocks) != 1:
        sys.exit(f"{page}: {len(blocks)} json blocks, a guide prints one configuration")
    json.loads(blocks[0])
    return blocks[0]


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] != "config":
        sys.exit(__doc__)
    sys.stdout.write(config(sys.argv[2]))
