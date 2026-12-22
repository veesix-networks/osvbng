// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
	"github.com/veesix-networks/osvbng/internal/hostupdate"
)

const usage = `usage: osvbng install --bundle <bundle> [--answers <file>]   (as root, on Debian 13)
       osvbng install --bundle <bundle> --packages-only
       osvbng install [--answers <file>]
  Installs the release in the bundle on this host as a control plane, a user plane or both.
  It asks for the node's settings a line at a time; --answers gives them as a JSON file and
  nothing is asked. Every step has a time limit and is logged to /var/log/osvbng/install.log.
  A run that failed or was interrupted is continued by running the same command again.
  The bundle's signature is the file beside it, <bundle>.sig.
  --packages-only installs every package and gives the host no settings: a machine image is
  made that way, and on a host started from one, osvbng install without --bundle asks the
  node's settings and finishes from the bundle the image kept.
`

// Env is the host Main runs on: hostupdate's, with the root every
// path hangs under and where the install's own files go.
type Env struct {
	Update hostupdate.Env
	Root   string
	// StatePath and LogPath are the install's state and log.
	StatePath, LogPath string
}

// HostEnv is the real one.
func HostEnv() Env {
	return Env{Update: hostupdate.Host(), StatePath: "/var/lib/osvbng/install-state.json", LogPath: "/var/log/osvbng/install.log"}
}

// Main is `osvbng install`.
func Main(ctx context.Context, env Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("osvbng install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	bundlePath := fs.String("bundle", "", "")
	answersPath := fs.String("answers", "", "")
	packagesOnly := fs.Bool("packages-only", false, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The packages alone are of a bundle named here and take no
	// answers: the node they are for does not exist yet.
	if fs.NArg() != 0 || (*packagesOnly && (*bundlePath == "" || *answersPath != "")) {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := install(ctx, env, *bundlePath, *answersPath, *packagesOnly, stdin, stdout); err != nil {
		fmt.Fprintln(stderr, "osvbng install:", err)
		return 1
	}
	return 0
}

func install(ctx context.Context, env Env, bundlePath, answersPath string, packagesOnly bool, stdin io.Reader, stdout io.Writer) error {
	state, err := LoadState(env.StatePath)
	if err != nil {
		return err
	}
	abs := state.Bundle
	if bundlePath != "" {
		if abs, err = filepath.Abs(bundlePath); err != nil { // covskip: Abs fails only without a working directory
			return err
		}
	}
	if abs == "" {
		return errors.New("no bundle was named and none is kept from an earlier run: give --bundle <bundle>")
	}
	if state.Bundle != abs {
		// Another release than the one the recorded steps installed:
		// the answers stand, the steps are done again.
		state.Bundle, state.Done = abs, nil
	}
	if packagesOnly {
		// No node yet, so no answers: asked on the host this becomes.
	} else if answersPath != "" {
		data, err := os.ReadFile(answersPath)
		if err != nil {
			return err
		}
		state.Answers = Answers{}
		if err := json.Unmarshal(data, &state.Answers); err != nil {
			return fmt.Errorf("%s: %w", answersPath, err)
		}
	} else if err := askOrStop(ctx, &Prompter{In: bufio.NewReader(stdin), Out: stdout}, &state.Answers, ReadHost(ctx, env.Root, env.Update.Sys)); err != nil {
		return err
	}
	if !packagesOnly {
		if err := state.Answers.Validate(); err != nil {
			return fmt.Errorf("the answers: %w", err)
		}
	}
	if err := state.Save(env.StatePath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(env.LogPath), 0o755); err != nil {
		return err
	}
	log, err := os.OpenFile(env.LogPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	defer log.Close()

	keys, err := bundle.KeysIn(env.Update.KeysDir)
	if err != nil {
		return err
	}
	keys = append(bundle.ReleaseKeys(), keys...)
	rel, _ := os.ReadFile(env.Update.OSRelease)
	up := &hostupdate.Updater{Sys: logged{env.Update.Sys, log}, StateDir: env.Update.StateDir, Keys: keys,
		Base: hostupdate.Base(string(rel)), Arch: runtime.GOARCH, DataFormatFile: env.Update.DataFormatFile,
		HealthTimeout: 60 * time.Second, HealthPoll: time.Second, Out: log, Now: env.Update.Now, Sleep: env.Update.Sleep}
	in := &Installer{Sys: up.Sys, Root: env.Root, Bundle: abs, Keys: keys, Base: up.Base, Arch: up.Arch,
		Updater: up, Answers: &state.Answers, PackagesOnly: packagesOnly}
	r := &Runner{Out: stdout, Log: log, LogPath: env.LogPath, StatePath: env.StatePath, State: state,
		Beat: 5 * time.Second, Now: env.Update.Now}
	if packagesOnly {
		if err := r.Run(ctx, in.Steps()[:2]); err != nil {
			return err
		}
		// What the host this becomes starts from: the packages are
		// done, from the copy the box keeps (the file named here need
		// not travel with the image), and the check is not, since it
		// is the node's ports it checks.
		state.Bundle, state.Done = up.Kept(), []string{stepPackages}
		if err := state.Save(env.StatePath); err != nil { // covskip: the runner wrote the same file a moment ago
			return err
		}
		fmt.Fprintln(stdout, "The packages are installed and nothing is started.")
		fmt.Fprintln(stdout, "On the host this becomes, give it its settings: osvbng install")
		return nil
	}
	if err := r.Run(ctx, in.Steps()); err != nil {
		return err
	}
	a := &state.Answers
	fmt.Fprintln(stdout, "osvbng is installed.")
	if a.hasCP() {
		fmt.Fprintln(stdout, "The control plane is running. Commit a configuration: osvbng configure, osvbng set, osvbng commit.")
	}
	if a.hasUP() {
		// The ports are not asked (ADR 0127 point 6): each is bound to
		// its devices in the user plane's configuration, from the
		// devices it reports. Said here, after every install, the
		// answers file's as much as the wizard's.
		fmt.Fprintln(stdout, "The ports are bound in the configuration, under /user-planes/user-plane/ports/port/config/device;")
		fmt.Fprintln(stdout, "`osvbng show user-planes` lists the devices this user plane could carry them on.")
	}
	switch {
	case a.hasUP() && in.RebootNeeded:
		fmt.Fprintln(stdout, "Reboot this host: the user plane's CPUs and hugepages are on the kernel command line, and it starts at boot.")
	case a.hasUP():
		fmt.Fprintln(stdout, "Then start the user plane: systemctl start osvbng-up")
	}
	return nil
}

// askOrStop asks the questions and gives up when the context ends. A
// read of the terminal cannot be cancelled, and Ctrl-C reaches this
// command as a cancelled context, so without this an install waiting
// at a question could not be interrupted: the read is left behind in
// its goroutine and the process exits under it.
func askOrStop(ctx context.Context, p *Prompter, a *Answers, h Host) error {
	// The questions fill a copy, so an abandoned read never writes
	// the answers the caller goes on to save.
	asked := *a
	done := make(chan error, 1)
	go func() { done <- Ask(p, &asked, h) }()
	select {
	case err := <-done:
		*a = asked
		return err
	case <-ctx.Done():
		fmt.Fprintln(p.Out)
		return errors.New("interrupted at a question; nothing was changed by it, run `osvbng install` again to continue")
	}
}

// logged writes every command and its output to the install's log
// (INS-3) on the way through.
type logged struct {
	sys hostupdate.System
	log io.Writer
}

func (l logged) Run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	fmt.Fprintf(l.log, "+ %s %v\n", name, args)
	out, err := l.sys.Run(ctx, timeout, name, args...)
	l.log.Write(out)
	if err != nil {
		fmt.Fprintf(l.log, "! %v\n", err)
	}
	return out, err
}
