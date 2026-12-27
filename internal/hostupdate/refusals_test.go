// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/bundle"
)

// queryOf is the dpkg-query call the updater makes for these packages,
// as the scripted host records it, to fail one query and not another.
func queryOf(names ...string) string {
	return `dpkg-query -W -f ${Package} ${Version} ${db:Status-Status}\n ` + strings.Join(names, " ")
}

func TestARoleNoHostRunsIsNobodys(t *testing.T) {
	if Mine("witness", true, true) {
		t.Fatal("a role this release does not know was taken for this host's")
	}
}

// What the bundles installed is a file in the state directory; one
// that cannot be read stops a plan, where an absent one is read from
// the kept bundle.
func TestAPlanStopsOnAPackageListItCannotRead(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	os.Remove(r.u.managedPath())
	if err := os.Mkdir(r.u.managedPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.u.Plan(ctx, r.bundle(v11, 1, false)); err == nil || !strings.Contains(err.Error(), "packages") {
		t.Fatalf("err %v", err)
	}
}

// A host installed before the list was kept has none: the kept
// bundle's packages that are installed are what the bundles put here,
// so a later bundle that dropped one still removes it.
func TestAHostWithNoPackageListReadsTheKeptBundle(t *testing.T) {
	r := newRig(t, v10)
	r.h.installed[pkgCLI] = "0.9.0"
	if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, []dep{{"libgone", "1", bundle.RoleUP}, {"libnever", "1", bundle.RoleUP}}), true); err != nil {
		t.Fatal(err)
	}
	os.Remove(r.u.managedPath())
	delete(r.h.installed, "libnever")
	next := r.bundle(v11, 1, false)
	plan, err := r.u.Plan(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Removes) != 1 || plan.Removes[0] != "libgone" {
		t.Fatalf("removes %v, want the one dropped package that is installed", plan.Removes)
	}

	// The kept bundle's packages are asked of dpkg, and its refusal
	// stops the plan.
	r.h.fail[queryOf(pkgCLI, pkgCP, pkgUP, "osvbng-dataplane", "vpp", "libgone")] = true
	if _, err := r.u.Plan(ctx, next); err == nil || !strings.Contains(err.Error(), "dpkg-query") {
		t.Fatalf("err %v", err)
	}
}

func TestAPlanStopsWhenDpkgCannotSayWhatADroppedPackageIs(t *testing.T) {
	r := newRig(t, v10)
	r.h.installed[pkgCLI] = "0.9.0"
	if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, []dep{{"libgone", "1", bundle.RoleUP}}), true); err != nil {
		t.Fatal(err)
	}
	r.h.fail[queryOf("libgone")] = true
	if _, err := r.u.Plan(ctx, r.bundle(v11, 1, false)); err == nil || !strings.Contains(err.Error(), "dpkg-query") {
		t.Fatalf("err %v", err)
	}
}

// apt reads its lists from the state directory, never an archive; a
// directory it cannot have stops the plan before apt runs.
func TestAPlanStopsWhenAptHasNoListsDirectory(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	partial := filepath.Join(r.u.StateDir, "apt-lists", "partial")
	os.RemoveAll(partial)
	if err := os.WriteFile(partial, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.h.calls = nil
	if _, err := r.u.Plan(ctx, r.bundle(v11, 1, false)); err == nil {
		t.Fatal("planned with no directory for apt's lists")
	}
	if r.h.called("apt-get") {
		t.Fatalf("apt ran: %v", r.h.calls)
	}
}

func TestAHandoffSaysWhyItCannotBeDecided(t *testing.T) {
	later := func(r *rig) string { return r.bundle(v11, 1, false) }

	// dpkg cannot say which osvbng this host has.
	r := newRig(t, v10)
	r.h.fail["dpkg-query"] = true
	if _, err := r.u.Handoff(ctx, later(r)); err == nil || !strings.Contains(err.Error(), "dpkg-query") {
		t.Fatalf("dpkg-query refused: %v", err)
	}

	// A host with no osvbng command installed has none to hand over
	// from: this command applies the bundle.
	r = newRig(t, v10)
	delete(r.h.installed, pkgCLI)
	if cmd, err := r.u.Handoff(ctx, later(r)); err != nil || cmd != "" {
		t.Fatalf("no command installed: %q, %v", cmd, err)
	}

	// The state directory cannot hold the unpacked command.
	r = newRig(t, v10)
	if err := os.WriteFile(r.u.StateDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.u.Handoff(ctx, later(r)); err == nil {
		t.Fatal("handed off with no directory to unpack into")
	}

	// A signed file that holds no osvbng package.
	r = newRig(t, v10)
	junk := filepath.Join(r.dir, "junk.bundle")
	os.WriteFile(junk, []byte("signed, and not a bundle"), 0o644)
	sig, _ := bundle.Sign(junk, r.priv)
	os.WriteFile(junk+bundle.SigSuffix, []byte(sig), 0o644)
	if _, err := r.u.Handoff(ctx, junk); err == nil {
		t.Fatal("handed off a file that is no bundle")
	}

	// The package's version cannot be read, or it cannot be unpacked.
	for call, want := range map[string]string{"dpkg-deb -f": "Version", "dpkg-deb -x": "dpkg-deb -x"} {
		r = newRig(t, v10)
		r.h.fail[call] = true
		if _, err := r.u.Handoff(ctx, later(r)); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "scripted failure") {
			t.Fatalf("%s failing: %v", call, err)
		}
	}
}

// An apply records what it installs before and after it removes what
// the bundle dropped. A record it cannot write stops it: nothing is
// installed over a list that could not be written first, and what was
// installed before the second write failed is rolled back.
func TestAnApplyThatCannotRecordItsPackagesStops(t *testing.T) {
	blocked := func(r *rig) string { return r.u.managedPath() + ".tmp" }

	// Before the install.
	r := newRig(t, v10)
	r.seed(v10)
	os.Mkdir(blocked(r), 0o700)
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "packages.tmp") {
		t.Fatalf("err %v", err)
	}
	if r.h.called("apt-get install -y") || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("installed over a list that could not be written: %v", r.h.installed)
	}

	// After the install, and writable again when the rollback starts.
	r = newRig(t, v10)
	r.seed(v10)
	r.h.on = map[string]func(){
		"apt-mark hold#1": func() { os.Mkdir(blocked(r), 0o700) },
		"dpkg-query#2":    func() { os.Remove(blocked(r)) },
	}
	err = r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "rolled back") || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("err %v, installed %v", err, r.h.installed)
	}

	// The list unreadable at the install, where the plan had read it.
	r = newRig(t, v10)
	r.seed(v10)
	r.h.on = map[string]func(){"systemctl stop#1": func() {
		os.Remove(r.u.managedPath())
		os.Mkdir(r.u.managedPath(), 0o700)
	}}
	err = r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "packages") || r.h.called("apt-get install -y") {
		t.Fatalf("err %v, calls %v", err, r.h.calls)
	}
}

// What a bundle dropped is unheld and removed. A package that cannot
// be unheld stops the apply; one dpkg will not remove, since something
// on the host still needs it, is kept and said.
func TestADroppedPackageThatWillNotGo(t *testing.T) {
	start := func() (*rig, string) {
		r := newRig(t, v10)
		r.h.installed[pkgCLI] = "0.9.0"
		if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, []dep{{"libgone", "1", bundle.RoleUP}}), true); err != nil {
			t.Fatal(err)
		}
		return r, r.bundle(v11, 1, false)
	}

	r, next := start()
	r.h.fail["apt-mark unhold"] = true
	err := r.u.Apply(ctx, next, true)
	if err == nil || !strings.Contains(err.Error(), "apt-mark unhold") || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("err %v, installed %v", err, r.h.installed)
	}

	r, next = start()
	r.h.fail["dpkg --remove"] = true
	if err := r.u.Apply(ctx, next, true); err != nil {
		t.Fatal(err)
	}
	if r.h.installed["libgone"] != "1" || r.h.installed[pkgCP] != "1.0.1" ||
		!strings.Contains(r.out.String(), "kept, as something on this host still needs it") {
		t.Fatalf("installed %v, said:\n%s", r.h.installed, r.out.String())
	}
}

// The bundle a host was installed from is kept as its current one
// with the packages it installed; neither is recorded without the
// other.
func TestKeepingTheInstalledBundleNeedsAStateDirectory(t *testing.T) {
	r := newRig(t, v10)
	path := r.bundle(v10, 1, false)
	if err := r.u.KeepInstalled(path, []string{pkgCLI, pkgCP}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(r.u.managedPath()); string(data) != pkgCLI+"\n"+pkgCP+"\n" {
		t.Fatalf("packages %q", data)
	}
	if _, err := os.Stat(r.u.Kept()); err != nil {
		t.Fatalf("the bundle was not kept: %v", err)
	}

	r = newRig(t, v10)
	os.MkdirAll(r.u.managedPath()+".tmp", 0o700)
	if err := r.u.KeepInstalled(r.bundle(v10, 1, false), []string{pkgCLI}); err == nil {
		t.Fatal("kept a bundle whose packages could not be recorded")
	}
	if _, err := os.Stat(r.u.Kept()); err == nil {
		t.Fatal("the bundle was kept without its packages")
	}

	r = newRig(t, v10)
	os.WriteFile(r.u.StateDir, []byte("x"), 0o600)
	if err := r.u.KeepInstalled(r.bundle(v10, 1, false), []string{pkgCLI}); err == nil {
		t.Fatal("kept a bundle with no state directory")
	}
}

// A host started from the machine image holds both roles' packages
// and sheds the one it does not run.
func TestSheddingTheOtherRolesPackages(t *testing.T) {
	start := func() *rig {
		r := newRig(t, v10)
		if err := r.u.KeepInstalled(r.bundle(v10, 1, false), nil); err != nil {
			t.Fatal(err)
		}
		return r
	}

	r := start()
	gone, err := r.u.Shed(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(gone, " ") != pkgUP+" osvbng-dataplane vpp" || r.h.installed[pkgUP] != "" || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("gone %v, installed %v", gone, r.h.installed)
	}
	if data, _ := os.ReadFile(r.u.managedPath()); string(data) != pkgCLI+"\n"+pkgCP+"\n" {
		t.Fatalf("packages %q", data)
	}

	// No bundle was kept: nothing says what the image holds.
	if _, err := newRig(t, v10).u.Shed(ctx, true, false); err == nil {
		t.Fatal("shed with no kept bundle")
	}

	for call, want := range map[string]string{"dpkg-query": "dpkg-query", "apt-mark unhold": "apt-mark unhold"} {
		r = start()
		r.h.fail[call] = true
		if _, err := r.u.Shed(ctx, true, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s failing: %v", call, err)
		}
		if r.h.installed[pkgUP] != "1.0.0" {
			t.Fatalf("%s failing removed a package: %v", call, r.h.installed)
		}
	}

	// The state directory gone by the time the kept packages are
	// recorded.
	r = start()
	r.h.on = map[string]func(){"dpkg --remove#1": func() {
		os.RemoveAll(r.u.StateDir)
		os.WriteFile(r.u.StateDir, []byte("x"), 0o600)
	}}
	if _, err := r.u.Shed(ctx, true, false); err == nil {
		t.Fatal("shed without recording what was kept")
	}
}

// The check of the running configuration unpacks the new control
// plane beside the old one. One that cannot be unpacked stops the
// update with nothing changed; a control plane that does not start
// again after a refused configuration is said with the refusal.
func TestTheConfigurationCheckSaysWhatWentWrongAroundIt(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	r.h.fail["dpkg-deb -x"] = true
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "dpkg-deb -x") || r.h.installed[pkgCP] != "1.0.0" {
		t.Fatalf("err %v, installed %v", err, r.h.installed)
	}

	r = newRig(t, v10)
	r.seed(v10)
	r.h.configRefused = "check config: generation 4: no such schema node"
	r.h.fail["systemctl start"] = true
	err = r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "cannot load the running configuration") ||
		!strings.Contains(err.Error(), unitCP+" was not started again") {
		t.Fatalf("err %v", err)
	}
}

// A control plane that will not stop is not restarted over, and data
// is not converted under one that runs.
func TestAControlPlaneThatWillNotStop(t *testing.T) {
	// The first stop is the configuration check's, the second the
	// restart's.
	second := func(r *rig) {
		r.h.on = map[string]func(){"systemctl stop#2": func() { r.h.fail["systemctl stop"] = true }}
	}
	r := newRig(t, v10)
	r.seed(v10)
	second(r)
	err := r.u.Apply(ctx, r.bundle(v11, 1, false), false)
	if err == nil || !strings.Contains(err.Error(), "stopping "+unitCP+":") {
		t.Fatalf("an update: %v", err)
	}

	r = newRig(t, v10)
	r.seed(v10)
	if err := r.u.Apply(ctx, r.bundle(v11, 2, false), false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(r.u.DataFormatFile, []byte("2\n"), 0o644)
	r.h.count = nil
	second(r)
	err = r.u.Rollback(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "to convert its data") || r.h.called("osvbng-cp -data") {
		t.Fatalf("a rollback: %v, calls %v", err, r.h.calls)
	}
}

func TestTheCommandReportsAHandoffItCannotDecideAndWhatAPlanRemoves(t *testing.T) {
	r, env := cmdRig(t)
	env.Handed = false
	later := r.bundle(v11, 1, false)
	r.h.fail["dpkg-query"] = true
	if code, _, stderr := main(env, "plan", later); code != 1 || !strings.Contains(stderr, "osvbng update:") || !strings.Contains(stderr, "dpkg-query") {
		t.Fatalf("exit %d: %s", code, stderr)
	}

	r, env = cmdRig(t)
	r.h.installed[pkgCLI] = "0.9.0"
	if err := r.u.Apply(ctx, r.bundleWith(v10, 1, false, []dep{{"libgone", "1", bundle.RoleUP}}), true); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := main(env, "plan", r.bundle(v11, 1, false))
	if code != 0 || !strings.Contains(out, "libgone") || !strings.Contains(out, "removed, no longer needed") {
		t.Fatalf("exit %d: %s%s", code, out, stderr)
	}
}
