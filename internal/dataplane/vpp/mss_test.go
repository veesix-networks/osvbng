// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
)

func clamp(s *upv1.ServiceBundle) *upv1.ServiceBundle {
	if s == nil {
		s = &upv1.ServiceBundle{}
	}
	s.MssClamp = &upv1.MssClamp{Enabled: true, Ipv4Mss: 1452, Ipv6Mss: 1432}
	return s
}

// ADR 0043 point 3 at the driver: the entity's MssClamp becomes the
// plugin's two values on both session plugins; a disabled or absent
// clamp programs 0 and 0; an enabled clamp on a plugin whose capability
// lacks it is refused by name; a value above a u16 is refused.
func TestMssClampIsProgrammedOnBothPluginsAndRefusedWithoutTheCapability(t *testing.T) {
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.Pppoe.MssClamp = true
	d.caps.Ipoe = ipoeCaps()
	d.caps.Ipoe.MssClamp = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) { s.Services = clamp(s.Services) })); err != nil {
		t.Fatal(err)
	}
	ipoe := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "ipoe-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:08",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
		Services:   &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: true, Ipv4Mss: 1460, Ipv6Mss: 1440}},
	}}}
	if err := d.ApplyEntity("ipoe_session", "ipoe-1", ipoe); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 mtu=1492 mss=1452/1432 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9}",
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.11 table=0 mss=1460/1440",
	})

	// The clamp disabled: a new shape, the one add with 0 and 0.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) {
		s.Services = &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: false, Ipv4Mss: 1452}}
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoeAdd})

	// A value the plugin cannot hold is the CP's error.
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.PppoeSessionId = 43
		s.Services = &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: true, Ipv4Mss: 70000}}
	})); err == nil || !strings.Contains(err.Error(), "not a 16 bit MSS") {
		t.Fatalf("oversized clamp: %v", err)
	}

	// Plugins without the capability refuse an enabled clamp by name and
	// take a disabled one.
	d.mu.Lock()
	d.caps.Pppoe.MssClamp = false
	d.caps.Ipoe.MssClamp = false
	d.mu.Unlock()
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.PppoeSessionId = 43
		s.Services = clamp(nil)
	})); err == nil || !strings.Contains(err.Error(), "bng_pppoe that does not clamp the MSS") {
		t.Fatalf("pppoe without the capability: %v", err)
	}
	if err := d.ApplyEntity("ipoe_session", "ipoe-2", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "ipoe-2", AcId: "ac-1", ClientMac: "02:00:00:00:00:09",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.12"}, Services: clamp(nil),
	}}}); err == nil || !strings.Contains(err.Error(), "bng_ipoe that does not clamp the MSS") {
		t.Fatalf("ipoe without the capability: %v", err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.PppoeSessionId = 43
		s.Services = &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: false}}
	})); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || strings.Contains(api.calls[0], "mss=") {
		t.Fatalf("disabled clamp on a plugin without it: %v", api.calls)
	}
}

// The dump carries the values back (rule 10's adoption after an agent
// restart): a session the plugin holds with the clamp is claimed by an
// entity carrying the same clamp with no call, and pppoeDetailOf reads
// the two fields.
func TestMssClampIsAdoptedFromTheDump(t *testing.T) {
	det := pppoeDetailOf(&bng_pppoe.BngPppoeSessionDetails{SessionID: 42, PppMtu: 1492, Mss4: 1452, Mss6: 1432})
	if det.MSS4 != 1452 || det.MSS6 != 1432 {
		t.Fatalf("dump read %+v", det)
	}

	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	api.pppoeSessions = []pppoeDetail{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", MTU: 1492, MSS4: 1452, MSS6: 1432,
		Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}}
	api.ipoeSessions = []ipoeDetail{{ClientMAC: "02:00:00:00:00:08", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.11", MSS4: 1460, MSS6: 1440}}
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 2, LcpEchoOffload: true, MssClamp: true}
	d.caps.Ipoe = &IpoeCapabilities{APIVersion: 1<<16 | 2, IPv4: true, AntiSpoof: true, MssClamp: true}
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) { s.Services = clamp(s.Services) })); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "ipoe-1", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "ipoe-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:08",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
		Services:   &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: true, Ipv4Mss: 1460, Ipv6Mss: 1440}},
	}}}); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
}
