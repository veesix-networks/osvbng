#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Builds a configuration through the CLI as a network engineer would,
a command at a time, and fails when the CLI or the control plane does
not behave as that engineer may expect.

  engineer.py <cp container> <walk file> [--seed N]

A walk file is the commands of one guide in the order an engineer
would type them, in steps: a comment line names a step, the lines
under it are its commands (`set <words> <value>`), a blank line ends
it. Each step is a change that commits on its own.

With no seed every step is typed and committed in order. With a seed
the same walk is typed with the detours a person makes, chosen by the
seed so that a failing run can be had again:

  a mistyped word     refused, with what the node does take
  a value of the      refused, by the CLI or by the control plane
  wrong type
  a wrong value,      set, seen in the diff, removed and set again
  noticed
  ?                   asked part way down a command, answered
  looking around      show and diff while a candidate is open
  a discard           the step thrown away and typed again
  the next step       committed ahead of the one it depends on:
  first               refused with the candidate kept, or accepted
  commits             some steps committed alone, some together

After every detour that must change nothing, the candidate's diff is
what it was. The transcript goes to standard output; the exit code is
1 with the reason on the last line when an expectation did not hold.
"""

import argparse
import random
import re
import subprocess
import sys


class Wrong(Exception):
    pass


class Engineer:
    def __init__(self, cp):
        self.cp = cp

    def run(self, *args):
        r = subprocess.run(["docker", "exec", self.cp, "/usr/bin/osvbng", *args], capture_output=True, text=True)
        out = (r.stdout + r.stderr).strip()
        print(f"$ osvbng {' '.join(args)}")
        if out:
            print(out)
        return r.returncode, out

    def ok(self, *args):
        rc, out = self.run(*args)
        if rc != 0:
            raise Wrong(f"`osvbng {' '.join(args)}` was refused: {out}")
        return out

    def refused(self, *args, saying=None):
        rc, out = self.run(*args)
        if rc == 0:
            raise Wrong(f"`osvbng {' '.join(args)}` was accepted")
        if saying and saying not in out:
            raise Wrong(f"`osvbng {' '.join(args)}` was refused without saying {saying!r}: {out}")
        return out


def read_walk(path):
    steps, name, commands = [], None, []
    for line in open(path).read().splitlines() + [""]:
        line = line.strip()
        if line.startswith("#"):
            name = line.lstrip("# ")
        elif line:
            commands.append(line.split())
        elif commands:
            steps.append((name or f"step {len(steps) + 1}", commands))
            name, commands = None, []
    return steps


IPV4 = re.compile(r"^(\d+)\.(\d+)\.(\d+)\.(\d+)(/\d+)?$")


def wrong_type(value):
    """A value the leaf's type cannot take, or None when this value
    gives no such mistake to make."""
    if value.isdigit():
        return value + "x"
    if value in ("true", "false"):
        return "maybe"
    m = IPV4.match(value)
    if m:
        return f"999.{m.group(2)}.{m.group(3)}.{m.group(4)}{m.group(5) or ''}"
    return None


def wrong_value(value):
    """Another value of the same type, the slip of one digit."""
    m = IPV4.match(value)
    if not m:
        return None
    last = int(m.group(4))
    return f"{m.group(1)}.{m.group(2)}.{m.group(3)}.{last + 1 if last < 250 else last - 1}{m.group(5) or ''}"


def mistype(word):
    return word[:1] + word[2:] if len(word) > 3 else word + "x"


class Walk:
    def __init__(self, engineer, steps, rng):
        self.e, self.steps, self.rng = engineer, steps, rng
        self.open = False

    def configure(self):
        if not self.open:
            self.e.ok("configure")
            self.open = True

    def commit(self, message):
        # The box runs already, so a guide's launch settings wait for a
        # restart, which the commit is told it knows.
        out = self.e.ok("commit", "-m", message, "-acknowledge", "dataplane-restart")
        if not re.match(r"^(committed generation \d+|nothing to commit)", out):
            raise Wrong(f"commit answered: {out}")
        self.open = False

    def unchanged(self, before, what):
        after = self.e.ok("diff")
        if after != before:
            raise Wrong(f"{what} changed the candidate:\n{before}\n--- became ---\n{after}")

    def type_step(self, commands, detours=True):
        for command in commands:
            if detours and self.rng is not None:
                self.detour(command)
            self.e.ok(*command)

    def is_name(self, verb, before, word):
        """Whether the word is a name the node offers, which ? says,
        and not the key of a list entry, which may be anything."""
        rc, out = self.e.run(verb, *before, "?")
        return rc == 0 and any(line.split()[:1] == [word] for line in out.splitlines())

    def detour(self, command):
        verb, words = command[0], command[1:]
        has_value = verb == "set" and len(words) > 1 and not words[-1].startswith("{")
        value = words[-1] if has_value else None
        roll = self.rng.random()
        if roll < 0.08 and has_value and self.is_name(verb, words[:-2], words[-2]):
            before = self.e.ok("diff")
            bad = words[:-2] + [mistype(words[-2]), value]
            self.e.refused(verb, *bad, saying="has no")
            self.unchanged(before, "a mistyped word")
        elif roll < 0.16 and has_value and wrong_type(value):
            before = self.e.ok("diff")
            self.e.refused(verb, *words[:-1], wrong_type(value))
            self.unchanged(before, "a value of the wrong type")
        elif roll < 0.26 and has_value and wrong_value(value):
            slip = wrong_value(value)
            self.e.ok(verb, *words[:-1], slip)
            self.e.ok("diff")
            # A leaf that holds several values keeps the wrong one
            # until it is removed by its value; a leaf of one value
            # says it takes none, and the right value replaces it.
            rc, out = self.e.run("delete", *words[:-1], slip)
            if rc != 0 and "takes no value" not in out:
                raise Wrong(f"removing the wrong value was refused: {out}")
        elif roll < 0.38:
            cut = self.rng.randint(1, max(1, len(words) - (1 if has_value else 0)))
            # Asked between the keys of a list that has two, the answer
            # is what the entry is named by, as a refusal.
            rc, out = self.e.run(verb, *words[:cut], "?")
            if not out or (rc != 0 and "is named by" not in out):
                raise Wrong(f"? after {' '.join(words[:cut])} answered: {out}")
        elif roll < 0.46:
            self.e.ok("diff")
            self.e.ok("show", "user-planes")
            self.e.ok("show", "components")

    def plain(self):
        for name, commands in self.steps:
            self.configure()
            self.type_step(commands, detours=False)
            self.commit(name)

    def seeded(self):
        i, pending = 0, []
        while i < len(self.steps):
            name, commands = self.steps[i]
            clean = not self.open
            # The next step first, on a clean candidate: what it needs
            # is not there yet, so the commit is refused and the
            # candidate kept, or the control plane has no objection.
            if clean and i + 1 < len(self.steps) and self.rng.random() < 0.15:
                later_name, later = self.steps[i + 1]
                self.configure()
                self.type_step(later, detours=False)
                rc, out = self.e.run("commit", "-m", later_name + ", ahead of its turn")
                if rc == 0:
                    self.open = False
                    self.configure()
                else:
                    held = self.e.ok("diff")
                    if "no changes" in held or not held:
                        raise Wrong(f"a refused commit dropped the candidate: {out}")
                self.type_step(commands)
                self.commit(name + ", and the step typed before it")
                i += 2
                continue
            self.configure()
            self.type_step(commands)
            # The step thrown away and typed again.
            if clean and self.rng.random() < 0.12:
                self.e.ok("discard")
                self.open = False
                self.e.refused("diff", saying="no candidate")
                self.configure()
                self.type_step(commands, detours=False)
            pending.append(name)
            if self.rng.random() < 0.5 or i == len(self.steps) - 1:
                self.commit("; ".join(pending))
                pending = []
            i += 1
        if self.open:
            self.commit("; ".join(pending) or "the rest")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("cp")
    p.add_argument("walk")
    p.add_argument("--seed", type=int)
    a = p.parse_args()
    steps = read_walk(a.walk)
    walk = Walk(Engineer(a.cp), steps, random.Random(a.seed) if a.seed is not None else None)
    print(f"# {a.walk}: {len(steps)} steps, seed {a.seed}")
    try:
        walk.e.run("discard")
        walk.plain() if a.seed is None else walk.seeded()
    except Wrong as wrong:
        print(f"WRONG (seed {a.seed}): {wrong}")
        sys.exit(1)


if __name__ == "__main__":
    main()
