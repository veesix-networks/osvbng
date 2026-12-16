// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// withIpoeBfd is a driver over a bng_ipoe that runs subscriber BFD
// (api 1.10: the session and the per-group gate).
func withIpoeBfd(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.Bfd, d.caps.Ipoe.GroupGate = true, true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	return d, api
}

func bfdSession(id, ip string, bfd *upv1.SubscriberBfd) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: id, AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip},
		Bfd:        bfd,
	}}}
}

func bfdOf(discriminator, tx uint32) *upv1.SubscriberBfd {
	return &upv1.SubscriberBfd{LocalDiscriminator: discriminator, LocalAddress: "10.1.1.1",
		DesiredMinTxMs: tx, RequiredMinRxMs: 1000, DetectMultiplier: 3}
}

// ADR 0109 point 8 at the driver, under rule 12: the entity's BFD
// member rides the session's one add, an unchanged re-assert is no
// call, a timer change and the member leaving are each one add in
// place, and nothing is ever deleted to change it.
func TestIpoeSessionBfdIsOneUpsert(t *testing.T) {
	d, api := withIpoeBfd(t)
	const base = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0"
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(0x1234, 1000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{base + " bfd=4660@10.1.1.1 1000/1000/3 group="})
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(0x1234, 1000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(0x1234, 2000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{base + " bfd=4660@10.1.1.1 2000/1000/3 group="})
	// A CoA turned BFD off: the member is absent and the session is
	// re-added in place without it.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", nil)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{base})
	if _, ok := d.circuits.ipoeIDByBfd(bfdKey{101, "10.1.1.10"}); ok {
		t.Fatal("a session without bfd is still named by its bfd identity")
	}
}

// What a member cannot hold is refused by name, with nothing sent: a
// plugin that runs no BFD (the CP ignored the Hello), a session with no
// IPv4 address (rfc5881 section 2), a zero discriminator or multiplier
// (rfc5880 6.8.1).
func TestIpoeSessionBfdRefusals(t *testing.T) {
	d, api := withIpoeBfd(t)
	api.calls = nil
	noV4 := bfdSession("sess-2", "", bfdOf(7, 1000))
	noV4.GetIpoeSession().Addressing = &upv1.SubscriberAddressing{Ipv6Address: "2001:db8::10"}
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = true
	d.mu.Unlock()
	big := bfdOf(7, 1000)
	big.DetectMultiplier = 256
	for name, c := range map[string]struct {
		e    *upv1.Entity
		want string
	}{
		"no ipv4":            {noV4, "without an IPv4 address"},
		"zero discriminator": {bfdSession("sess-2", "10.1.1.11", bfdOf(0, 1000)), "zero discriminator"},
		"multiplier":         {bfdSession("sess-2", "10.1.1.11", big), "multiplier outside"},
	} {
		if err := d.ApplyEntity("ipoe_session", "sess-2", c.e); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	d.mu.Lock()
	d.caps.Ipoe.Bfd = false
	d.mu.Unlock()
	if err := d.ApplyEntity("ipoe_session", "sess-2", bfdSession("sess-2", "10.1.1.11", bfdOf(7, 1000))); err == nil || !strings.Contains(err.Error(), "runs none") {
		t.Fatalf("bfd without the capability: %v", err)
	}
	assertCalls(t, api.calls, nil)
	if d.Capabilities().GetIpoeBfd() {
		t.Fatal("ipoe_bfd advertised without the plugin's bfd")
	}
	d.mu.Lock()
	d.caps.Ipoe.Bfd = true
	d.mu.Unlock()
	if !d.Capabilities().GetIpoeBfd() {
		t.Fatal("ipoe_bfd not advertised with the session and the gate")
	}
}

// ADR 0109 point 4 at the driver: a group that is backup here is marked
// backup in bng_ipoe, a switchover is one gate call each way, a state
// already held is none, and the session names its group at its add. The
// gate the plugin holds is read at adoption.
func TestIpoeBfdGateFollowsTheGroup(t *testing.T) {
	d, api := withIpoeBfd(t)
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "ipoe gate"), []string{"ipoe gate srg-1 backup=true"})
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000))); err != nil {
		t.Fatal(err)
	}
	if adds := filterCalls(api.calls, "ipoe add"); len(adds) != 1 || !strings.HasSuffix(adds[0], " bfd=9@10.1.1.1 1000/1000/3 group=srg-1") {
		t.Fatalf("adds %v", adds)
	}
	// A backup's session is idle: its status is not reported, its
	// reflected probes are (they are traffic counters' kin).
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, ProbeReflected: 4,
		Bfd: bfdHeld{Enabled: true, State: 1, LocalDiscr: 9}}}
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetBfd() != nil || c.GetProbeReflectedPackets() != 4 {
		t.Fatalf("a backup's counters: %v %v", c, ok)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "ipoe gate"), []string{"ipoe gate srg-1 backup=false"})
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, filterCalls(api.calls, "ipoe gate"), nil)

	// Active: the status as the plugin holds it, in the contract's
	// terms (its states are the wire's moved up by one).
	api.ipoeCounters[0].Bfd = bfdHeld{Enabled: true, State: 3, RemoteState: 3, LocalDiscr: 9, RemoteDiscr: 77,
		TxIntervalUs: 1000000, DetectionTimeUs: 3000000, DetectMult: 3, RemoteDetectMult: 3,
		LastChangeSecondsAgo: 5, RxPackets: 10, TxPackets: 11, RxDropped: 1, DownCount: 2}
	c, ok := sessionCounters(d, "ipoe_session", "sess-1")
	st := c.GetBfd()
	if !ok || st.GetState() != upv1.BfdStatus_STATE_UP || st.GetRemoteState() != upv1.BfdStatus_STATE_UP ||
		st.GetLocalDiscriminator() != 9 || st.GetRemoteDiscriminator() != 77 ||
		st.GetTransmitIntervalUs() != 1000000 || st.GetDetectionTimeUs() != 3000000 ||
		st.GetDetectMultiplier() != 3 || st.GetRemoteDetectMultiplier() != 3 || st.GetLastChangeNs() == 0 ||
		st.GetRxPackets() != 10 || st.GetTxPackets() != 11 || st.GetRxDropped() != 1 || st.GetDownCount() != 2 {
		t.Fatalf("status %v %v", st, ok)
	}

	// Adoption: the gate as the plugin holds it, so a group already
	// backup there costs no call and one that is not costs one.
	api.ipoeBackupGroups = []string{"srg-9"}
	d.groupMu.Lock()
	err := d.adoptIpoeGates(context.Background(), api)
	held := d.ipoeGated["srg-9"] && !d.ipoeGated["srg-1"]
	d.groupMu.Unlock()
	if err != nil || !held {
		t.Fatalf("adopted gates: %v %v", err, held)
	}
	api.failDump = "ipoe_groups"
	d.groupMu.Lock()
	err = d.adoptIpoeGates(context.Background(), api)
	d.groupMu.Unlock()
	if err == nil {
		t.Fatal("a failed group dump adopted")
	}
}

// BFD-47 (rfc5880 6.8.15) at the driver: a session the agent's restore
// puts back into a dataplane that held none is added as one that
// follows a forwarding plane reset and reported Down with Diag 4. A
// session added at any other time is not, and neither is one the
// dataplane still held: its re-assert is no call at all.
func TestIpoeBfdAfterADataplaneRestartStartsWithDiag4(t *testing.T) {
	d, api := withIpoeBfd(t)
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	const add = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=%s table=0 bfd=%d@10.1.1.1 1000/1000/3 group=%s"
	api.calls = nil
	d.restoringLost.Store(true)
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{fmt.Sprintf(add, "10.1.1.10", 9, " reset")})
	if len(got) != 1 || got[0].GetBfd().GetState() != upv1.BfdStatus_STATE_DOWN || got[0].GetBfd().GetLocalDiagnostic() != 4 ||
		got[0].GetDetail() != "bfd installed after a dataplane restart, waiting for the gateway" {
		t.Fatalf("install event after a restart %v", got)
	}
	// Held already: the restore's re-assert adds nothing and says nothing.
	api.calls, got = nil, nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if len(got) != 0 {
		t.Fatalf("a held session reported %v", got)
	}
	// The restore is over: a subscriber admitted now was never reset.
	d.restoringLost.Store(false)
	if err := d.ApplyEntity("ipoe_session", "sess-2", bfdSession("sess-2", "10.1.1.11", bfdOf(10, 1000))); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{fmt.Sprintf(add, "10.1.1.11", 10, "")})
	if len(got) != 1 || got[0].GetBfd().GetLocalDiagnostic() != 0 || got[0].GetDetail() != "bfd installed, waiting for the gateway" {
		t.Fatalf("install event %v", got)
	}
}

// A state change the plugin reports becomes the contract's BFD_STATE
// with the status after it; one for a session this driver does not hold
// is counted and dropped (rule 5).
func TestIpoeBfdStateChangesBecomeSessionEvents(t *testing.T) {
	d, api := withIpoeBfd(t)
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000))); err != nil {
		t.Fatal(err)
	}
	// The install is reported at once, Down and waiting for the gateway
	// (rfc5880 6.8.1), with no call; a re-assert reports nothing.
	if len(got) != 1 || got[0].GetBfd().GetState() != upv1.BfdStatus_STATE_DOWN || got[0].GetBfd().GetPreviousState() != upv1.BfdStatus_STATE_UNSPECIFIED ||
		got[0].GetBfd().GetLocalDiscriminator() != 9 || got[0].GetBfd().GetRemoteDiscriminator() != 0 {
		t.Fatalf("install event %v", got)
	}
	if err := d.ApplyEntity("ipoe_session", "sess-1", bfdSession("sess-1", "10.1.1.10", bfdOf(9, 1000))); err != nil || len(got) != 1 {
		t.Fatalf("a re-assert reported: %v %v", err, got)
	}
	got = nil
	// The rest of the status is read from the session at the change.
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"},
		Bfd: bfdHeld{Enabled: true, State: 1, LocalDiscr: 9, RemoteDiscr: 77, DetectMult: 3, RemoteDetectMult: 5, DownCount: 1}}}
	api.bfdEvents = make(chan ipoeBfdEvent, 4)
	d.watchIpoeBfd(context.Background(), api)
	// Up to Down by the detection time (rfc5880 6.8.4: Diag 1).
	api.bfdEvents <- ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, State: 1, PreviousState: 3, RemoteState: 3, LocalDiag: 1}
	api.bfdEvents <- ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.99"}, State: 3}
	close(api.bfdEvents)
	waitFor(t, "the events", func() bool { return d.Stats().EventsUnknown == 1 && d.Stats().EventsForwarded == 1 })
	if len(got) != 1 {
		t.Fatalf("events %v", got)
	}
	e, st := got[0], got[0].GetBfd()
	if e.GetSessionId() != "sess-1" || e.GetType() != upv1.SessionEvent_TYPE_BFD_STATE || e.GetUpLocalTimeNs() == 0 ||
		e.GetDetail() != "bfd Up to Down, diagnostic 1" ||
		st.GetState() != upv1.BfdStatus_STATE_DOWN || st.GetPreviousState() != upv1.BfdStatus_STATE_UP ||
		st.GetRemoteState() != upv1.BfdStatus_STATE_UP || st.GetLocalDiagnostic() != 1 ||
		st.GetLocalDiscriminator() != 9 || st.GetDetectMultiplier() != 3 || st.GetLastChangeNs() == 0 ||
		st.GetRemoteDiscriminator() != 77 || st.GetRemoteDetectMultiplier() != 5 || st.GetDownCount() != 1 {
		t.Fatalf("event %v", e)
	}
	// A read that fails leaves the event with what the plugin said.
	api.failDump = "ipoe_counters"
	d.onIpoeBfd(ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, State: 3, PreviousState: 2, RemoteState: 3})
	if last := got[len(got)-1].GetBfd(); last.GetState() != upv1.BfdStatus_STATE_UP || last.GetLocalDiscriminator() != 9 || last.GetRemoteDiscriminator() != 0 {
		t.Fatalf("event without a read %v", last)
	}
	api.failDump = ""
	// No agent hook: counted, nothing else; a watch the plugin refuses
	// is logged and the epoch goes on without events.
	d.cfg.OnSessionEvent = nil
	d.onIpoeBfd(ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, State: 2, PreviousState: 1})
	if d.Stats().EventsForwarded != 3 {
		t.Fatalf("stats %+v", d.Stats())
	}
	api.watchErr = errors.New("no events here")
	d.watchIpoeBfd(context.Background(), api)
	// The names and the numbers of rfc5880 4.1.
	for wire, want := range map[uint8]string{0: "AdminDown", 1: "Down", 2: "Init", 3: "Up", 4: "state 4"} {
		if got := bfdStateName(wire); got != want {
			t.Fatalf("state %d is %q", wire, got)
		}
	}
	if bfdStateProto(0) != upv1.BfdStatus_STATE_ADMIN_DOWN || bfdStateProto(4) != upv1.BfdStatus_STATE_UNSPECIFIED {
		t.Fatal("state numbers")
	}
}
