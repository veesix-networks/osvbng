#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Prints the configuration a guide under docs/guides prints, so a
guide's suite commits what an operator would copy from the page and
nothing kept beside it: a guide and its suite cannot drift apart.

  guide.py config docs/guides/ipoe.md

And the running configuration of a lab's CP in a form two reads of it
can be compared in, for the suites that build a guide's configuration
another way and must end where the guide does.

  guide.py running clab-osvbng-guide-ipoe-cp
"""

import json
import os
import re
import subprocess
import sys


def config(page):
    blocks = re.findall(r"```json\n(.*?)```", open(page).read(), re.S)
    if len(blocks) != 1:
        sys.exit(f"{page}: {len(blocks)} json blocks, a guide prints one configuration")
    json.loads(blocks[0])
    return blocks[0]


def canonical(value):
    """A configuration with nothing left to chance in its order: object
    members sorted, and a list's entries, which the datastore keeps in
    the order they were made, sorted too. A leaf that holds several
    values keeps their order, which is the operator's."""
    if isinstance(value, dict):
        return {k: canonical(value[k]) for k in sorted(value)}
    if isinstance(value, list):
        items = [canonical(v) for v in value]
        if items and all(isinstance(v, dict) for v in items):
            items.sort(key=lambda v: json.dumps(v, sort_keys=True))
        return items
    return value


def running(cp):
    """The running configuration as the CP gives it to a gNMI Get of
    its root, canonical, one member to a line."""
    here = os.path.dirname(os.path.abspath(__file__))
    out = subprocess.run([os.path.join(here, "gnmi-get.sh"), cp, "/", "config"], capture_output=True, text=True, check=True).stdout
    tree = {}
    for notification in json.loads(out):
        for update in notification.get("updates", []):
            for value in update["values"].values():
                tree.update(value)
    return json.dumps(canonical(tree), indent=1)


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "config":
        sys.stdout.write(config(sys.argv[2]))
    elif len(sys.argv) == 3 and sys.argv[1] == "running":
        print(running(sys.argv[2]))
    else:
        sys.exit(__doc__)
