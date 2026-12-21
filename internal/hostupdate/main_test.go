// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cmdRig is a rig driven through Main: the host's trusted key is the
// rig's, in a keys directory, and os-release says Debian 13.
func cmdRig(t *testing.T) (*rig, Env) {
	t.Helper()
	r := newRig(t, v10)
	keys := filepath.Join(r.dir, "keys")
	os.Mkdir(keys, 0o755)
	pub := r.u.Keys[0]
	os.WriteFile(filepath.Join(keys, "test.pub"), []byte(encodeKey(pub)+"\n"), 0o644)
	rel := filepath.Join(r.dir, "os-release")
	os.WriteFile(rel, []byte("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nID=debian\nVERSION_ID=\"13\"\n"), 0o644)
	// Handed: these tests drive this command, which a handoff would
	// replace; TestTheCommandHandsALaterBundleToItsOwn drives that.
	return r, Env{Sys: r.h, StateDir: r.u.StateDir, KeysDir: keys, DataFormatFile: r.u.DataFormatFile, OSRelease: rel,
		Now: r.u.Now, Sleep: r.u.Sleep, Handed: true}
}

func TestTheCommandHandsALaterBundleToItsOwn(t *testing.T) {
	r, env := cmdRig(t)
	env.Handed = false
	var gotPath string
	var gotArgv, gotEnv []string
	env.Exec = func(path string, argv, envv []string) error {
		gotPath, gotArgv, gotEnv = path, argv, envv
		return os.ErrPermission
	}
	later := r.bundle(v11, 1, false)
	code, _, stderr := main(env, "apply", "--restart-dataplane", later)
	if code != 1 || !strings.Contains(stderr, "starting the bundle's own update command") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.HasSuffix(gotPath, "/handoff/root/usr/bin/osvbng") ||
		strings.Join(gotArgv[1:], " ") != "update apply --restart-dataplane "+later ||
		gotEnv[len(gotEnv)-1] != HandoffEnv+"=1" {
		t.Fatalf("exec %s %v %v", gotPath, gotArgv, gotEnv[len(gotEnv)-1:])
	}
	// The command a handoff started applies the bundle itself.
	env.Handed = true
	if code, _, stderr := main(env, "plan", later); code != 0 {
		t.Fatalf("handed plan %d: %s", code, stderr)
	}
}

func encodeKey(key []byte) string { return base64.StdEncoding.EncodeToString(key) }

// A bundle whose signature file disappears between the verify and
// the commit cannot be kept for rollback, and the update is undone.
func TestABundleThatCannotBeKeptIsRolledBack(t *testing.T) {
	r := newRig(t, v10)
	r.seed(v10)
	path := r.bundle(v11, 1, false)
	r.h.on = map[string]func(){"systemctl is-active#1": func() { os.Remove(path + ".sig") }}
	err := r.u.Apply(ctx, path, false)
	if err == nil || !strings.Contains(err.Error(), "keeping the bundle for rollback") {
		t.Fatalf("err %v", err)
	}
}

func main(env Env, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(ctx, env, args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestTheCommandPlansAppliesReportsAndRollsBack(t *testing.T) {
	r, env := cmdRig(t)
	r.h.installed[pkgCLI] = "0.9.0"
	first := r.bundle(v10, 1, false)
	if code, _, stderr := main(env, "apply", "--restart-dataplane", first); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}

	code, out, _ := main(env, "status")
	if code != 0 || !strings.Contains(out, "last update: 0.9.0 to 1.0.0, completed") ||
		!strings.Contains(out, "rollback: no earlier bundle is kept") {
		t.Fatalf("status %d: %s", code, out)
	}

	patch := r.bundle(v11, 1, false)
	r.h.drift = "??5?????? c /etc/osvbng/cp.env"
	code, out, _ = main(env, "plan", patch)
	for _, want := range []string{"osvbng 1.0.1 over 1.0.0", "osvbng-up", "restarts the agent: VPP keeps forwarding",
		"restarts the control plane", "changed on this host since it was installed: ??5"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("plan %d lacks %q: %s", code, want, out)
		}
	}

	dataplane := r.bundle(v12, 1, false)
	code, out, _ = main(env, "plan", dataplane)
	if code != 0 || !strings.Contains(out, "Needs --restart-dataplane") {
		t.Fatalf("plan %d: %s", code, out)
	}
	if code, _, stderr := main(env, "apply", dataplane); code != 3 || !strings.Contains(stderr, "--restart-dataplane") {
		t.Fatalf("apply without the word: %d: %s", code, stderr)
	}
	if code, _, stderr := main(env, "apply", "--restart-dataplane", dataplane); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	code, out, _ = main(env, "plan", dataplane)
	if code != 0 || !strings.Contains(out, "already installed") {
		t.Fatalf("plan of the installed release: %d: %s", code, out)
	}
	if code, out, _ = main(env, "status"); !strings.Contains(out, "rollback: to osvbng 1.0.0") {
		t.Fatalf("status %d: %s", code, out)
	}
	if code, _, stderr := main(env, "rollback", "--restart-dataplane"); code != 0 {
		t.Fatalf("rollback %d: %s", code, stderr)
	}

	// A failed update and a failed post hook both show in the status.
	r.h.unhealthyVersion = "1.0.1"
	if code, _, _ := main(env, "apply", patch); code != 1 {
		t.Fatalf("an unhealthy update: exit %d", code)
	}
	if _, out, _ = main(env, "status"); !strings.Contains(out, "rolled-back") || !strings.Contains(out, "reason:") {
		t.Fatalf("status: %s", out)
	}
	r.h.unhealthyVersion = ""
	hooked := r.bundle(v11, 1, true)
	r.h.fail[filepath.Join(env.StateDir, "staging", "post")] = true
	main(env, "apply", hooked)
	if _, out, _ = main(env, "status"); !strings.Contains(out, "post hook failed:") {
		t.Fatalf("status: %s", out)
	}
}

func TestAPlanOfAControlPlaneHostAndOfTheCLIAlone(t *testing.T) {
	r, env := cmdRig(t)
	r.h.installed = map[string]string{pkgCLI: "1.0.0", pkgCP: "1.0.1"}
	// Only the CLI's package differs: nothing restarts, and the
	// package dpkg does not hold is shown as such.
	_, out, _ := main(env, "plan", r.bundle(v11, 1, false))
	if !strings.Contains(out, "restarts nothing") {
		t.Fatalf("plan: %s", out)
	}
	r.h.installed = map[string]string{pkgCP: "1.0.1"}
	_, out, _ = main(env, "plan", r.bundle(v11, 1, false))
	if !strings.Contains(out, "was not installed") {
		t.Fatalf("plan: %s", out)
	}
}

func TestTheCommandRefusesWhatItCannotParse(t *testing.T) {
	_, env := cmdRig(t)
	if code, out, _ := main(env, "status"); code != 0 || !strings.Contains(out, "last update: none") {
		t.Errorf("status of a host never updated: %d: %s", code, out)
	}
	for _, args := range [][]string{nil, {"upgrade"}, {"plan"}, {"apply"}, {"status", "x"}, {"rollback", "x"}, {"apply", "--force", "b"}} {
		if code, _, stderr := main(env, args...); code != 2 || !strings.Contains(stderr, "usage: osvbng update") {
			t.Errorf("%v: exit %d: %s", args, code, stderr)
		}
	}
	os.WriteFile(filepath.Join(env.KeysDir, "bad.pub"), []byte("garbage"), 0o644)
	if code, _, stderr := main(env, "status"); code != 1 || !strings.Contains(stderr, "bad.pub") {
		t.Errorf("a damaged keys directory: exit %d: %s", code, stderr)
	}
}

func TestBaseAndTheRealHost(t *testing.T) {
	if got := Base("NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n"); got != "ubuntu24.04" {
		t.Fatalf("base %q", got)
	}
	if got := Base(""); got != "" {
		t.Fatalf("base of nothing %q", got)
	}
	if h := Host(); h.StateDir != DefaultStateDir || h.KeysDir != DefaultKeysDir || h.Sys == nil || h.Now == nil || h.Sleep == nil {
		t.Fatalf("host %+v", h)
	}
}
