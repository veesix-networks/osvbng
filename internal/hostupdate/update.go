// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hostupdate applies a release bundle to a host installed
// from the debs (ADR 0098 points 5 to 7): `osvbng update plan`, the
// dry run; `apply`; `rollback`; `status`. It runs as root on the box
// and talks to dpkg and systemd, never to the CP's management plane.
//
// What it keeps from v0's upgrade runner (pkg/upgrade on the v0
// branch): the signature is verified before anything else, the dry
// run does everything short of change, a journal makes an interrupted
// apply visible and refuses to stack another on it, a failed health
// check rolls back by itself, and every command has a timeout. What
// it does not keep: v0 swapped osvbng's own files and could never
// update VPP or FRR; here the unit is a deb, and what restarts follows
// from which packages change.
package hostupdate

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
)

// The packages whose presence is a host's role, and the CLI's own.
// Every other package of a bundle belongs to the user plane: the
// supervisor's package, the VPP debs, FRR's.
const (
	pkgCLI = "osvbng"
	pkgCP  = "osvbng-cp"
	pkgUP  = "osvbng-up"
)

// Restart is what an update does to the running daemons, derived
// from the packages that change (ADR 0098 point 2: package boundaries
// are restart boundaries).
type Restart struct {
	// CP: osvbng-cp changed, the control plane restarts on its data.
	CP bool
	// Agent: osvbng-up changed, the agent is respawned by its
	// supervisor and VPP keeps forwarding (ADR 0022).
	Agent bool
	// Dataplane: the supervisor's package, a VPP deb or an FRR deb
	// changed, the whole user plane restarts and forwarding stops for
	// it. Applied only on the operator's word (ADR 0049).
	Dataplane bool
}

// Change is one package an update installs.
type Change struct {
	Name string
	From string // empty when the package is not installed
	To   string
}

// Plan is the dry run's answer.
type Plan struct {
	From, To string
	Changes  []Change
	Restart  Restart
	// Drift is what `dpkg --verify` reports of the installed packages:
	// packaged files changed on disk since they were installed.
	Drift []string
}

// System is the host as the updater sees it: commands with a timeout.
// The real one is Exec; tests script one.
type System interface {
	// Run runs a command and returns its combined output. A command
	// that exits non-zero, cannot start or outlives the timeout is an
	// error.
	Run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error)
}

// Updater applies bundles to this host.
type Updater struct {
	Sys System
	// StateDir holds the journal, the staging directory and the
	// bundles kept for rollback.
	StateDir string
	// Keys are the release keys this host trusts.
	Keys []ed25519.PublicKey
	// Base and Arch are this host's, compared with the bundle's.
	Base, Arch string
	// DataFormatFile is the stamp the CP writes in its data directory
	// (ADR 0098 point 7); absent reads as format 1.
	DataFormatFile string
	// HealthTimeout bounds the wait for the daemons after a restart,
	// HealthPoll is the time between reads.
	HealthTimeout time.Duration
	HealthPoll    time.Duration
	// Out receives one line per stage.
	Out io.Writer
	// Now and Sleep are the clock, replaced in tests.
	Now   func() time.Time
	Sleep func(time.Duration)
}

// The timeouts of the commands the updater runs. dpkg's covers the
// largest set (the VPP debs) on a slow disk; the rest answer at once
// on a healthy host, and a host where they do not is one the update
// must fail on, not wait for.
const (
	queryTimeout   = 30 * time.Second
	dpkgTimeout    = 10 * time.Minute
	restartTimeout = 2 * time.Minute
	hookTimeout    = 5 * time.Minute
)

// The journal's phases. An apply that ends anywhere but completed or
// rolledBack leaves a host the next apply refuses to touch.
const (
	phaseStarted    = "started"
	phaseInstalled  = "installed"
	phaseCompleted  = "completed"
	phaseRolledBack = "rolled-back"
	phaseFailed     = "rollback-failed"
)

// Journal is the record of the last update, kept in StateDir.
type Journal struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Phase   string    `json:"phase"`
	Started time.Time `json:"started"`
	// Reason is why an apply was rolled back, or why the rollback
	// itself failed.
	Reason string `json:"reason,omitempty"`
	// PostHook is the post hook's failure: the update stands, and the
	// status shows it.
	PostHook string `json:"post_hook,omitempty"`
	// Back is set on an operator's rollback: which kept bundle it was
	// going to ("previous" or "current"), so one that did not finish
	// is tried again toward the same release (rollbackTarget).
	Back string `json:"back,omitempty"`
}

func (u *Updater) journalPath() string          { return filepath.Join(u.StateDir, "journal.json") }
func (u *Updater) keptPath(which string) string { return filepath.Join(u.StateDir, which+".bundle") }

// Kept is where the host keeps the bundle of the release it runs.
func (u *Updater) Kept() string { return u.keptPath("current") }

// ReadJournal returns the last update's record, nil when the host
// was never updated.
func (u *Updater) ReadJournal() (*Journal, error) {
	data, err := os.ReadFile(u.journalPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j := &Journal{}
	if err := json.Unmarshal(data, j); err != nil {
		return nil, fmt.Errorf("%s: %w", u.journalPath(), err)
	}
	return j, nil
}

// writeJournal replaces the journal by rename, so a crash leaves the
// old record or the new one and never half of either.
func (u *Updater) writeJournal(j *Journal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil { // covskip: a Journal holds strings and a time only
		return err
	}
	tmp := u.journalPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, u.journalPath())
}

func (u *Updater) say(format string, args ...any) {
	fmt.Fprintf(u.Out, format+"\n", args...)
}

// installed returns the version of each named package that is
// installed on this host; a package dpkg does not hold is absent.
func (u *Updater) installed(ctx context.Context, names []string) (map[string]string, error) {
	// dpkg-query exits 1 when any name is unknown and still prints the
	// rest, so its output is read whatever its exit.
	args := append([]string{"-W", "-f", `${Package} ${Version} ${db:Status-Status}\n`}, names...)
	out, err := u.Sys.Run(ctx, queryTimeout, "dpkg-query", args...)
	versions := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[2] == "installed" {
			versions[f[0]] = f[1]
		}
	}
	if err != nil && len(versions) == 0 && !strings.Contains(string(out), "no packages found") {
		return nil, fmt.Errorf("dpkg-query: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return versions, nil
}

// stage verifies and unpacks a bundle and works out what applying it
// changes on this host. Nothing outside the staging directory is
// touched.
func (u *Updater) stage(ctx context.Context, path string) (*bundle.Contents, *Plan, error) {
	if err := bundle.Verify(path, u.Keys); err != nil {
		return nil, nil, err
	}
	staging := filepath.Join(u.StateDir, "staging")
	// What an interrupted run left is removed; if it cannot be, Extract
	// refuses the directory it finds in use.
	os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, nil, err
	}
	c, err := bundle.Extract(path, staging)
	if err != nil {
		return nil, nil, err
	}
	m := c.Manifest
	if m.Base != u.Base || m.Arch != u.Arch {
		return nil, nil, fmt.Errorf("the bundle is for %s %s, this host is %s %s", m.Base, m.Arch, u.Base, u.Arch)
	}
	names := make([]string, len(m.Packages))
	for i, p := range m.Packages {
		names[i] = p.Name
	}
	have, err := u.installed(ctx, names)
	if err != nil {
		return nil, nil, err
	}
	cp, up := have[pkgCP] != "", have[pkgUP] != ""
	if !cp && !up {
		return nil, nil, errors.New("neither osvbng-cp nor osvbng-up is installed: this host is installed with `osvbng install`, not updated")
	}
	plan := &Plan{From: have[pkgCLI], To: m.Version}
	var verify []string
	for _, p := range m.Packages {
		// A package is this host's when its role is: the CLI on every
		// host, osvbng-cp on a control plane, everything else on a
		// user plane.
		mine := p.Name == pkgCLI || (p.Name == pkgCP && cp) || (p.Name != pkgCP && p.Name != pkgCLI && up)
		if !mine {
			continue
		}
		if have[p.Name] != "" {
			verify = append(verify, p.Name)
		}
		if have[p.Name] == p.Version {
			continue
		}
		plan.Changes = append(plan.Changes, Change{Name: p.Name, From: have[p.Name], To: p.Version})
		switch p.Name {
		case pkgCLI:
		case pkgCP:
			plan.Restart.CP = true
		case pkgUP:
			plan.Restart.Agent = true
		default:
			plan.Restart.Dataplane = true
		}
	}
	// A user plane restart starts the new agent with it.
	if plan.Restart.Dataplane {
		plan.Restart.Agent = false
	}
	// dpkg --verify exits non-zero when it has something to report;
	// its lines are the report either way.
	out, _ := u.Sys.Run(ctx, queryTimeout, "dpkg", append([]string{"--verify"}, verify...)...)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			plan.Drift = append(plan.Drift, line)
		}
	}
	return c, plan, nil
}

// Plan is the dry run (UPD-3): it verifies and unpacks the bundle and
// reports what an apply would change and restart, and changes
// nothing.
func (u *Updater) Plan(ctx context.Context, path string) (*Plan, error) {
	_, plan, err := u.stage(ctx, path)
	os.RemoveAll(filepath.Join(u.StateDir, "staging"))
	return plan, err
}

// ErrDataplaneRestart is Apply's refusal of an update that restarts
// the user plane without the operator's word.
var ErrDataplaneRestart = errors.New("this update restarts the user plane and forwarding stops while it does: " +
	"run it again with --restart-dataplane, on a member of a resilience group after moving the group away")

// Apply applies the bundle at path. restartDataplane is the
// operator's word that the user plane may restart.
func (u *Updater) Apply(ctx context.Context, path string, restartDataplane bool) error {
	if err := os.MkdirAll(u.StateDir, 0o700); err != nil {
		return err
	}
	if j, err := u.ReadJournal(); err != nil {
		return err
	} else if j != nil && j.Phase != phaseCompleted && j.Phase != phaseRolledBack {
		return fmt.Errorf("the update from %s to %s did not finish (%s): run `osvbng update rollback` first", j.From, j.To, j.Phase)
	}
	u.say("verifying %s", path)
	c, plan, err := u.stage(ctx, path)
	if err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Join(u.StateDir, "staging"))
	if len(plan.Changes) == 0 {
		u.say("osvbng %s is already installed, nothing to do", plan.To)
		return nil
	}
	if plan.Restart.Dataplane && !restartDataplane {
		return ErrDataplaneRestart
	}
	if c.Pre != "" {
		u.say("running the pre hook")
		if out, err := u.Sys.Run(ctx, hookTimeout, c.Pre, plan.From, plan.To); err != nil {
			return fmt.Errorf("the pre hook failed, nothing was changed: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	j := &Journal{From: plan.From, To: plan.To, Phase: phaseStarted, Started: u.Now().UTC()}
	if err := u.writeJournal(j); err != nil {
		return err
	}
	u.say("installing osvbng %s over %s", plan.To, plan.From)
	if err := u.install(ctx, c, plan); err != nil {
		return u.revert(ctx, j, err)
	}
	j.Phase = phaseInstalled
	if err := u.writeJournal(j); err != nil {
		return u.revert(ctx, j, err)
	}
	if err := u.restartAndCheck(ctx, plan.Restart); err != nil {
		return u.revert(ctx, j, err)
	}
	return u.commit(ctx, c, j, path)
}

// install hands this host's changed debs to dpkg in one call, so dpkg
// orders them by their dependencies. The units a stock VPP or FRR
// package would start are masked first (ADR 0098 point 2), and the
// operator's files under /etc are kept.
func (u *Updater) install(ctx context.Context, c *bundle.Contents, plan *Plan) error {
	if plan.Restart.Dataplane {
		if out, err := u.Sys.Run(ctx, queryTimeout, "systemctl", "mask", "vpp.service", "frr.service"); err != nil {
			return fmt.Errorf("masking vpp.service and frr.service: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	changed := map[string]bool{}
	for _, ch := range plan.Changes {
		changed[ch.Name] = true
	}
	args := []string{"--install", "--force-confold", "--force-downgrade"}
	for _, p := range c.Manifest.Packages {
		if changed[p.Name] {
			args = append(args, c.Deb(p))
		}
	}
	if out, err := u.Sys.Run(ctx, dpkgTimeout, "dpkg", args...); err != nil {
		return fmt.Errorf("dpkg: %w: %s", err, tail(out))
	}
	// The debs carry unit files and no maintainer script that tells
	// systemd: without this a restart runs the unit as it was (seen on
	// the first install VM, "unit file changed on disk").
	if out, err := u.Sys.Run(ctx, queryTimeout, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// tail is the end of a command's output, enough to say why it failed
// without a screen of unpacking lines.
func tail(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	return strings.Join(lines, "\n")
}

// commit ends a successful apply: the bundle is kept for a later
// rollback, the one before it becomes the rollback target, and the
// post hook runs. A post hook that fails does not undo the update;
// the journal carries its failure for the status to show.
func (u *Updater) commit(ctx context.Context, c *bundle.Contents, j *Journal, path string) error {
	if err := u.keep(path); err != nil {
		return u.revert(ctx, j, fmt.Errorf("keeping the bundle for rollback: %w", err))
	}
	j.Phase = phaseCompleted
	if c.Post != "" {
		u.say("running the post hook")
		if out, err := u.Sys.Run(ctx, hookTimeout, c.Post, j.From, j.To); err != nil {
			j.PostHook = fmt.Sprintf("%v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := u.writeJournal(j); err != nil {
		return err
	}
	if j.PostHook != "" {
		return fmt.Errorf("osvbng %s is installed and healthy, and its post hook failed: %s", j.To, j.PostHook)
	}
	u.say("osvbng %s is installed and healthy", j.To)
	return nil
}

// keep copies the applied bundle and its signature into StateDir as
// current, after moving the current one to previous.
func (u *Updater) keep(path string) error {
	cur, prev := u.keptPath("current"), u.keptPath("previous")
	if same, _ := filepath.Abs(path); same == cur {
		return nil
	}
	for _, suffix := range []string{"", bundle.SigSuffix} {
		if err := os.Rename(cur+suffix, prev+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := copyFile(path+suffix, cur+suffix); err != nil {
			return err
		}
	}
	return nil
}

// KeepInstalled records the bundle a host was installed from as its
// current one, so the first update has a release to roll back to
// (a host installed by hand has none; context/design/packaging.md).
func (u *Updater) KeepInstalled(path string) error {
	if err := os.MkdirAll(u.StateDir, 0o700); err != nil {
		return err
	}
	return u.keep(path)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// revert is the rollback an apply performs by itself (UPD-5): the
// bundle kept as current is what the host ran before, and its debs go
// back with the restarts that way needs. Without one (the first update
// of a host whose install kept none) the host is left as it is and the
// journal says so.
func (u *Updater) revert(ctx context.Context, j *Journal, cause error) error {
	j.Reason = cause.Error()
	u.say("the update failed: %v", cause)
	cur := u.keptPath("current")
	if _, err := os.Stat(cur); err != nil {
		j.Phase = phaseFailed
		u.writeJournal(j)
		return fmt.Errorf("%w; no earlier bundle is kept on this host to roll back to", cause)
	}
	u.say("rolling back to osvbng %s", j.From)
	if err := u.reinstall(ctx, cur); err != nil {
		j.Phase = phaseFailed
		j.Reason += "; rollback: " + err.Error()
		u.writeJournal(j)
		return fmt.Errorf("%w; the rollback failed too: %v", cause, err)
	}
	j.Phase = phaseRolledBack
	if err := u.writeJournal(j); err != nil {
		return err
	}
	return fmt.Errorf("%w; rolled back to osvbng %s", cause, j.From)
}

// reinstall puts a kept bundle's debs back and restarts what that
// changes: a package the failed update never replaced is not in the
// way back, and its daemon is left alone.
func (u *Updater) reinstall(ctx context.Context, path string) error {
	c, plan, err := u.stage(ctx, path)
	if err != nil {
		return err
	}
	if err := u.dataBack(ctx, c.Manifest); err != nil {
		return err
	}
	if len(plan.Changes) == 0 {
		return nil
	}
	if err := u.install(ctx, c, plan); err != nil {
		return err
	}
	return u.restartAndCheck(ctx, plan.Restart)
}

// dataBack never puts a CP back on data a later format wrote (ADR
// 0098 point 7): when the bundle going back reads an earlier format
// than the stamp on disk, the control plane is stopped and the
// release still installed, which wrote the data, converts it back
// (`osvbng-cp -convert-data-to`). The older packages then go in over
// data they read, and the restart that follows starts the older
// control plane on it. A conversion that fails changes no package:
// the control plane is started again as it was and the way back is
// refused with the reason.
func (u *Updater) dataBack(ctx context.Context, m *bundle.Manifest) error {
	data, err := os.ReadFile(u.DataFormatFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var onDisk int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &onDisk); err != nil {
		return fmt.Errorf("%s: %q is not a format number", u.DataFormatFile, strings.TrimSpace(string(data)))
	}
	if m.DataFormat >= onDisk {
		return nil
	}
	u.say("converting the control plane's data from format %d back to format %d", onDisk, m.DataFormat)
	if out, err := u.Sys.Run(ctx, restartTimeout, "systemctl", "stop", unitCP); err != nil {
		return fmt.Errorf("stopping %s to convert its data: %w: %s", unitCP, err, strings.TrimSpace(string(out)))
	}
	out, err := u.Sys.Run(ctx, hookTimeout, "osvbng-cp", "-data", filepath.Dir(u.DataFormatFile), "-convert-data-to", fmt.Sprint(m.DataFormat))
	if err == nil {
		return nil
	}
	cause := fmt.Errorf("osvbng %s reads the control plane's data in format %d, the data on disk is format %d and it could not be converted back: %w: %s",
		m.Version, m.DataFormat, onDisk, err, strings.TrimSpace(string(out)))
	if out, err := u.Sys.Run(ctx, restartTimeout, "systemctl", "start", unitCP); err != nil {
		return fmt.Errorf("%w; %s was not started again: %v: %s", cause, unitCP, err, strings.TrimSpace(string(out)))
	}
	return cause
}

// rollbackTarget is the kept bundle a rollback installs. After an
// update that finished, or one that rolled itself back, the host runs
// the bundle kept as current and the way back is the one before it.
// An update that stopped half way left the host between two releases,
// and the one it started from is still kept as current. A rollback
// that did not finish goes back to the bundle it was going to: read
// as an update that stopped half way, it would be pointed at the
// release the host already runs, change nothing and say it had.
func (u *Updater) rollbackTarget(j *Journal) string {
	if j != nil && j.Phase != phaseCompleted && j.Phase != phaseRolledBack {
		if j.Back != "" {
			return u.keptPath(j.Back)
		}
		return u.keptPath("current")
	}
	return u.keptPath("previous")
}

// Rollback is the operator's (UPD-4): back to the release before the
// last update, with the user plane restart it needs allowed by the
// same word as an apply's.
func (u *Updater) Rollback(ctx context.Context, restartDataplane bool) error {
	j, err := u.ReadJournal()
	if err != nil {
		return err
	}
	if j == nil {
		return errors.New("this host was never updated: there is nothing to roll back to")
	}
	target := u.rollbackTarget(j)
	if _, err := os.Stat(target); err != nil {
		return errors.New("no earlier bundle is kept on this host to roll back to")
	}
	_, plan, err := u.stage(ctx, target)
	if err != nil {
		return err
	}
	if plan.Restart.Dataplane && !restartDataplane {
		return ErrDataplaneRestart
	}
	u.say("rolling back to osvbng %s", plan.To)
	nj := &Journal{From: plan.From, To: plan.To, Phase: phaseStarted, Started: u.Now().UTC(), Back: "previous"}
	if target == u.keptPath("current") {
		nj.Back = "current"
	}
	if err := u.writeJournal(nj); err != nil {
		return err
	}
	if err := u.reinstall(ctx, target); err != nil {
		nj.Phase, nj.Reason = phaseFailed, err.Error()
		u.writeJournal(nj)
		return err
	}
	if target == u.keptPath("previous") {
		// The two kept bundles change places: a second rollback goes
		// forward again.
		cur, prev, tmp := u.keptPath("current"), u.keptPath("previous"), u.keptPath("swap")
		for _, suffix := range []string{"", bundle.SigSuffix} {
			for _, mv := range [][2]string{{cur, tmp}, {prev, cur}, {tmp, prev}} {
				if err := os.Rename(mv[0]+suffix, mv[1]+suffix); err != nil { // covskip: three renames inside a directory this process just wrote
					return err
				}
			}
		}
	}
	nj.Phase = phaseCompleted
	if err := u.writeJournal(nj); err != nil {
		return err
	}
	u.say("osvbng %s is installed and healthy", plan.To)
	return nil
}

// Status is what `osvbng update status` prints.
type Status struct {
	Installed map[string]string
	Journal   *Journal
	// Rollback is the version a rollback would install, empty when no
	// bundle is kept for one.
	Rollback string
}

// Status reads the installed versions, the last update and the
// rollback target.
func (u *Updater) Status(ctx context.Context) (*Status, error) {
	have, err := u.installed(ctx, []string{pkgCLI, pkgCP, pkgUP, "osvbng-dataplane", "vpp", "frr"})
	if err != nil {
		return nil, err
	}
	j, err := u.ReadJournal()
	if err != nil {
		return nil, err
	}
	s := &Status{Installed: have, Journal: j}
	if c, err := readManifest(u.rollbackTarget(j)); err == nil {
		s.Rollback = c.Version
	}
	return s, nil
}

// readManifest reads a kept bundle's manifest without unpacking its
// debs into the staging directory.
func readManifest(path string) (*bundle.Manifest, error) {
	dir, err := os.MkdirTemp("", "osvbng-manifest-")
	if err != nil { // covskip: the system's temporary directory is writable by root
		return nil, err
	}
	defer os.RemoveAll(dir)
	c, err := bundle.Extract(path, dir)
	if err != nil {
		return nil, err
	}
	return c.Manifest, nil
}

// Names returns the installed packages of a Status in a stable order.
func (s *Status) Names() []string {
	names := make([]string, 0, len(s.Installed))
	for n := range s.Installed {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
