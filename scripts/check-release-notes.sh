#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Holds release-notes/<version>.md to the form CONTRIBUTING.md gives it
# (Release notes): headings and one-line bullets, a line at most
# fifteen words, at most twelve lines beside those an operator must act
# on, plain characters. The Changelog page shows these files
# in place of the generated entries (docs/hooks/changelog.py), so a line
# nobody can read in a few seconds is what an operator gets.
#
#   scripts/check-release-notes.sh             every file's form
#   scripts/check-release-notes.sh <version>   and that this version has one
#
# The release cycle asks for the version it is about to test
# (scripts/release-cycle.sh). 1.0.0 introduced the product in prose and
# is left as it was published, and 1.1.0, months of work in forty six
# lines, keeps its length.

set -euo pipefail
cd "$(dirname "$0")/.."

max=15
most=12
bad=0

if [ -n "${1:-}" ] && [ ! -s "release-notes/$1.md" ]; then
  echo "release-notes/$1.md is missing: the release has no notes (CONTRIBUTING.md, Release notes)" >&2
  bad=1
fi

for file in release-notes/*.md; do
  [ "$file" = release-notes/1.0.0.md ] && continue
  # A link counts as the words it shows, code as the words in it.
  limit=$most
  [ "$file" = release-notes/1.1.0.md ] && limit=0
  awk -v file="$file" -v max="$max" -v most="$limit" '
    function fail(why) { printf "%s:%d: %s: %s\n", file, NR, why, $0; bad = 1 }
    /^$/ { next }
    /^### [A-Z]/ {
      act = $0 == "### Before you update"
      if (most && !act && $0 != "### What is new") fail("a heading other than Before you update and What is new")
      next
    }
    !/^- / { fail("neither a heading nor a one-line bullet"); next }
    {
      lines++
      if (!act) told++
      text = substr($0, 3)
      while (match(text, /\]\([^)]*\)/)) text = substr(text, 1, RSTART - 1) substr(text, RSTART + RLENGTH)
      n = split(text, words, /[ \t]+/)
      if (n > max) fail(n " words, at most " max)
      if (text ~ /\.$/) fail("ends in a full stop")
    }
    END {
      if (!lines) { print file ": no notes in it"; bad = 1 }
      if (most && told > most) { print file ": " told " lines, at most " most " beside what must be acted on"; bad = 1 }
      exit bad
    }
  ' "$file" >&2 || bad=1
  if LC_ALL=C grep -nP '[^\x00-\x7F]' "$file" >&2; then
    echo "$file: only plain ASCII, no dashes, arrows or emoji" >&2
    bad=1
  fi
done

[ "$bad" = 0 ] || exit 1
echo "release-notes: every file is in form"
