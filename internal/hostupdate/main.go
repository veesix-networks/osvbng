// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
)

// Where an installed host keeps things (ADR 0098).
const (
	// DefaultStateDir is under /var/lib and owned by no package, so
	// removing a deb never removes the bundles kept for rollback.
	DefaultStateDir = "/var/lib/osvbng/update"
	// DefaultKeysDir holds release public keys beside the ones built
	// into this binary: a rotated key, or a self-builder's own.
	DefaultKeysDir = "/etc/osvbng/release-keys"
	// DefaultDataFormatFile is the CP's stamp in its data directory,
	// where osvbng-cp.service keeps it.
	DefaultDataFormatFile = "/var/lib/osvbng-cp/FORMAT"
	osRelease             = "/etc/os-release"
)

const usage = `usage: osvbng update <command>   (as root, on a host installed from the packages)
  plan <bundle>                     verify the bundle and say what applying it would change and
                                    restart; changes nothing
  apply [--restart-dataplane] <bundle>
                                    install the bundle's packages, restart what changed and check
                                    it; a failure rolls back by itself. An update that restarts
                                    the user plane stops forwarding and needs --restart-dataplane
  rollback [--restart-dataplane]    go back to the release before the last update
  status                            the installed versions, the last update, the rollback target
The bundle's signature is the file beside it, <bundle>.sig.
`

// Base reads the distribution name a bundle is matched against from
// os-release text: ID and VERSION_ID joined, "debian13".
func Base(osRelease string) string {
	var id, version string
	for _, line := range strings.Split(osRelease, "\n") {
		k, v, _ := strings.Cut(line, "=")
		v = strings.Trim(v, `"`)
		switch k {
		case "ID":
			id = v
		case "VERSION_ID":
			version = v
		}
	}
	return id + version
}

// Env is the host Main runs on; a test points it at a temporary tree
// and a scripted System.
type Env struct {
	Sys            System
	StateDir       string
	KeysDir        string
	DataFormatFile string
	OSRelease      string
	Now            func() time.Time
	Sleep          func(time.Duration)
	// Handed is set in the command a handoff started, which never
	// hands off again.
	Handed bool
	// Exec replaces this process with another command, as execve does.
	Exec func(path string, argv, env []string) error
	// Running and Check are the Updater's (config.go).
	Running func(context.Context) ([]byte, error)
	Check   func([]byte) error
}

// HandoffEnv marks the command a handoff started (ADR 0126 point 8).
const HandoffEnv = "OSVBNG_UPDATE_HANDED_OFF"

// Host is the real Env.
func Host() Env {
	return Env{Sys: Exec{}, StateDir: DefaultStateDir, KeysDir: DefaultKeysDir,
		DataFormatFile: DefaultDataFormatFile, OSRelease: osRelease, Now: time.Now, Sleep: time.Sleep,
		Handed: os.Getenv(HandoffEnv) != "", Exec: syscall.Exec,
		Running: RunningConfig(cpEnv), Check: CheckConfig}
}

// Main is `osvbng update`.
func Main(ctx context.Context, env Env, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("osvbng update "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	restart := fs.Bool("restart-dataplane", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	want := map[string]int{"plan": 1, "apply": 1, "rollback": 0, "status": 0}
	n, ok := want[args[0]]
	if !ok || fs.NArg() != n {
		fmt.Fprint(stderr, usage)
		return 2
	}
	keys, err := bundle.KeysIn(env.KeysDir)
	if err != nil {
		fmt.Fprintln(stderr, "osvbng update:", err)
		return 1
	}
	rel, _ := os.ReadFile(env.OSRelease)
	u := &Updater{Sys: env.Sys, StateDir: env.StateDir, Keys: append(bundle.ReleaseKeys(), keys...),
		Base: Base(string(rel)), Arch: runtime.GOARCH, DataFormatFile: env.DataFormatFile,
		HealthTimeout: 60 * time.Second, HealthPoll: time.Second, Out: stdout,
		Now: env.Now, Sleep: env.Sleep, Running: env.Running, Check: env.Check}
	if (args[0] == "plan" || args[0] == "apply") && !env.Handed {
		cmd, err := u.Handoff(ctx, fs.Arg(0))
		if err != nil {
			fmt.Fprintln(stderr, "osvbng update:", err)
			return 1
		}
		if cmd != "" {
			err = env.Exec(cmd, append([]string{cmd, "update"}, args...), append(os.Environ(), HandoffEnv+"=1"))
			// Exec returns only when it failed.
			fmt.Fprintln(stderr, "osvbng update: starting the bundle's own update command:", err)
			return 1
		}
	}
	switch args[0] {
	case "plan":
		var p *Plan
		if p, err = u.Plan(ctx, fs.Arg(0)); err == nil {
			printPlan(stdout, p)
			if p.Refused != "" {
				err = configError(p)
			}
		}
	case "apply":
		err = u.Apply(ctx, fs.Arg(0), *restart)
	case "rollback":
		err = u.Rollback(ctx, *restart)
	case "status":
		var s *Status
		if s, err = u.Status(ctx); err == nil {
			printStatus(stdout, s)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "osvbng update:", err)
		if errors.Is(err, ErrDataplaneRestart) {
			return 3
		}
		return 1
	}
	return 0
}

func printPlan(w io.Writer, p *Plan) {
	if p.empty() {
		fmt.Fprintf(w, "osvbng %s is already installed, nothing to do\n", p.To)
		return
	}
	fmt.Fprintf(w, "osvbng %s over %s\n", p.To, p.From)
	for _, c := range p.Changes {
		from := c.From
		if from == "" {
			from = "not installed"
		}
		fmt.Fprintf(w, "  %-18s %s, was %s\n", c.Name, c.To, from)
	}
	for _, name := range p.Removes {
		fmt.Fprintf(w, "  %-18s removed, no longer needed\n", name)
	}
	switch {
	case p.Restart.Dataplane:
		fmt.Fprintln(w, "restarts the user plane: forwarding stops until VPP is back and the control plane has")
		fmt.Fprintln(w, "given it its sessions again. Needs --restart-dataplane.")
	case p.Restart.Agent:
		fmt.Fprintln(w, "restarts the agent: VPP keeps forwarding, subscribers stay up")
	}
	if p.Restart.CP {
		fmt.Fprintln(w, "restarts the control plane: the user plane keeps forwarding, new sessions wait for it")
	}
	if p.Restart == (Restart{}) {
		fmt.Fprintln(w, "restarts nothing")
	}
	for _, d := range p.Drift {
		fmt.Fprintln(w, "changed on this host since it was installed:", d)
	}
	if p.Unchecked != "" {
		fmt.Fprintf(w, "the running configuration was not held to osvbng %s, the control plane did not give it: %s\n", p.To, p.Unchecked)
		fmt.Fprintln(w, "`osvbng update apply` checks it before it installs anything")
	}
	if p.Refused != "" {
		fmt.Fprintf(w, "osvbng %s refuses the running configuration:\n", p.To)
		for _, line := range strings.Split(p.Refused, "\n") {
			fmt.Fprintln(w, " ", line)
		}
	}
}

func printStatus(w io.Writer, s *Status) {
	for _, n := range s.Names() {
		fmt.Fprintf(w, "%-18s %s\n", n, s.Installed[n])
	}
	if j := s.Journal; j == nil {
		fmt.Fprintln(w, "last update: none")
	} else {
		fmt.Fprintf(w, "last update: %s to %s, %s, started %s\n", j.From, j.To, j.Phase, j.Started.Format(time.RFC3339))
		if j.Reason != "" {
			fmt.Fprintln(w, "  reason:", j.Reason)
		}
		if j.PostHook != "" {
			fmt.Fprintln(w, "  post hook failed:", j.PostHook)
		}
	}
	if s.Rollback == "" {
		fmt.Fprintln(w, "rollback: no earlier bundle is kept")
	} else {
		fmt.Fprintln(w, "rollback: to osvbng", s.Rollback)
	}
}
