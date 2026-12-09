// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func newRunner(t *testing.T) (*Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	out, log := &bytes.Buffer{}, &bytes.Buffer{}
	dir := t.TempDir()
	return &Runner{Out: out, Log: log, LogPath: filepath.Join(dir, "install.log"),
		StatePath: filepath.Join(dir, "state", "state.json"), State: &State{},
		Beat: time.Hour, Now: time.Now}, out, log
}

func step(name string, ran *[]string, err error) Step {
	return Step{Name: name, Timeout: time.Minute, Run: func(context.Context) error {
		*ran = append(*ran, name)
		return err
	}}
}

// INS-4: a step that failed is where the next run starts; the steps
// before it are not run again.
func TestARerunContinuesAtTheStepThatFailed(t *testing.T) {
	r, out, log := newRunner(t)
	var ran []string
	broken := errors.New("the archive is unreachable")
	err := r.Run(context.Background(), []Step{step("one", &ran, nil), step("two", &ran, broken), step("three", &ran, nil)})
	if err == nil || !strings.Contains(err.Error(), `step "two" failed: the archive is unreachable`) ||
		!strings.Contains(err.Error(), r.LogPath) || !strings.Contains(err.Error(), "again to continue") {
		t.Fatalf("err %v", err)
	}
	if strings.Join(ran, " ") != "one two" {
		t.Fatalf("ran %v", ran)
	}
	if !strings.Contains(out.String(), "[1/3] one ok") || !strings.Contains(out.String(), "[2/3] two FAILED") {
		t.Fatalf("out %q", out)
	}
	if !strings.Contains(log.String(), `step "two" failed: the archive is unreachable`) {
		t.Fatalf("log %q", log)
	}

	// A second process: the state comes from the file.
	st, err := LoadState(r.StatePath)
	if err != nil || len(st.Done) != 1 {
		t.Fatalf("state %+v, %v", st, err)
	}
	r2, out2, _ := newRunner(t)
	r2.State, r2.StatePath = st, r.StatePath
	ran = nil
	if err := r2.Run(context.Background(), []Step{step("one", &ran, nil), step("two", &ran, nil), step("three", &ran, nil)}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ran, " ") != "two three" || !strings.Contains(out2.String(), "[1/3] one: done earlier") {
		t.Fatalf("ran %v, out %q", ran, out2)
	}
}

// INS-1 and INS-2: a step that hangs ends at its limit with an error
// that says so, and printed that it was alive while it ran.
func TestAStepThatHangsEndsAtItsLimit(t *testing.T) {
	r, out, _ := newRunner(t)
	r.Beat = 10 * time.Millisecond
	hang := Step{Name: "hang", Timeout: 80 * time.Millisecond, Run: func(ctx context.Context) error {
		<-make(chan struct{}) // ignores its context: the worst case
		return nil
	}}
	err := r.Run(context.Background(), []Step{hang})
	if err == nil || !strings.Contains(err.Error(), "it did not finish in 80ms") {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(out.String(), "..") {
		t.Fatalf("no progress shown: %q", out)
	}
	// A step that honours its context reports the same limit.
	polite := Step{Name: "polite", Timeout: 30 * time.Millisecond, Run: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	if err := r.Run(context.Background(), []Step{polite}); err == nil || !strings.Contains(err.Error(), "it did not finish in 30ms") {
		t.Fatalf("err %v", err)
	}
}

func TestAnInterruptedInstallStopsAndKeepsItsState(t *testing.T) {
	r, _, _ := newRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	var ran []string
	wait := Step{Name: "wait", Timeout: time.Minute, Run: func(context.Context) error {
		cancel()
		<-make(chan struct{})
		return nil
	}}
	err := r.Run(ctx, []Step{step("one", &ran, nil), wait})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if st, _ := LoadState(r.StatePath); len(st.Done) != 1 || st.Done[0] != "one" {
		t.Fatalf("state %+v", st)
	}
}

func TestStateFilesThatCannotBeUsed(t *testing.T) {
	dir := t.TempDir()
	if st, err := LoadState(filepath.Join(dir, "absent.json")); err != nil || len(st.Done) != 0 {
		t.Fatalf("an absent state: %+v, %v", st, err)
	}
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{"), 0o600)
	if _, err := LoadState(bad); err == nil {
		t.Error("a damaged state file loaded")
	}
	if _, err := LoadState(dir); err == nil {
		t.Error("a directory loaded as a state file")
	}
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	if err := (&State{}).Save(filepath.Join(file, "state.json")); err == nil {
		t.Error("saved under a file")
	}
	os.MkdirAll(filepath.Join(dir, "s.json.tmp", "x"), 0o700)
	if err := (&State{}).Save(filepath.Join(dir, "s.json")); err == nil {
		t.Error("saved over a directory")
	}
	// A step whose result cannot be recorded is an error, not a step
	// silently repeated next time.
	r, _, _ := newRunner(t)
	r.StatePath = filepath.Join(file, "state.json")
	var ran []string
	if err := r.Run(context.Background(), []Step{step("one", &ran, nil)}); err == nil || !strings.Contains(err.Error(), "recording step") {
		t.Fatalf("err %v", err)
	}
}

// openPTY returns the two ends of a pseudo terminal: what a program
// started on a terminal reads and writes, and the side a person (or
// this test) types on.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pty on this host: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(); s.Close() })
	return m, s
}

// expect reads the terminal until it shows the text, or fails after
// two seconds with what it did show.
func expect(t *testing.T, master *os.File, seen *strings.Builder, text string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	buf := make([]byte, 4096)
	for !strings.Contains(seen.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("the terminal never showed %q; it showed %q", text, seen.String())
		}
		master.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, _ := master.Read(buf)
		seen.Write(buf[:n])
	}
}

// INS-5: the prompts work on a terminal, a line at a time: a default
// taken with Enter, a wrong answer explained and asked again.
func TestPromptsOnATerminal(t *testing.T) {
	master, slave := openPTY(t)
	p := &Prompter{In: bufio.NewReader(slave), Out: slave}
	type result struct {
		answers []string
		err     error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		oneOf := func(s string) error {
			if s != "box" && s != "cp" && s != "up" {
				return fmt.Errorf("%q is not box, cp or up", s)
			}
			return nil
		}
		for _, q := range []struct {
			text, def string
			check     func(string) error
		}{{"Role (box, cp, up)", "box", oneOf}, {"Node id", "box-1", func(string) error { return nil }}} {
			a, err := p.Ask(q.text, q.def, q.check)
			if err != nil {
				res.err = err
				break
			}
			res.answers = append(res.answers, a)
		}
		done <- res
	}()
	var seen strings.Builder
	expect(t, master, &seen, "Role (box, cp, up) [box]: ")
	master.WriteString("router\n")
	expect(t, master, &seen, `"router" is not box, cp or up`)
	master.WriteString("up\n")
	expect(t, master, &seen, "Node id [box-1]: ")
	master.WriteString("\n")
	select {
	case res := <-done:
		if res.err != nil || strings.Join(res.answers, ",") != "up,box-1" {
			t.Fatalf("answers %v, %v", res.answers, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the prompts did not finish")
	}
}

// What froze v0's installer: input that is not a terminal and ends.
// Here it is an error at once, with or without a last partial line.
func TestInputThatEndsIsAnErrorNotAWait(t *testing.T) {
	never := func(string) error { return errors.New("no") }
	always := func(string) error { return nil }
	for name, c := range map[string]struct {
		in    string
		check func(string) error
		want  string
	}{
		"nothing to read":               {"", always, "the input ended"},
		"a refused answer then no more": {"x", never, "the input ended"},
	} {
		p := &Prompter{In: bufio.NewReader(strings.NewReader(c.in)), Out: &bytes.Buffer{}}
		if _, err := p.Ask("Role", "", c.check); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A last line without a newline is still an answer.
	p := &Prompter{In: bufio.NewReader(strings.NewReader("cp")), Out: &bytes.Buffer{}}
	if a, err := p.Ask("Role", "", always); err != nil || a != "cp" {
		t.Fatalf("answer %q, %v", a, err)
	}
}
