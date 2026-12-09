#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Runs one command on a guest's serial console and answers its prompts.

    host-console.py <console socket> <root password> <timeout seconds> \
        <command> [<prompt regexp> <answer>]...

The operator's side of `osvbng install` on a serial line (INS-5): logs
in as root at the getty, types the command, and for each prompt, in
the order given, waits for text matching the regexp and types the
answer and Enter. Nothing is piped to the command: its standard input
is the console. Prints everything the console showed and exits with
the command's exit status, 124 when the timeout ran out first, 125
when a prompt given never appeared before the command ended.
"""

import re
import socket
import sys
import time

# Printed by the shell after the command. The typed line holds "$?",
# so only the shell's own output matches.
DONE = re.compile(r"console-exit=(\d+)\r?\n")


class Console:
    def __init__(self, path, deadline):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect(path)
        self.deadline = deadline
        self.seen = ""
        self.at = 0

    def send(self, text):
        self.sock.sendall(text.encode())

    def read(self):
        left = self.deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError
        self.sock.settimeout(min(left, 1.0))
        try:
            data = self.sock.recv(4096)
        except socket.timeout:
            return
        if not data:
            raise ConnectionError("the console closed")
        self.seen += data.decode(errors="replace")

    def until(self, pattern):
        """Waits for the pattern after everything matched so far."""
        while True:
            m = re.search(pattern, self.seen[self.at:])
            if m:
                self.at += m.end()
                return m
            self.read()


def main():
    path, password, timeout, command = sys.argv[1:5]
    prompts = list(zip(sys.argv[5::2], sys.argv[6::2]))
    con = Console(path, time.monotonic() + float(timeout))
    status = 124
    try:
        # A getty shows its prompt again on Enter; a shell left logged
        # in by an earlier call shows its own.
        con.send("\r")
        m = con.until(r"login: |[#$] $")
        if m.group(0) == "login: ":
            con.send("root\r")
            con.until(r"Password: ")
            con.send(password + "\r")
            con.until(r"[#$] $")
        con.send(command + '; echo "console-exit=$?"\r')
        missing = None
        for pattern, answer in prompts:
            # The command may end before a prompt (a refusal): the
            # status line is then what arrives.
            m = con.until("(?P<prompt>" + pattern + ")|" + DONE.pattern)
            if m.group("prompt") is None:
                missing, status = pattern, int(m.group(m.lastindex))
                break
            con.send(answer + "\r")
        if missing is None:
            status = int(con.until(DONE.pattern).group(1))
        else:
            print("the prompt %r never appeared" % missing, file=sys.stderr)
            status = 125
        con.send("exit\r")
    except TimeoutError:
        print("the console did not get that far in %s s" % timeout, file=sys.stderr)
    finally:
        sys.stdout.write(con.seen.replace("\r", ""))
        sys.stdout.flush()
    sys.exit(status)


if __name__ == "__main__":
    main()
