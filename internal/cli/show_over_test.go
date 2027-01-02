// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const radiusServers = "/subscriber-management/aaa/radius/server-groups/server-group"

// `show <view> -over <time>` reads the view twice that far apart and
// prints what each counter rose by: a counter that fell, since what
// counts it started again, and an entry that was not there at the
// first read have none, and a column that is no counter is as it is
// now.
func TestAViewOverATimeShowsWhatItsCountersRoseBy(t *testing.T) {
	f := &fake{later: map[string]string{radiusServers: `[
	 {"name": "rg", "state": {"name": "rg"}, "servers": {"server": [
	   {"address": "10.0.0.5", "state": {"address": "10.0.0.5", "auth-port": 1812, "acct-port": 1813,
	    "counters": {"access-requests": 9, "access-accepts": 7, "access-rejects": 1}}},
	   {"address": "10.0.0.6", "state": {"address": "10.0.0.6", "auth-port": 1812, "acct-port": 1813,
	    "counters": {"access-requests": 1, "timeout-access-requests": 2}}},
	   {"address": "10.0.0.7", "state": {"address": "10.0.0.7", "auth-port": 1812, "acct-port": 1813,
	    "counters": {"access-requests": 5}}}]}}]`}}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "radius", "-over", "10ms")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		rows = append(rows, strings.Fields(line))
	}
	want := [][]string{
		{"rg", "10.0.0.5", "1812", "1813", "-", "5", "4", "0", "-", "-", "-"},
		{"rg", "10.0.0.6", "1812", "1813", "-", "-", "-", "-", "0", "-", "-"},
		{"rg", "10.0.0.7", "1812", "1813", "-", "-", "-", "-", "-", "-", "-"},
	}
	if len(rows) != len(want) {
		t.Fatalf("the rows:\n%s", out)
	}
	for i := range want {
		if strings.Join(rows[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("row %d: %v, want %v", i, rows[i], want[i])
		}
	}

	// The time is one the call's own limit leaves room for.
	for _, over := range []string{"soon", "0s", "-1s", "1h"} {
		if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "radius", "-over", over); code != 2 || !strings.HasPrefix(errw, "osvbng: -over takes a time of up to 30s, as 10s\n") {
			t.Errorf("-over %s: %d %.80q", over, code, errw)
		}
	}
	// A first read the CP refuses, and a wait cut short, end the show
	// with nothing printed.
	f.mu.Lock()
	f.failPath = radiusServers
	f.mu.Unlock()
	if out, errw, code := run(t, context.Background(), "-addr", addr, "show", "radius", "-over", "10ms"); code != 1 || out != "" || !strings.Contains(errw, "the CP is going away") {
		t.Errorf("a refused first read: %d %q %q", code, out, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", radiusServers+"/servers/server"); code != 1 || !strings.Contains(errw, "the CP is going away") {
		t.Errorf("a refused read of a list: %d %q", code, errw)
	}
	f.mu.Lock()
	f.failPath = ""
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if out, errw, code := run(t, ctx, "-addr", addr, "show", "radius", "-over", "20s"); code != 1 || out != "" || !strings.Contains(errw, "deadline exceeded") {
		t.Errorf("a wait cut short: %d %q %q", code, out, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "/system/state[name"); code != 1 || errw == "" {
		t.Errorf("a path that does not parse: %d %q", code, errw)
	}
}

// closedPipe takes nothing.
type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, errors.New("the pipe is closed") }

// A table that cannot be written is the command's error: a show into
// a pipe that closed does not end as if it had printed.
func TestAViewThatCannotBeWrittenFails(t *testing.T) {
	addr := serve(t, &fake{}, nil)
	var errw bytes.Buffer
	if code := Run(context.Background(), loaded(builtinSchema(t)), []string{"-addr", addr, "show", "radius"}, closedPipe{}, &errw); code != 1 || !strings.Contains(errw.String(), "the pipe is closed") {
		t.Fatalf("exit %d: %q", code, errw.String())
	}
}

// `support-capture` is run against the CP the other commands reach:
// the file is written and the command says nothing was sent.
func TestASupportCaptureIsACommandOfTheCLI(t *testing.T) {
	addr := serve(t, &fake{}, nil)
	file := filepath.Join(t.TempDir(), "capture.tar.gz")
	out, errw, code := run(t, context.Background(), "-addr", addr, "support-capture", "-times", "1", file)
	if code != 0 || !strings.Contains(out, "Nothing was sent") {
		t.Fatalf("exit %d: %q %q", code, out, errw)
	}
	if st, err := os.Stat(file); err != nil || st.Size() == 0 || st.Mode().Perm() != 0o600 {
		t.Fatalf("the capture's file: %v %v", st, err)
	}
}
