// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
)

// host is a scripted box: what dpkg holds, which processes run, and
// how each command the updater runs behaves. Its commands change its
// state the way the real ones would, so a test reads the outcome from
// the host and not from the calls.
type host struct {
	t         *testing.T
	installed map[string]string
	agentPID  int
	vppPID    int
	// cpActive is the control plane's unit active: started and ready,
	// as a Type=notify unit is once its process said so.
	cpActive bool
	log      string // the agent's journal
	calls    []string

	// fail names commands that fail ("apt-get install -y", "systemctl
	// restart osvbng-cp.service", ...), by prefix of the call.
	fail map[string]bool
	// unhealthyVersion is an osvbng-cp version that never says it is
	// ready, so its unit stays activating, and an osvbng-up version that never attaches.
	unhealthyVersion string
	// vppDiesOnAgentRestart makes an agent respawn take VPP with it.
	vppDiesOnAgentRestart bool
	drift                 string
	// vppStaysDown makes a user plane restart come back without VPP;
	// agentStuck makes the agent ignore its signal.
	vppStaysDown bool
	agentStuck   bool
	// on runs a function before the nth call (counted from 1) whose
	// text starts with a prefix, "prefix#n": how a test damages the
	// host's files at one moment of an update.
	on    map[string]func()
	count map[string]int
	// baseTooOld makes apt find a dependency the base cannot meet;
	// held is what apt-mark last held.
	baseTooOld bool
	held       []string
	// cpStartLimited is the control plane's unit at systemd's start
	// limit: a start is refused until reset-failed.
	cpStartLimited bool
	// adoptedVPP is the VPP the agent last attached to.
	adoptedVPP int
	// configRefused is what a release's `osvbng-cp -check-config`
	// says of a running configuration it cannot load, empty when it
	// loads; noCheckFlag is a release too old to have the flag.
	configRefused string
	noCheckFlag   bool
	// checkedWhileActive is set when the check ran with the control
	// plane up, which a pair's journal store would refuse.
	checkedWhileActive bool
}

func (h *host) Run(_ context.Context, _ time.Duration, name string, args ...string) ([]byte, error) {
	// apt as the updater runs it, through env with no archive, reads
	// as apt-get and its own arguments.
	if name == "env" && len(args) > 8 && args[1] == "apt-get" {
		if args[0] != "DEBIAN_FRONTEND=noninteractive" || args[3] != "Dir::Etc::SourceList=/dev/null" ||
			args[5] != "Dir::Etc::SourceParts=/dev/null" || !strings.HasPrefix(args[7], "Dir::State::Lists=") {
			h.t.Fatalf("apt reaches an archive: %v", args)
		}
		name, args = "apt-get", args[8:]
	}
	call := name + " " + strings.Join(args, " ")
	h.calls = append(h.calls, call)
	for key, fn := range h.on {
		prefix, nth, _ := strings.Cut(key, "#")
		if !strings.HasPrefix(call, prefix) {
			continue
		}
		if h.count == nil {
			h.count = map[string]int{}
		}
		h.count[key]++
		if fmt.Sprint(h.count[key]) == nth {
			fn()
		}
	}
	for prefix := range h.fail {
		if strings.HasPrefix(call, prefix) {
			return []byte("scripted failure"), errors.New("exit status 1")
		}
	}
	switch {
	case name == "dpkg-query":
		var out strings.Builder
		missing := false
		for _, n := range args[3:] {
			if v, ok := h.installed[n]; ok {
				fmt.Fprintf(&out, "%s %s installed\n", n, v)
			} else {
				missing = true
			}
		}
		if missing {
			out.WriteString("dpkg-query: no packages found matching x\n")
			return []byte(out.String()), errors.New("exit status 1")
		}
		return []byte(out.String()), nil
	case name == "dpkg" && args[0] == "--verify":
		if h.drift != "" {
			return []byte(h.drift), errors.New("exit status 1")
		}
		return nil, nil
	case name == "apt-get" && len(args) > 1 && args[0] == "install" && args[1] == "--simulate":
		if h.baseTooOld {
			return []byte("a:amd64 Depends libc6 (>= 99)\n"), errors.New("exit status 100")
		}
		return nil, nil
	case name == "apt-get" && args[0] == "install":
		for _, a := range args {
			if !strings.HasSuffix(a, ".deb") {
				continue
			}
			parts := strings.Split(strings.TrimSuffix(filepath.Base(a), ".deb"), "_")
			h.installed[parts[0]] = parts[1]
		}
		return []byte("Setting up\n"), nil
	case name == "apt-mark" && args[0] == "hold":
		h.held = append([]string{}, args[1:]...)
		return nil, nil
	case name == "apt-mark" && args[0] == "unhold":
		return nil, nil
	case name == "dpkg" && args[0] == "--remove":
		for _, n := range args[1:] {
			delete(h.installed, n)
		}
		return nil, nil
	case name == "dpkg-deb" && args[0] == "-f":
		// The rig's debs hold their name and version as their bytes.
		data, err := os.ReadFile(args[1])
		return []byte(strings.TrimPrefix(string(data), pkgCLI) + "\n"), err
	case name == "dpkg" && args[0] == "--compare-versions":
		if args[1] > args[3] {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	case name == "dpkg-deb" && args[0] == "-x":
		return nil, nil
	case call == "systemctl mask vpp.service frr.service", call == "systemctl daemon-reload":
		return nil, nil
	case call == "systemctl reset-failed "+unitCP:
		h.cpStartLimited = false
		return nil, nil
	case call == "systemctl reset-failed "+unitUP:
		return nil, nil
	case call == "systemctl start --no-block "+unitCP, call == "systemctl start "+unitCP:
		if h.cpStartLimited {
			return []byte("Job for osvbng-cp.service failed: start-limit-hit"), errors.New("exit status 1")
		}
		h.cpActive = h.installed[pkgCP] != h.unhealthyVersion
		// A control plane that never becomes ready crash loops into
		// systemd's start limit, as a release that exits at once does.
		h.cpStartLimited = !h.cpActive
		return nil, nil
	case call == "systemctl stop "+unitCP:
		h.cpActive = false
		return nil, nil
	case name == "osvbng-cp" && len(args) == 4 && args[2] == "-convert-data-to":
		// The installed control plane converts its data back and
		// moves the stamp (dataformat.Back).
		return nil, os.WriteFile(filepath.Join(args[1], "FORMAT"), []byte(args[3]+"\n"), 0o644)
	case call == "systemctl is-active "+unitCP:
		if h.cpActive {
			return []byte("active\n"), nil
		}
		return []byte("activating\n"), errors.New("exit status 3")
	case call == "systemctl restart "+unitUP:
		h.agentPID += 10
		h.vppPID += 10
		if h.vppStaysDown {
			h.vppPID = 0
		}
		h.attach()
		return nil, nil
	case call == "pkill -TERM -x osvbng-up":
		if h.agentStuck {
			return nil, nil
		}
		h.agentPID += 10
		if h.vppDiesOnAgentRestart {
			h.vppPID += 10
		}
		h.attach()
		return nil, nil
	case name == "pgrep" && args[0] == "-x":
		return pidOut(h.agentPID)
	case name == "pgrep":
		return pidOut(h.vppPID)
	case name == "journalctl":
		return []byte(h.log), nil
	case strings.HasSuffix(name, "/pre") || strings.HasSuffix(name, "/post"):
		return nil, nil
	case name == "sh" && len(args) == 3 && strings.HasSuffix(args[1], "-check-config"):
		h.checkedWhileActive = h.checkedWhileActive || h.cpActive
		switch {
		case h.noCheckFlag:
			return []byte("flag provided but not defined: -check-config\nUsage of osvbng-cp:"), errors.New("exit status 2")
		case h.configRefused != "":
			return []byte(h.configRefused), errors.New("exit status 1")
		}
		return nil, nil
	}
	h.t.Fatalf("unexpected command: %s", call)
	return nil, nil
}

// attach is what the new agent logs: a VPP it launched starts an
// epoch; one it adopted is re-applied and, when its first Hello was
// welcomed after it attached, says nothing about an epoch at all.
func (h *host) attach() {
	switch {
	case h.installed[pkgUP] == h.unhealthyVersion:
		h.log = ""
	case h.vppPID != h.adoptedVPP:
		h.log = `{"msg":"dataplane epoch started, reprogrammed from mirror"}` + "\n"
	default:
		h.log = `{"msg":"dataplane adopted, mirror re-applied"}` + "\n"
	}
	h.adoptedVPP = h.vppPID
}

func pidOut(pid int) ([]byte, error) {
	if pid == 0 {
		return nil, errors.New("exit status 1")
	}
	return []byte(fmt.Sprintf("%d\n", pid)), nil
}

func (h *host) called(prefix string) bool {
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// rig is a host, an updater over it and a way to make signed bundles.
type rig struct {
	t    *testing.T
	h    *host
	u    *Updater
	out  *bytes.Buffer
	priv string
	dir  string
}

// versions of a release's packages: cli, cp, up, dataplane, vpp.
type release struct{ osvbng, dataplane, vpp string }

func newRig(t *testing.T, r release) *rig {
	t.Helper()
	priv, pub, err := bundle.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, _ := bundle.ParsePublicKey(pub)
	dir := t.TempDir()
	h := &host{t: t, agentPID: 100, vppPID: 200, adoptedVPP: 200, cpActive: true, fail: map[string]bool{},
		installed: map[string]string{pkgCLI: r.osvbng, pkgCP: r.osvbng, pkgUP: r.osvbng,
			"osvbng-dataplane": r.dataplane, "vpp": r.vpp}}
	out := &bytes.Buffer{}
	now := time.Unix(1_800_000_000, 0)
	u := &Updater{Sys: h, StateDir: filepath.Join(dir, "state"), Keys: []ed25519.PublicKey{key},
		Base: "debian13", Arch: "amd64", DataFormatFile: filepath.Join(dir, "FORMAT"),
		HealthTimeout: 3 * time.Second, HealthPoll: time.Second, Out: out,
		Now:   func() time.Time { return now },
		Sleep: func(d time.Duration) { now = now.Add(d) }}
	return &rig{t: t, h: h, u: u, out: out, priv: priv, dir: dir}
}

// bundle writes a signed bundle of a release, with hooks when asked.
func (r *rig) bundle(rel release, dataFormat int, hooks bool) string {
	return r.bundleWith(rel, dataFormat, hooks, nil)
}

// dep is a package a bundle carries for its debs: name, version, role.
type dep [3]string

// bundleWith writes a signed bundle of a release that carries deps
// beside osvbng's own packages.
func (r *rig) bundleWith(rel release, dataFormat int, hooks bool, deps []dep) string {
	r.t.Helper()
	src := r.t.TempDir()
	in := bundle.Input{Version: rel.osvbng, Base: "debian13", Arch: "amd64", DataFormat: dataFormat}
	pkgs := []dep{{pkgCLI, rel.osvbng, bundle.RoleAll}, {pkgCP, rel.osvbng, bundle.RoleCP},
		{pkgUP, rel.osvbng, bundle.RoleUP}, {"osvbng-dataplane", rel.dataplane, bundle.RoleUP},
		{"vpp", rel.vpp, bundle.RoleUP}}
	for _, p := range append(pkgs, deps...) {
		path := filepath.Join(src, p[0]+"_"+p[1]+"_amd64.deb")
		if err := os.WriteFile(path, []byte(p[0]+p[1]), 0o644); err != nil {
			r.t.Fatal(err)
		}
		in.Debs = append(in.Debs, bundle.Deb{Name: p[0], Version: p[1], Path: path, Role: p[2], License: "AGPL-3.0-or-later"})
	}
	if hooks {
		in.Pre, in.Post = filepath.Join(src, "pre"), filepath.Join(src, "post")
		os.WriteFile(in.Pre, []byte("#!/bin/sh\n"), 0o755)
		os.WriteFile(in.Post, []byte("#!/bin/sh\n"), 0o755)
	}
	path := filepath.Join(src, "osvbng-"+rel.osvbng+".bundle")
	f, err := os.Create(path)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := bundle.Create(f, in); err != nil {
		r.t.Fatal(err)
	}
	f.Close()
	sig, err := bundle.Sign(path, r.priv)
	if err != nil {
		r.t.Fatal(err)
	}
	os.WriteFile(path+bundle.SigSuffix, []byte(sig), 0o644)
	return path
}

var (
	ctx = context.Background()
	v10 = release{"1.0.0", "d1", "26.06+osvbng1"}
	// A patch release: the Go programs only.
	v11 = release{"1.0.1", "d1", "26.06+osvbng1"}
	// A release with a new dataplane.
	v12 = release{"1.1.0", "d2", "26.06+osvbng2"}
)

// seed applies a release's bundle to a rig as its first update, so a
// current bundle is kept for a rollback.
func (r *rig) seed(rel release) {
	r.t.Helper()
	r.h.installed[pkgCLI] = "0.9.0"
	if err := r.u.Apply(ctx, r.bundle(rel, 1, false), true); err != nil {
		r.t.Fatal(err)
	}
	r.h.calls = nil
	r.out.Reset()
}

func TestPlanReportsAndChangesNothing(t *testing.T) {
	r := newRig(t, v10)
	r.h.drift = "??5?????? c /etc/osvbng/cp.env"
	plan, err := r.u.Plan(ctx, r.bundle(v11, 1, true))
	if err != nil {
		t.Fatal(err)
	}
	if plan.From != "1.0.0" || plan.To != "1.0.1" || len(plan.Changes) != 3 {
		t.Fatalf("plan %+v", plan)
	}
	if plan.Restart != (Restart{CP: true, Agent: true}) {
		t.Fatalf("restart %+v", plan.Restart)
	}
	if len(plan.Drift) != 1 {
		t.Fatalf("drift %v", plan.Drift)
	}
	if r.h.called("apt-get install -y") || r.h.called("systemctl") || r.h.called("pkill") {
		t.Fatalf("the dry run changed the host: %v", r.h.calls)
	}
	if _, err := os.Stat(filepath.Join(r.u.StateDir, "journal.json")); err == nil {
		t.Fatal("the dry run wrote a journal")
	}
	if r.h.installed[pkgCP] != "1.0.0" {
		t.Fatal("the dry run installed")
	}
}

// #860: the release about to be installed checks the running
// configuration first, with the control plane stopped. A refusal
// starts it again, names the node and changes no package; a release
// too old for the check is installed as before, and says so.
func TestAReleaseThatCannotLoadTheConfigurationIsRefusedBeforeAnythingChanges(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.cpActive = true
	r.h.configRefused = "check config: generation 4: no such schema node: /system/config/osvbng-e2e-later:e2e-later"
	var out strings.Builder
	r.u.Out = &out
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "osvbng 1.0.1 cannot load the running configuration, nothing was changed") ||
		!strings.Contains(err.Error(), "e2e-later") {
		t.Fatalf("err %v", err)
	}
	if r.h.installed[pkgCP] != "1.0.0" || !r.h.cpActive || r.h.called("apt-get install -y") || r.h.checkedWhileActive {
		t.Fatalf("installed %v, control plane active %t, checked while active %t, calls %v", r.h.installed, r.h.cpActive, r.h.checkedWhileActive, r.h.calls)
	}
	if j, _ := r.u.ReadJournal(); j != nil && j.To == "1.0.1" {
		t.Fatalf("a refused update left a journal: %+v", j)
	}

	r.h.configRefused = ""
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
		t.Fatal(err)
	}
	if r.h.installed[pkgCP] != "1.0.1" || !strings.Contains(out.String(), "checking the running configuration against osvbng 1.0.1") {
		t.Fatalf("installed %v, said:\n%s", r.h.installed, out.String())
	}

	r.h.noCheckFlag = true
	out.Reset()
	if err := r.u.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r.h.installed[pkgCP] != "1.0.0" || !strings.Contains(out.String(), "osvbng 1.0.0 cannot check the configuration it will load") {
		t.Fatalf("installed %v, said:\n%s", r.h.installed, out.String())
	}
}

func TestAPatchUpdateRespawnsTheAgentAndKeepsVPP(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	if err := r.u.Apply(ctx, r.bundle(v11, 1, true), false); err != nil {
		t.Fatal(err)
	}
	if r.h.installed[pkgCP] != "1.0.1" || r.h.installed[pkgUP] != "1.0.1" || r.h.installed["vpp"] != v10.vpp {
		t.Fatalf("installed %v", r.h.installed)
	}
	if r.h.vppPID != 200 {
		t.Fatal("VPP was restarted by a patch update")
	}
	if r.h.agentPID == 100 || r.h.called("systemctl restart "+unitUP) || r.h.called("systemctl mask") {
		t.Fatalf("agent pid %d, calls %v", r.h.agentPID, r.h.calls)
	}
	if !r.h.called(filepath.Join(r.u.StateDir, "staging", "pre") + " 1.0.0 1.0.1") {
		t.Fatalf("the pre hook did not run with the versions: %v", r.h.calls)
	}
	j, _ := r.u.ReadJournal()
	if j.Phase != phaseCompleted || j.To != "1.0.1" {
		t.Fatalf("journal %+v", j)
	}
	st, err := r.u.Status(ctx)
	if err != nil || st.Rollback != "1.0.0" || st.Journal.To != "1.0.1" || len(st.Names()) != 5 {
		t.Fatalf("status %+v, %v", st, err)
	}
	// The same bundle again is nothing to do.
	r.h.calls = nil
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil || r.h.called("apt-get install -y") {
		t.Fatalf("a second apply: %v, %v", err, r.h.calls)
	}
}

func TestADataplaneUpdateNeedsTheOperatorsWord(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	path := r.bundle(v12, 1, false)
	if err := r.u.Apply(ctx, path, false); !errors.Is(err, ErrDataplaneRestart) {
		t.Fatalf("applied without the word: %v", err)
	}
	if r.h.installed["vpp"] != v10.vpp || r.h.called("apt-get install -y") {
		t.Fatal("the refused update changed the host")
	}
	if err := r.u.Apply(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed["vpp"] != v12.vpp || r.h.vppPID == 200 || !r.h.called("systemctl mask vpp.service frr.service") {
		t.Fatalf("installed %v, vpp pid %d", r.h.installed, r.h.vppPID)
	}
	// One restart of the unit, not an agent respawn beside it.
	if r.h.called("pkill") {
		t.Fatal("the agent was respawned beside a user plane restart")
	}
	// Back needs the word too, then goes back, and a second rollback
	// goes forward again.
	if err := r.u.Rollback(ctx, false); !errors.Is(err, ErrDataplaneRestart) {
		t.Fatalf("rolled back without the word: %v", err)
	}
	if err := r.u.Rollback(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed["vpp"] != v10.vpp || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("after rollback %v", r.h.installed)
	}
	if err := r.u.Rollback(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed[pkgCP] != "1.1.0" {
		t.Fatalf("after the second rollback %v", r.h.installed)
	}
}

func TestAnUnhealthyControlPlaneRollsBackByItself(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.unhealthyVersion = "1.0.1"
	err := r.u.Apply(ctx, r.bundle(v11, 1, true), false)
	if err == nil || !strings.Contains(err.Error(), "rolled back to osvbng 1.0.0") {
		t.Fatalf("err %v", err)
	}
	if r.h.installed[pkgCP] != "1.0.0" || r.h.installed[pkgUP] != "1.0.0" || !r.h.cpActive {
		t.Fatalf("installed %v, control plane active %v", r.h.installed, r.h.cpActive)
	}
	j, _ := r.u.ReadJournal()
	if j.Phase != phaseRolledBack || !strings.Contains(j.Reason, unitCP+" is activating, not ready") {
		t.Fatalf("journal %+v", j)
	}
	if r.h.called(filepath.Join(r.u.StateDir, "staging", "post")) {
		t.Fatal("the post hook ran after a rollback")
	}
	// The host runs 1.0.0 again, which is the bundle kept as current:
	// it is not offered as somewhere to roll back to.
	if st, _ := r.u.Status(ctx); st.Rollback != "" {
		t.Fatalf("after a self rollback the status offers %q", st.Rollback)
	}
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "no earlier bundle") {
		t.Fatalf("a rollback with nothing before the running release: %v", err)
	}
	// The host is whole again: the next apply is accepted.
	r.h.unhealthyVersion = ""
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
		t.Fatal(err)
	}
}

func TestAnAgentThatDoesNotAttachRollsBack(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	// Only the agent differs, so only the agent restarts.
	up := release{"1.0.0", "d1", v10.vpp}
	path := r.bundle(up, 1, false)
	_ = path
	r.h.installed[pkgUP] = "0.9.9"
	r.h.unhealthyVersion = "1.0.0"
	err := r.u.Apply(ctx, path, false)
	if err == nil || !strings.Contains(err.Error(), "has not attached") {
		t.Fatalf("err %v", err)
	}
}

func TestVPPRestartingUnderAnAgentUpdateIsAFailure(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.vppDiesOnAgentRestart = true
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "VPP restarted during an agent update") {
		t.Fatalf("err %v", err)
	}
}

func TestAnAgentUpdateNeedsARunningUserPlane(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.vppPID = 0
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("err %v", err)
	}
}

func TestEachFailingCommandIsReportedAndRolledBack(t *testing.T) {
	for _, c := range []struct {
		fail string
		rel  release
		want string
	}{
		{"apt-get install -y", v11, "apt-get install"},
		{"systemctl daemon-reload", v11, "daemon-reload"},
		{"systemctl reset-failed " + unitCP, v11, "reset-failed " + unitCP},
		{"systemctl reset-failed " + unitUP, v12, "reset-failed " + unitUP},
		{"systemctl start --no-block " + unitCP, v11, "starting " + unitCP},
		{"pkill", v11, "stopping the agent"},
		{"systemctl mask", v12, "masking"},
		{"systemctl restart " + unitUP, v12, "restarting " + unitUP},
		{"journalctl", v11, "reading the agent's log"},
	} {
		r := newRig(t, v10)
		r.seed(v10)
		r.h.fail[c.fail] = true
		err := r.u.Apply(ctx, r.bundle(c.rel, 1, false), true)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v", c.fail, err)
		}
		if j, _ := r.u.ReadJournal(); j == nil || j.Phase == phaseCompleted || j.To != c.rel.osvbng {
			t.Errorf("%s: journal %+v", c.fail, j)
		}
	}
}

func TestAnUnfinishedUpdateBlocksTheNextUntilRolledBack(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	// The update fails and so does its rollback: the install is broken.
	r.h.fail["apt-get install -y"] = true
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err == nil || !strings.Contains(err.Error(), "apt-get install") {
		t.Fatalf("err %v", err)
	}
	// dpkg failed before changing anything, so the way back is empty
	// and the host is whole.
	if j, _ := r.u.ReadJournal(); j.Phase != phaseRolledBack {
		t.Fatalf("journal %+v", j)
	}
	// Now a real half-way state: the CP restarts and never converges,
	// and the rollback's own install fails.
	r.h.fail = map[string]bool{}
	r.h.unhealthyVersion = "1.0.1"
	half := &failSecondInstall{host: r.h}
	r.u.Sys = half
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "the rollback failed too") {
		t.Fatalf("err %v", err)
	}
	r.u.Sys = r.h
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("a second apply over a failed one: %v", err)
	}
	st, _ := r.u.Status(ctx)
	if st.Journal.Phase != phaseFailed || st.Rollback != "1.0.0" {
		t.Fatalf("status %+v", st)
	}
	// The operator's rollback finishes what the automatic one could
	// not.
	if err := r.u.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("installed %v", r.h.installed)
	}
	r.h.unhealthyVersion = ""
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
		t.Fatal(err)
	}
}

// failSecondInstall lets the first apt-get install -y through and fails
// the next: the apply installs, its rollback cannot.
type failSecondInstall struct {
	*host
	installs int
}

func (f *failSecondInstall) Run(c context.Context, d time.Duration, name string, args ...string) ([]byte, error) {
	if name == "env" && len(args) > 9 && args[8] == "install" && args[9] == "-y" {
		f.installs++
		if f.installs == 2 {
			return []byte("dpkg: error"), errors.New("exit status 1")
		}
	}
	return f.host.Run(c, d, name, args...)
}

func TestTheFirstUpdateOfAHostHasNothingToRollBackTo(t *testing.T) {
	r := newRig(t, v10)
	r.h.unhealthyVersion = "1.0.1"
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "no earlier bundle is kept") {
		t.Fatalf("err %v", err)
	}
	if j, _ := r.u.ReadJournal(); j.Phase != phaseFailed {
		t.Fatalf("journal %+v", j)
	}
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "no earlier bundle") {
		t.Fatalf("rollback: %v", err)
	}
}

func TestHooks(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	pre := filepath.Join(r.u.StateDir, "staging", "pre")
	r.h.fail[pre] = true
	if err := r.u.Apply(ctx, r.bundle(v11, 1, true), false); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err %v", err)
	}
	if r.h.called("apt-get install -y") {
		t.Fatal("installed after a failed pre hook")
	}
	if j, _ := r.u.ReadJournal(); j.To != "1.0.0" {
		t.Fatalf("a failed pre hook wrote the journal: %+v", j)
	}
	// A failed post hook leaves the update in place and says so.
	r.h.fail = map[string]bool{filepath.Join(r.u.StateDir, "staging", "post"): true}
	err := r.u.Apply(ctx, r.bundle(v11, 1, true), false)
	if err == nil || !strings.Contains(err.Error(), "post hook failed") {
		t.Fatalf("err %v", err)
	}
	if j, _ := r.u.ReadJournal(); j.Phase != phaseCompleted || j.PostHook == "" || r.h.installed[pkgCP] != "1.0.1" {
		t.Fatalf("journal %+v, installed %v", j, r.h.installed)
	}
}

func TestABundleThisHostCannotUseIsRefusedBeforeAnyChange(t *testing.T) {
	r := newRig(t, v10)
	good := r.bundle(v11, 1, false)

	unsigned := r.bundle(v11, 1, false)
	os.Remove(unsigned + bundle.SigSuffix)

	altered := r.bundle(v11, 1, false)
	data, _ := os.ReadFile(altered)
	data[len(data)/3] ^= 1
	os.WriteFile(altered, data, 0o644)

	for name, c := range map[string]struct {
		path   string
		change func()
		want   string
	}{
		"unsigned":       {unsigned, func() {}, "signature"},
		"altered":        {altered, func() {}, "not signed by a release key"},
		"another base":   {good, func() { r.u.Base = "ubuntu24.04" }, "this host is ubuntu24.04"},
		"not installed":  {good, func() { r.h.installed = map[string]string{} }, "osvbng install"},
		"a broken dpkg":  {good, func() { r.h.fail["dpkg-query"] = true }, "dpkg-query"},
		"no trusted key": {good, func() { r.u.Keys = nil }, "no release key"},
	} {
		saved, base, keys := r.h.installed, r.u.Base, r.u.Keys
		c.change()
		if _, err := r.u.Plan(ctx, c.path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: plan: %v", name, err)
		}
		if err := r.u.Apply(ctx, c.path, true); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: apply: %v", name, err)
		}
		if r.h.called("apt-get install -y") {
			t.Errorf("%s: installed", name)
		}
		r.h.installed, r.u.Base, r.u.Keys, r.h.fail = saved, base, keys, map[string]bool{}
	}
}

func TestAControlPlaneOnlyHostTakesItsOwnPackages(t *testing.T) {
	r := newRig(t, v10)
	r.h.installed = map[string]string{pkgCLI: "1.0.0", pkgCP: "1.0.0"}
	plan, err := r.u.Plan(ctx, r.bundle(v12, 1, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 2 || plan.Restart != (Restart{CP: true}) {
		t.Fatalf("plan %+v", plan)
	}
}

// ADR 0098 point 7, ADR 0103: a rollback over data a later format
// wrote stops the control plane, has the release still installed
// convert the data back, and only then puts the older packages in. A
// conversion that fails changes no package and starts the control
// plane again; a stamp that cannot be read is refused.
func TestRollbackConvertsNewerDataBackOrIsRefused(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	if err := r.u.Apply(ctx, r.bundle(v11, 2, false), false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(r.u.DataFormatFile, []byte("2\n"), 0o644)
	convert := "osvbng-cp -data " + filepath.Dir(r.u.DataFormatFile) + " -convert-data-to 1"

	r.h.fail = map[string]bool{"osvbng-cp -data": true}
	r.h.calls = nil
	err := r.u.Rollback(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "format 1, the data on disk is format 2 and it could not be converted back") {
		t.Fatalf("err %v", err)
	}
	if got := strings.Join(r.h.calls, "\n"); !strings.Contains(got, "systemctl stop "+unitCP+"\n"+convert+"\nsystemctl start "+unitCP) ||
		strings.Contains(got, "apt-get install -y") || r.h.installed[pkgCP] != "1.0.1" || !r.h.cpActive {
		t.Fatalf("a failed conversion: installed %v, control plane active %t, calls:\n%s", r.h.installed, r.h.cpActive, got)
	}
	if j, _ := r.u.ReadJournal(); j.Phase != phaseFailed {
		t.Fatalf("journal %+v", j)
	}
	r.h.fail["systemctl start"] = true
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "was not started again") {
		t.Fatalf("a control plane that does not start again: %v", err)
	}
	// The configuration check stops the control plane first (#860).
	r.h.fail = map[string]bool{"systemctl stop": true}
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "to check its configuration") {
		t.Fatalf("a control plane that does not stop: %v", err)
	}

	r.h.fail = nil
	r.h.calls = nil
	if err := r.u.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(r.h.calls, "\n")
	stop, conv, inst := strings.Index(got, "systemctl stop "+unitCP), strings.Index(got, convert), strings.Index(got, "apt-get install -y")
	if stop < 0 || conv < stop || inst < conv || r.h.installed[pkgCP] != "1.0.0" || !r.h.cpActive {
		t.Fatalf("the rollback: installed %v, control plane active %t, calls:\n%s", r.h.installed, r.h.cpActive, got)
	}
	if stamp, _ := os.ReadFile(r.u.DataFormatFile); strings.TrimSpace(string(stamp)) != "1" {
		t.Fatalf("the stamp after the rollback is %q", stamp)
	}

	if err := r.u.Apply(ctx, r.bundle(v11, 2, false), false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(r.u.DataFormatFile, []byte("two\n"), 0o644)
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "not a format number") {
		t.Fatalf("err %v", err)
	}
	os.Remove(r.u.DataFormatFile)
	os.Mkdir(r.u.DataFormatFile, 0o755)
	if err := r.u.Rollback(ctx, false); err == nil {
		t.Fatal("rolled back over a stamp that cannot be read")
	}
}

func TestRollbackAndStatusOnAHostNeverUpdated(t *testing.T) {
	r := newRig(t, v10)
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "never updated") {
		t.Fatalf("err %v", err)
	}
	st, err := r.u.Status(ctx)
	if err != nil || st.Journal != nil || st.Rollback != "" {
		t.Fatalf("status %+v, %v", st, err)
	}
	r.h.fail["dpkg-query"] = true
	if _, err := r.u.Status(ctx); err == nil {
		t.Fatal("status with a broken dpkg")
	}
}

func TestADamagedStateDirectoryIsAnError(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	os.WriteFile(filepath.Join(r.u.StateDir, "journal.json"), []byte("{"), 0o600)
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err == nil {
		t.Error("applied over a journal that cannot be read")
	}
	if err := r.u.Rollback(ctx, false); err == nil {
		t.Error("rolled back over a journal that cannot be read")
	}
	if _, err := r.u.Status(ctx); err == nil {
		t.Error("status over a journal that cannot be read")
	}
	os.Remove(filepath.Join(r.u.StateDir, "journal.json"))
	os.Mkdir(filepath.Join(r.u.StateDir, "journal.json"), 0o700)
	if _, err := r.u.ReadJournal(); err == nil {
		t.Error("read a journal that is a directory")
	}
	// A state directory that cannot be made at all.
	blocked := newRig(t, v10)
	os.WriteFile(blocked.u.StateDir, []byte("x"), 0o600)
	if err := blocked.u.Apply(ctx, blocked.bundle(v11, 1, false), false); err == nil {
		t.Error("applied with a file where the state directory goes")
	}
	if _, err := blocked.u.Plan(ctx, blocked.bundle(v11, 1, false)); err == nil {
		t.Error("planned with a file where the state directory goes")
	}
}

func TestEachUnhealthyOutcomeIsNamed(t *testing.T) {
	for name, c := range map[string]struct {
		rel    release
		change func(*host)
		want   string
	}{
		"the unit not active":       {v11, func(h *host) { h.fail["systemctl is-active"] = true }, unitCP + " is"},
		"the agent ignoring TERM":   {v11, func(h *host) { h.agentStuck = true }, "new agent has not started"},
		"VPP not back after a stop": {v12, func(h *host) { h.vppStaysDown = true }, "VPP is not running"},
	} {
		r := newRig(t, v10)
		r.seed(v10)
		c.change(r.h)
		err := r.u.Apply(ctx, r.bundle(c.rel, 1, false), true)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each write of the journal, and the keeping of the bundle, fails in
// turn: the file the updater is about to write is made a directory at
// one moment of the update.
func TestAStateDirectoryThatFailsMidUpdate(t *testing.T) {
	block := func(r *rig, name string) func() {
		return func() { os.MkdirAll(filepath.Join(r.u.StateDir, name, "x"), 0o700) }
	}
	for name, c := range map[string]struct {
		at   string
		file string
	}{
		"the journal before the install":  {"dpkg --verify#1", "journal.json.tmp"},
		"the journal after the install":   {"apt-get install -y#1", "journal.json.tmp"},
		"the journal at the commit":       {"systemctl is-active#1", "journal.json.tmp"},
		"the bundle kept for rollback":    {"systemctl is-active#1", "previous.bundle"},
		"the journal after the rollback":  {"apt-get install -y#2", "journal.json.tmp"},
		"the bundle to roll back to gone": {"apt-get install -y#1", "current.bundle.sig"},
	} {
		r := newRig(t, v10)
		r.seed(v10)
		if strings.HasSuffix(c.at, "#2") || c.file == "current.bundle.sig" {
			r.h.unhealthyVersion = "1.0.1"
		}
		if c.file == "current.bundle.sig" {
			r.h.on = map[string]func(){c.at: func() { os.Remove(filepath.Join(r.u.StateDir, c.file)) }}
		} else {
			r.h.on = map[string]func(){c.at: block(r, c.file)}
		}
		if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err == nil {
			t.Errorf("%s: the apply returned nil", name)
		}
	}
	// The same for the operator's rollback.
	for name, at := range map[string]string{
		"before the reinstall": "dpkg-query#1",
		"after the reinstall":  "apt-get install -y#1",
	} {
		r := newRig(t, v10)
		r.seed(v10)
		if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
			t.Fatal(err)
		}
		r.h.count = nil
		r.h.on = map[string]func(){at: block(r, "journal.json.tmp")}
		if err := r.u.Rollback(ctx, false); err == nil {
			t.Errorf("%s: the rollback returned nil", name)
		}
	}
	// A kept bundle that no longer verifies cannot be rolled back to.
	r := newRig(t, v10)
	r.seed(v10)
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.u.StateDir, "previous.bundle"), []byte("damaged"), 0o600)
	if err := r.u.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("err %v", err)
	}
}

func TestASignedFileThatIsNoBundleIsRefused(t *testing.T) {
	r := newRig(t, v10)
	path := filepath.Join(r.dir, "junk.bundle")
	os.WriteFile(path, []byte("signed, and not a bundle"), 0o644)
	sig, _ := bundle.Sign(path, r.priv)
	os.WriteFile(path+bundle.SigSuffix, []byte(sig), 0o644)
	if _, err := r.u.Plan(ctx, path); err == nil {
		t.Fatal("planned a file that is no bundle")
	}
}

func TestARollbackWithDataOfTheSameFormatGoesBack(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	if err := r.u.Apply(ctx, r.bundle(v11, 1, false), false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(r.u.DataFormatFile, []byte("1\n"), 0o644)
	if err := r.u.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	// Applying the bundle the host keeps as current is nothing to
	// keep again.
	if err := r.u.keep(r.u.keptPath("current")); err != nil {
		t.Fatal(err)
	}
}

func TestCopyFileReportsEachFailure(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	os.WriteFile(src, []byte("x"), 0o600)
	if err := copyFile(filepath.Join(dir, "absent"), filepath.Join(dir, "dst")); err == nil {
		t.Error("copied a missing file")
	}
	if err := copyFile(src, dir); err == nil {
		t.Error("copied onto a directory")
	}
	if err := copyFile(dir, filepath.Join(dir, "dst")); err == nil {
		t.Error("copied a directory")
	}
}

func TestExecRunsBoundsAndReports(t *testing.T) {
	out, err := Exec{}.Run(ctx, time.Second, "sh", "-c", "echo $DEBIAN_FRONTEND; echo err >&2")
	if err != nil || string(out) != "noninteractive\nerr\n" {
		t.Fatalf("out %q, %v", out, err)
	}
	if _, err := (Exec{}).Run(ctx, time.Second, "sh", "-c", "exit 3"); err == nil {
		t.Error("a failing command returned nil")
	}
	_, err = Exec{}.Run(ctx, 50*time.Millisecond, "sleep", "5")
	if err == nil || !strings.Contains(err.Error(), "did not finish in 50ms") {
		t.Fatalf("a command past its timeout: %v", err)
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	got := tail([]byte(b.String()))
	if strings.Count(got, "\n") != 7 || !strings.HasSuffix(got, "line 19") {
		t.Fatalf("tail %q", got)
	}
}

func TestWaitStopsWhenTheContextEnds(t *testing.T) {
	r := newRig(t, v10)
	c, cancel := context.WithCancel(ctx)
	cancel()
	err := r.u.wait(c, "x", func(context.Context) error { return errors.New("not yet") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestTheBundlesDependenciesAreAddedUpgradedRemovedAndRolledBack(t *testing.T) {
	r := newRig(t, v10)
	r.h.installed[pkgCLI] = "0.9.0"
	first := []dep{{"libkeep", "1", bundle.RoleUP}, {"libgone", "1", bundle.RoleUP}, {"libcp", "1", bundle.RoleCP}}
	if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, first), true); err != nil {
		t.Fatal(err)
	}
	// The next release upgrades one, drops one and adds one.
	next := []dep{{"libkeep", "2", bundle.RoleUP}, {"libnew", "1", bundle.RoleUP}, {"libcp", "1", bundle.RoleCP}}
	path := r.bundleWith(v11, 1, false, next)
	plan, err := r.u.Plan(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Removes) != 1 || plan.Removes[0] != "libgone" || !plan.Restart.Dataplane {
		t.Fatalf("plan %+v", plan)
	}
	if err := r.u.Apply(ctx, path, false); !errors.Is(err, ErrDataplaneRestart) {
		t.Fatalf("a dependency of the user plane changed without the word: %v", err)
	}
	if err := r.u.Apply(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed["libkeep"] != "2" || r.h.installed["libnew"] != "1" || r.h.installed["libgone"] != "" {
		t.Fatalf("installed %v", r.h.installed)
	}
	if !strings.Contains(strings.Join(r.h.held, " "), "libnew") || strings.Contains(strings.Join(r.h.held, " "), "libgone") {
		t.Fatalf("held %v", r.h.held)
	}
	// The way back restores the earlier set whole.
	if err := r.u.Rollback(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed["libkeep"] != "1" || r.h.installed["libgone"] != "1" || r.h.installed["libnew"] != "" {
		t.Fatalf("after the rollback %v", r.h.installed)
	}
}

func TestAnApplyThatFailsTakesBackWhatItAdded(t *testing.T) {
	r := newRig(t, v10)
	r.h.installed[pkgCLI] = "0.9.0"
	if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, []dep{{"libold", "1", bundle.RoleUP}}), true); err != nil {
		t.Fatal(err)
	}
	r.h.unhealthyVersion = "1.0.1"
	err := r.u.Apply(ctx, r.bundleWith(v11, 1, false, []dep{{"libnew", "1", bundle.RoleUP}}), true)
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("err %v", err)
	}
	if r.h.installed["libnew"] != "" || r.h.installed["libold"] != "1" || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("installed %v", r.h.installed)
	}
}

func TestABaseTooOldIsRefusedBeforeAnythingChanges(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.baseTooOld = true
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "update the base from Debian first") || !strings.Contains(err.Error(), "libc6") {
		t.Fatalf("err %v", err)
	}
	if r.h.called("apt-get install -y") || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("the refused update changed the host: %v", r.h.calls)
	}
}

func TestALaterBundleIsHandedToItsOwnCommand(t *testing.T) {
	r := newRig(t, v10)
	cmd, err := r.u.Handoff(ctx, r.bundle(v11, 1, false))
	if err != nil {
		t.Fatal(err)
	}
	if cmd != filepath.Join(r.u.StateDir, "handoff", "root", "usr", "bin", "osvbng") {
		t.Fatalf("command %q", cmd)
	}
	// The same release, or an older one, is this command's.
	for _, rel := range []release{v10, {"0.9.0", "d1", "26.06+osvbng1"}} {
		if cmd, err := r.u.Handoff(ctx, r.bundle(rel, 1, false)); err != nil || cmd != "" {
			t.Fatalf("%s: %q, %v", rel.osvbng, cmd, err)
		}
	}
	// A bundle whose signature fails is refused before anything of it
	// is read.
	bad := r.bundle(v11, 1, false)
	os.WriteFile(bad+bundle.SigSuffix, []byte("x"), 0o644)
	if _, err := r.u.Handoff(ctx, bad); err == nil {
		t.Fatal("handed off an unverified bundle")
	}
}
