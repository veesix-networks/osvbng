// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Health is read from outside the daemons (ADR 0098 point 6). The
// control plane tells systemd when it is ready, following or leading
// with its configuration applied, so its unit's state is the answer
// (ADR 0108): its management plane is not asked, since a follower
// serves none and a listener with credentials refuses a tool that
// has none. The agent gives no readiness answer of its own yet, so
// the user plane is judged by its processes and the agent's log.
const (
	unitCP = "osvbng-cp.service"
	unitUP = "osvbng-up.service"
)

// attachedLines are what the agent logs once it has attached to VPP
// and put its mirror back (internal/agent, OnDataplaneEpoch): the
// first for a VPP it adopted, the second for one it launched. One of
// them ends every attach. "dataplane epoch started, resyncing" is not
// enough: an agent that adopts a running VPP logs it only when its
// first Hello reached the control plane before it attached, so an
// agent welcomed after attaching never did, and a rollback to it read
// as a failure (tests/56, #851).
var attachedLines = []string{"dataplane adopted, mirror re-applied", "dataplane epoch started"}

// Exec is the real System.
type Exec struct{}

// Run implements System. The child gets no terminal and a
// non-interactive dpkg, so nothing it starts can wait for input.
func (Exec) Run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Environ(), "DEBIAN_FRONTEND=noninteractive", "VPP_INSTALL_SKIP_SYSCTL=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return out.Bytes(), fmt.Errorf("%s did not finish in %s", name, timeout)
	}
	return out.Bytes(), err
}

// pid returns the process id pgrep finds, empty when there is none.
func (u *Updater) pid(ctx context.Context, args ...string) string {
	out, _ := u.Sys.Run(ctx, queryTimeout, "pgrep", args...)
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

func (u *Updater) agentPID(ctx context.Context) string { return u.pid(ctx, "-x", "osvbng-up") }

// vppPID is VPP's process: its main thread names the process
// vpp_main (measured on the VPP 26.06 the agent launches), which no
// shell or pager that merely mentions vpp can match.
func (u *Updater) vppPID(ctx context.Context) string { return u.pid(ctx, "-o", "-x", "vpp_main") }

// resetFailed clears a unit's failed state and its start count before
// the updater starts it on purpose. A release whose daemon exits at
// once is restarted by systemd every RestartSec until the start limit
// (five in ten seconds by default) is reached; the start a rollback
// makes a moment later, with the earlier release's packages back in
// place, fell in the same window and was refused as start-limit-hit,
// leaving the unit failed on a host whose packages were right (#851,
// tests/56's broken release). A start the update asks for after
// changing packages is not part of that loop.
func (u *Updater) resetFailed(ctx context.Context, unit string) error {
	if out, err := u.Sys.Run(ctx, queryTimeout, "systemctl", "reset-failed", unit); err != nil {
		return fmt.Errorf("systemctl reset-failed %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// restartAndCheck performs an update's restarts and waits for each
// daemon it touched to be healthy, the control plane first: a user
// plane that returns finds its control plane there.
func (u *Updater) restartAndCheck(ctx context.Context, r Restart) error {
	if r.CP {
		u.say("restarting the control plane")
		// Stopped, then started without waiting: the unit is activating
		// until the control plane says it is ready, and the wait below
		// is the one with this update's bound. A restart in one command
		// would either wait for that with no bound of ours or, with
		// --no-block, leave a moment where the unit still reads active
		// from the process being replaced.
		if out, err := u.Sys.Run(ctx, restartTimeout, "systemctl", "stop", unitCP); err != nil {
			return fmt.Errorf("stopping %s: %w: %s", unitCP, err, strings.TrimSpace(string(out)))
		}
		if err := u.resetFailed(ctx, unitCP); err != nil {
			return err
		}
		if out, err := u.Sys.Run(ctx, queryTimeout, "systemctl", "start", "--no-block", unitCP); err != nil {
			return fmt.Errorf("starting %s: %w: %s", unitCP, err, strings.TrimSpace(string(out)))
		}
		if err := u.wait(ctx, "the control plane", u.cpHealthy); err != nil {
			return err
		}
	}
	switch {
	case r.Dataplane:
		u.say("restarting the user plane")
		since := u.Now()
		if err := u.resetFailed(ctx, unitUP); err != nil {
			return err
		}
		if out, err := u.Sys.Run(ctx, restartTimeout, "systemctl", "restart", unitUP); err != nil {
			return fmt.Errorf("restarting %s: %w: %s", unitUP, err, strings.TrimSpace(string(out)))
		}
		return u.wait(ctx, "the user plane", func(ctx context.Context) error {
			if u.vppPID(ctx) == "" {
				return errors.New("VPP is not running")
			}
			return u.agentAttached(ctx, since, "")
		})
	case r.Agent:
		u.say("restarting the agent, VPP keeps forwarding")
		agent, vpp := u.agentPID(ctx), u.vppPID(ctx)
		if agent == "" || vpp == "" {
			return errors.New("the agent or VPP is not running: start osvbng-up.service before updating it")
		}
		since := u.Now()
		if out, err := u.Sys.Run(ctx, queryTimeout, "pkill", "-TERM", "-x", "osvbng-up"); err != nil {
			return fmt.Errorf("stopping the agent: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return u.wait(ctx, "the agent", func(ctx context.Context) error {
			// The promise of this kind of update (UPD-7): the same VPP
			// process before and after.
			if now := u.vppPID(ctx); now != vpp {
				return stop{fmt.Errorf("VPP restarted during an agent update (pid %s, now %q)", vpp, now)}
			}
			return u.agentAttached(ctx, since, agent)
		})
	}
	return nil
}

// WaitControlPlane waits for a control plane just started to be
// healthy, for the installer's last step: the same check an update
// makes.
func (u *Updater) WaitControlPlane(ctx context.Context) error {
	return u.wait(ctx, "the control plane", u.cpHealthy)
}

// stop marks a health error that waiting cannot cure.
type stop struct{ error }

// cpHealthy is the unit active: the control plane has said it is
// ready (osvbng-cp.service is Type=notify), which a follower says once
// it votes and a leader once its datastore has converged. A control
// plane that exits at once, or leads and does not converge, leaves
// the unit activating.
func (u *Updater) cpHealthy(ctx context.Context) error {
	if out, err := u.Sys.Run(ctx, queryTimeout, "systemctl", "is-active", unitCP); err != nil {
		return fmt.Errorf("%s is %s, not ready", unitCP, strings.TrimSpace(string(out)))
	}
	return nil
}

// agentAttached is a new agent process (not old, when old is given)
// that has logged a dataplane epoch since the restart.
func (u *Updater) agentAttached(ctx context.Context, since time.Time, old string) error {
	now := u.agentPID(ctx)
	if now == "" || now == old {
		return errors.New("the new agent has not started")
	}
	out, err := u.Sys.Run(ctx, queryTimeout, "journalctl", "-u", unitUP, "-o", "cat", "--since", fmt.Sprintf("@%d", since.Unix()))
	if err != nil {
		return fmt.Errorf("reading the agent's log: %w", err)
	}
	for _, line := range attachedLines {
		if strings.Contains(string(out), line) {
			return nil
		}
	}
	return errors.New("the agent has not attached to the dataplane")
}

// wait polls a health check until it passes, HealthTimeout runs out
// or the check says waiting is pointless.
func (u *Updater) wait(ctx context.Context, what string, check func(context.Context) error) error {
	deadline := u.Now().Add(u.HealthTimeout)
	for {
		err := check(ctx)
		if err == nil {
			u.say("%s is healthy", what)
			return nil
		}
		var s stop
		if errors.As(err, &s) {
			return s.error
		}
		if !u.Now().Before(deadline) {
			return fmt.Errorf("%s was not healthy after %s: %w", what, u.HealthTimeout, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u.Sleep(u.HealthPoll)
	}
}
