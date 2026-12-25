// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dataplane

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/mock"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp"
)

// The selector is the only place that names a dataplane (arch rule):
// each name builds its driver from the shared settings string, and
// anything else is refused with the list of what exists.
func TestOpenSelectsByName(t *testing.T) {
	d, err := Open(slog.Default(), "mock", "demo-punt=1s", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.(*mock.Driver); !ok {
		t.Fatalf("mock built %T", d)
	}
	d, err = Open(slog.Default(), "vpp", "main-core=1,host-ports=eth1:access0", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.(*vpp.Driver); !ok {
		t.Fatalf("vpp built %T", d)
	}
	_, err = Open(slog.Default(), "linux", "", nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), `unknown dataplane "linux" (mock, vpp, nosaic)`) {
		t.Fatalf("unknown: %v", err)
	}
	_, err = Open(slog.Default(), "mock", "garbage", nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "is not key=value") {
		t.Fatalf("malformed settings: %v", err)
	}
}

// Logged traces the apply, delete and inject of whatever driver it
// wraps and changes nothing else about it.
func TestLoggedTracesAndDelegates(t *testing.T) {
	inner, err := Open(slog.Default(), "mock", "", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	// The traces are per entity and per frame, so debug only (logging
	// rule 3): at info they log nothing and still delegate.
	quiet := Logged(slog.New(slog.NewTextHandler(&buf, nil)), inner)
	if err := quiet.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-0"}}}); err != nil || buf.Len() != 0 {
		t.Fatalf("info-level inject: %v %q", err, buf.String())
	}
	d := Logged(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), inner)
	e := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}
	if err := d.ApplyEntity("vrf", "vrf-1", e); err != nil || !inner.(*mock.Driver).Has("vrf", "vrf-1") {
		t.Fatalf("apply not delegated: %v", err)
	}
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}}, Payload: []byte{1, 2}}); err != nil || len(inner.(*mock.Driver).Injected()) != 2 {
		t.Fatalf("inject not delegated: %v", err)
	}
	if err := d.DeleteEntity("vrf", "vrf-1"); err != nil || inner.(*mock.Driver).Has("vrf", "vrf-1") {
		t.Fatalf("delete not delegated: %v", err)
	}
	if len(d.SessionCounters([][2]string{{"vrf", "vrf-1"}})) != 0 || d.Capabilities().GetDataplane() != "mock" || !d.Capabilities().GetServerCpri() {
		t.Fatal("promoted methods")
	}
	// A routed inject (ADR 0039 point 2) names the instance, not a circuit.
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_NetworkInstance{NetworkInstance: "vrf-1"}, Payload: []byte{0x45, 0, 0}}); err != nil || len(inner.(*mock.Driver).Injected()) != 3 {
		t.Fatalf("routed inject not delegated: %v", err)
	}
	for _, line := range []string{`msg=apply type=vrf id=vrf-1`, `msg=delete type=vrf id=vrf-1`, `msg=inject ac=ac-1 bytes=2`, `msg=inject network_instance=vrf-1 bytes=3`} {
		if !strings.Contains(buf.String(), line) {
			t.Fatalf("no %q in\n%s", line, buf.String())
		}
	}
}
