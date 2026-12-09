// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hostinstall is `osvbng install` (ADR 0098 point 9): a
// release bundle put on a Debian host as a control plane, a user
// plane or both, by a handful of steps.
//
// v0's installer was a full-screen bash wizard behind `curl | bash`
// that hung at its first prompt, ran every step without a bound, kept
// no log and started again from nothing (v0 #268;
// context/research/packaging-install-update.md). The rules here are
// the reverse of each: prompts are lines read from the terminal the
// command was started on, every step has a timeout and shows that it
// is alive, everything is appended to a log a failure names, and the
// answers and the finished steps are kept in a state file so a rerun
// asks nothing twice and repeats nothing done.
package hostinstall

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Step is one unit of an install: a name the operator sees, a bound,
// and the work. A step must be safe to run again after it failed part
// way, because a rerun starts at the first step not recorded done.
type Step struct {
	Name    string
	Timeout time.Duration
	Run     func(ctx context.Context) error
}

// State is what an install keeps between runs: the answers given and
// the steps finished.
type State struct {
	Answers Answers  `json:"answers"`
	Done    []string `json:"done"`
	// Bundle is the bundle the steps were done from: a rerun with
	// another one starts again.
	Bundle string `json:"bundle"`
}

func (s *State) done(name string) bool {
	for _, d := range s.Done {
		if d == name {
			return true
		}
	}
	return false
}

// LoadState reads a state file; a missing one is an install that has
// not begun.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Save writes the state by rename, so an interrupted write leaves the
// old state or the new and never half of either.
func (s *State) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil { // covskip: a State holds strings and ints only
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Runner runs steps in order with the guarantees above.
type Runner struct {
	Out       io.Writer
	Log       io.Writer
	LogPath   string
	StatePath string
	State     *State
	// Beat is how often a running step prints that it is still
	// running; Now is the clock.
	Beat time.Duration
	Now  func() time.Time
}

// Run runs every step not yet done. It stops at the first failure,
// which names the step, the reason, the log and how to go on.
func (r *Runner) Run(ctx context.Context, steps []Step) error {
	for i, st := range steps {
		label := fmt.Sprintf("[%d/%d] %s", i+1, len(steps), st.Name)
		if r.State.done(st.Name) {
			fmt.Fprintf(r.Out, "%s: done earlier\n", label)
			continue
		}
		fmt.Fprintf(r.Out, "%s ", label)
		fmt.Fprintf(r.Log, "%s step %q begins (limit %s)\n", r.Now().UTC().Format(time.RFC3339), st.Name, st.Timeout)
		err := r.runOne(ctx, st)
		if err != nil {
			fmt.Fprintln(r.Out, "FAILED")
			fmt.Fprintf(r.Log, "%s step %q failed: %v\n", r.Now().UTC().Format(time.RFC3339), st.Name, err)
			return fmt.Errorf("step %q failed: %w\nthe log is %s; run `osvbng install` again to continue from this step", st.Name, err, r.LogPath)
		}
		fmt.Fprintln(r.Out, "ok")
		fmt.Fprintf(r.Log, "%s step %q done\n", r.Now().UTC().Format(time.RFC3339), st.Name)
		r.State.Done = append(r.State.Done, st.Name)
		if err := r.State.Save(r.StatePath); err != nil {
			return fmt.Errorf("recording step %q: %w", st.Name, err)
		}
	}
	return nil
}

// runOne runs a step under its timeout and prints a dot each Beat
// while it runs, so a long step is never a silent screen. A step that
// outlives its limit is abandoned with an error that says so: the
// commands inside carry the same context and are killed with it.
func (r *Runner) runOne(ctx context.Context, st Step) error {
	ctx, cancel := context.WithTimeout(ctx, st.Timeout)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- st.Run(ctx) }()
	beat := time.NewTicker(r.Beat)
	defer beat.Stop()
	// A step that ends in an error at its deadline and one abandoned
	// at it say the same thing: which of the two the select sees
	// first is chance.
	verdict := func(err error) error {
		if err != nil && ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("it did not finish in %s", st.Timeout)
		}
		return err
	}
	for {
		select {
		case err := <-result:
			return verdict(err)
		case <-beat.C:
			fmt.Fprint(r.Out, ".")
		case <-ctx.Done():
			return verdict(ctx.Err())
		}
	}
}

// Prompter asks questions a line at a time. It reads the terminal it
// is given and nothing else, so it works on a serial console and
// cannot be confused with a shell's input the way v0's was.
type Prompter struct {
	In  *bufio.Reader
	Out io.Writer
}

// Ask prints a question with its default and returns the answer, the
// default for an empty line. An answer the check refuses is explained
// and asked again; input that ends is an error, never a loop.
func (p *Prompter) Ask(question, def string, check func(string) error) (string, error) {
	for {
		if def != "" {
			fmt.Fprintf(p.Out, "%s [%s]: ", question, def)
		} else {
			fmt.Fprintf(p.Out, "%s: ", question)
		}
		line, err := p.In.ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("the input ended at %q: answer on a terminal, or give every answer with --answers", question)
		}
		answer := strings.TrimSpace(line)
		if answer == "" {
			answer = def
		}
		if cerr := check(answer); cerr != nil {
			fmt.Fprintf(p.Out, "  %v\n", cerr)
			if err != nil {
				return "", fmt.Errorf("the input ended at %q", question)
			}
			continue
		}
		return answer, nil
	}
}
