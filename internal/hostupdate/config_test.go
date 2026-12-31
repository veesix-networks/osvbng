// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/gnmi"
)

// served is a control plane's configuration behind its gNMI listener
// on loopback, with the settings file that names the listener. Its
// datastore has no verifier, as a release from before a rule has not.
func served(t *testing.T) (*config.Datastore, string) {
	t.Helper()
	s, err := builtin.Schema()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := config.Open(slog.Default(), s, config.DatastoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv := gnmi.New(slog.Default(), ds, gnmi.Options{})
	t.Cleanup(srv.Close)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	srv.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	env := filepath.Join(t.TempDir(), "cp.env")
	text := `OSVBNG_CP_ARGS="-listen=127.0.0.1:9500 -gnmi-listen=` + lis.Addr().String() + ` -gnmi-insecure-loopback -data=/var/lib/osvbng-cp"` + "\n"
	if err := os.WriteFile(env, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return ds, env
}

// #1072: the plan reads the running configuration from the control
// plane that is up and holds it to this command's release. A control
// plane nothing was committed to passes; the lab's configuration,
// whose circuit is on a grouped port, passes; the same one with the
// group gone, which a release before the rule took, is refused with
// the circuit and its port named.
func TestTheRunningConfigurationIsReadFromTheControlPlaneAndHeldToThisRelease(t *testing.T) {
	ds, env := served(t)
	read := RunningConfig(env)
	doc, err := read(ctx)
	if err != nil || CheckConfig(doc) != nil {
		t.Fatalf("an empty control plane: %v, %v", err, CheckConfig(doc))
	}
	if _, err := ds.SeedFile("../../tests/01-ipoe-punt/config/cp/config.json"); err != nil {
		t.Fatal(err)
	}
	if doc, err = read(ctx); err != nil || len(doc) == 0 {
		t.Fatalf("read %d bytes: %v", len(doc), err)
	}
	if err := CheckConfig(doc); err != nil {
		t.Fatalf("a circuit on a grouped port: %v", err)
	}
	c, err := ds.Enter("op")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Tree().Delete(config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up-lab-1]/config/logical-port")); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Commit(config.CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	if doc, err = read(ctx); err != nil {
		t.Fatal(err)
	}
	err = CheckConfig(doc)
	if !errors.Is(err, config.ErrInvalid) || !strings.Contains(err.Error(), `circuit ac-1: port "access0" of user-plane up-lab-1 is in no resilience-group`) {
		t.Fatalf("a circuit on a port in no group: %v", err)
	}
}

// A control plane that does not answer is the read's error, and the
// listener is the one the settings file names, osvbng-cp's default
// when it names none.
func TestTheListenerIsTheSettingsFiles(t *testing.T) {
	for env, want := range map[string]string{
		`OSVBNG_CP_ARGS="-listen=10.0.0.1:9500 -gnmi-listen=127.0.0.1:9440 -data=/d"`: "127.0.0.1:9440",
		`OSVBNG_CP_ARGS='--gnmi-listen=[::1]:9339'`:                                   "[::1]:9339",
		`OSVBNG_CP_ARGS="-listen=10.0.0.1:9500"`:                                      "127.0.0.1:9339",
		``:                                                                            "127.0.0.1:9339",
	} {
		if got := GNMIListen(env); got != want {
			t.Errorf("%q: %s, want %s", env, got, want)
		}
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close()
	env := filepath.Join(t.TempDir(), "cp.env")
	os.WriteFile(env, []byte("OSVBNG_CP_ARGS=\"-gnmi-listen="+addr+"\"\n"), 0o644)
	if _, err := RunningConfig(env)(ctx); err == nil {
		t.Fatal("a control plane that is not there was read")
	}
	os.WriteFile(env, []byte("OSVBNG_CP_ARGS=\"-gnmi-listen=nowhere\"\n"), 0o644)
	if _, err := RunningConfig(env)(ctx); err == nil {
		t.Fatal("a listener that is no address was read")
	}
}

// The plan says what the release refuses and the command exits 1 with
// the plan printed; a configuration that could not be read is said
// and refuses nothing, since apply makes the check from the store; an
// update that puts no new control plane over one asks nothing.
func TestThePlanRefusesAConfigurationTheReleaseDoesNotTake(t *testing.T) {
	r, env := cmdRig(t)
	asked := 0
	env.Running = func(context.Context) ([]byte, error) { asked++; return []byte(`{}`), nil }
	env.Check = func([]byte) error {
		return errors.New("candidate is not a valid configuration: circuit-in-a-group: circuit ac-1: port \"access0\" of user-plane up-1 is in no resilience-group")
	}
	later := r.bundle(v11, 1, false)
	code, out, stderr := main(env, "plan", later)
	if code != 1 || !strings.Contains(out, "osvbng 1.0.1 over 1.0.0") ||
		!strings.Contains(out, "osvbng 1.0.1 refuses the running configuration:\n  candidate is not a valid configuration: circuit-in-a-group: circuit ac-1") ||
		!strings.Contains(stderr, "an update to it is refused") {
		t.Fatalf("exit %d:\n%s\n%s", code, out, stderr)
	}
	if r.h.called("systemctl") || r.h.called("apt-get install -y") {
		t.Fatalf("the plan changed the host: %v", r.h.calls)
	}

	env.Check = func([]byte) error { return nil }
	if code, out, stderr := main(env, "plan", later); code != 0 || strings.Contains(out, "running configuration") {
		t.Fatalf("a configuration the release takes, exit %d:\n%s\n%s", code, out, stderr)
	}

	env.Running = func(context.Context) ([]byte, error) { return nil, errors.New("connection refused") }
	code, out, stderr = main(env, "plan", later)
	if code != 0 || !strings.Contains(out, "was not held to osvbng 1.0.1, the control plane did not give it: connection refused") ||
		!strings.Contains(out, "`osvbng update apply` checks it before it installs anything") {
		t.Fatalf("a control plane that does not answer, exit %d:\n%s\n%s", code, out, stderr)
	}

	// The same release again changes no control plane.
	asked = 0
	env.Running = func(context.Context) ([]byte, error) { asked++; return nil, nil }
	if code, _, stderr := main(env, "plan", r.bundle(v10, 1, false)); code != 0 || asked != 0 {
		t.Fatalf("exit %d, asked %d: %s", code, asked, stderr)
	}
}
