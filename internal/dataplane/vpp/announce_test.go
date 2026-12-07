// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0044 point 8 on the VPP UP: the operator's announce is the
// activation's announce again, one bng_srg_announce with every
// gateway per encapsulation of the group's sessions; a group not held,
// held backup, with no session, or a call the plugin refuses, is an
// error by name; an unattached driver refuses.
func TestAnnounceSrgRepeatsTheActivationAnnounce(t *testing.T) {
	ctx := context.Background()
	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a group not held announced")
	}
	srg := srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")
	mustApply(t, d, "srg", "srg-1", srg)
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a group with no session announced")
	}
	mustApply(t, d, "ipoe_session", "sess-1", sessionEntityV6("sess-1", "02:00:00:00:00:07"))
	api.calls = nil
	if err := d.AnnounceSrg(ctx, "srg-1"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || api.calls[0] != "srg srg-1 announce 101:100/200/8100:10.1.1.1" {
		t.Fatalf("calls %q", api.calls)
	}
	api.failNext = "announce"
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a refused announce succeeded")
	}
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1"))
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a backup group announced")
	}
	if err := New(slog.Default(), Config{}, nil).AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("an unattached driver announced")
	}
}

// ADR 0083 (ADR 0035): the re-announce covers the group's PPPoE
// sessions, each announced by bng_pppoe with its Echo-Request, before
// the gateways' ARP Announcements, and a group that holds PPPoE
// sessions alone is announced by that call with no gateway list. A
// bng_pppoe from before 2.1 has no such call: none is made, and a
// group with nothing else to announce is refused as before. A call the
// plugin refuses is an error by name.
func TestAnnounceSrgAnnouncesThePPPoESessionsToo(t *testing.T) {
	ctx := context.Background()
	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1"))
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 2 << 16}
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a 2.0 plugin's group with no gateway to announce was announced")
	}
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: pppoeGroupAnnounceVersion}
	api.calls = nil
	if err := d.AnnounceSrg(ctx, "srg-1"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || api.calls[0] != "pppoe announce srg-1" {
		t.Fatalf("calls %q", api.calls)
	}
	mustApply(t, d, "ipoe_session", "sess-1", sessionEntityV6("sess-1", "02:00:00:00:00:07"))
	api.calls = nil
	if err := d.AnnounceSrg(ctx, "srg-1"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 2 || api.calls[0] != "pppoe announce srg-1" || api.calls[1] != "srg srg-1 announce 101:100/200/8100:10.1.1.1" {
		t.Fatalf("calls %q", api.calls)
	}
	api.failNext = "pppoe announce"
	if err := d.AnnounceSrg(ctx, "srg-1"); err == nil {
		t.Fatal("a refused pppoe announce succeeded")
	}
}
