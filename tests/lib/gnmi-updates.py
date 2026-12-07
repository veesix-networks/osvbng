#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Lists the leaf updates a gnmic subscribe wrote (gnmi-watch.sh), one
# per line as "<timestamp> <path> <json value>", and every delete as
# "<timestamp> <path> <deleted>". gnmic prints one JSON object per
# message, pretty printed, so the file is decoded object by object.
#
#   gnmi-updates.py <file>

import json
import sys


def main():
    data = open(sys.argv[1]).read()
    dec = json.JSONDecoder()
    i = 0
    n = len(data)
    while i < n:
        while i < n and data[i].isspace():
            i += 1
        if i >= n:
            break
        try:
            obj, end = dec.raw_decode(data, i)
        except json.JSONDecodeError:
            # The stop cut gnmic mid-object: what it had written whole
            # is the record, the tail is not.
            break
        i = end
        ts = obj.get("timestamp", 0)
        for upd in obj.get("updates", []) or []:
            values = upd.get("values") or {}
            # The update's own Path carries the list keys
            # ("member[user-plane=up-lab-2]"); the keys of values do
            # not. One value per update is gnmic's shape for a leaf.
            keyed = upd.get("Path") if len(values) == 1 else None
            for path, value in values.items():
                print(f"{ts} {keyed or path} {json.dumps(value)}")
        for path in obj.get("deletes", []) or []:
            print(f"{ts} {path} <deleted>")


if __name__ == "__main__":
    main()
