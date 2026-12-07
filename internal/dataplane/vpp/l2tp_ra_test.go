// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
)

// srgCapsL2tpLink is bng_srg 1.7 beside a loaded bng_l2tp: it takes a
// session inside a tunnel as an RA link (ADR 0087 point 6).
func srgCapsL2tpLink() *SrgCapabilities {
	return &SrgCapabilities{APIVersion: 1<<16 | 7, ArpResponder: true, NaResponder: true, RaSender: true, MaxGroups: 4096,
		Replace: true, MultiGroup: true, LocalAddress: true, RaL2tpLink: true}
}

// withL2tpRA is withL2tp with that bng_srg, the group srg-1 and the
// tunnel t-1 (index 10) programmed.
func withL2tpRA(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withL2tp(t)
	d.mu.Lock()
	d.caps.Srg = srgCapsL2tpLink()
	d.mu.Unlock()
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil
	return d, api
}

// lns6 is a dual-stack LNS session as Commit applies it: the SLAAC
// /64, its group, the peer's MRU and the link's RA with no MTU of its
// own.
func lns6(s *upv1.L2TpSession) {
	s.SrgId, s.PppMtu = "srg-1", 1400
	s.Addressing.SlaacPrefix = "2001:db8:3:1::/64"
	s.Ipv6Ra = linkRA()
}

const (
	lns6Add   = "l2tp session add tunnel=10 id=21 peer-id=31 ip=10.9.0.5 slaac=2001:db8:3:1::/64 pd= ip6= table=0 mtu=1400 seq=false dscp=false/0 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0} srg=srg-1"
	lnsRAAdd  = "srg ra l2tp=20 srg=srg-1 interval=6 lifetime=18 hop=64 mtu=1400 m=false o=true dns=[2001:db8::53] dnssl=036c6162076578616d706c6500 prefixes=[{Prefix:2001:db8:3:1::/64 OnLink:false Autonomous:true Valid:120 Preferred:60}]"
	lnsRADel  = "srg ra l2tp=20 srg=srg-1 del"
	lnsSesDel = "l2tp session del tunnel=10 id=21"
)

// ADR 0087 points 6 and 15 and rule 12 at the driver: the link's RA
// follows the session's own add, named by the index that add returned
// and by the session's group, its MTU the session's ppp_mtu when the
// RA states none; a re-assert is no call; a changed RA is the one call
// in place; a change of the session alone leaves the RA alone; the
// entity again without ipv6_ra clears it after the session's add; a
// delete clears the RA before the session goes.
func TestL2tpSessionProgramsTheLinkRaAfterTheSession(t *testing.T) {
	d, api := withL2tpRA(t)
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))
	assertCalls(t, api.calls, []string{lns6Add, lnsRAAdd})

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) {
		s.Ipv6Ra.MaxIntervalSeconds, s.Ipv6Ra.RouterLifetimeSeconds = 10, 30
	}))
	assertCalls(t, api.calls, []string{strings.Replace(lnsRAAdd, "interval=6 lifetime=18", "interval=10 lifetime=30", 1)})

	// The profile's own MTU is sent as it stands.
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) { s.Ipv6Ra.Mtu = 1280 }))
	assertCalls(t, api.calls, []string{strings.Replace(lnsRAAdd, "mtu=1400", "mtu=1280", 1)})

	// A member of the session changed: the one session add on the same
	// index, and the RA bng_srg holds under that index is untouched.
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) {
		s.Ipv6Ra.Mtu = 1280
		s.Addressing.DelegatedPrefix = "2001:db8:300::/48"
	}))
	assertCalls(t, api.calls, []string{strings.Replace(lns6Add, "pd= ", "pd=2001:db8:300::/48 ", 1)})

	// The IPv6 half went: the session narrows in the one add, then the
	// RA is cleared.
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.SrgId, s.PppMtu = "srg-1", 1400 }))
	assertCalls(t, api.calls, []string{strings.Replace(lns6Add, "slaac=2001:db8:3:1::/64", "slaac=", 1), lnsRADel})
	if s := d.l2tpLocked().sessions["s-1"]; s.RA != nil {
		t.Fatal("a session applied without ipv6_ra kept an RA on record")
	}

	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))
	api.calls = nil
	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{lnsRADel, lnsSesDel})
}

// bng_srg sources a link's RA from the group it was given, so a
// session that moves group is the session's add and then the RA's, one
// call each, with the parameters unchanged; another local id is
// another session (rfc2661 section 3.1), whose RA and line leave, RA
// first, before the new session and its RA under the new index.
func TestL2tpLinkRaFollowsTheSessionsGroupAndIdentity(t *testing.T) {
	d, api := withL2tpRA(t)
	mustApply(t, d, "srg", "srg-2", &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
		Id: "srg-2", VirtualMac: "02:00:5e:00:01:02", RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE,
		BackupStrategy: upv1.Srg_BACKUP_STRATEGY_FULL}}})
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) { s.SrgId = "srg-2" }))
	assertCalls(t, api.calls, []string{
		strings.Replace(lns6Add, "srg=srg-1", "srg=srg-2", 1),
		strings.Replace(lnsRAAdd, "srg=srg-1", "srg=srg-2", 1),
	})

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) { s.LocalSessionId = 22 }))
	assertCalls(t, api.calls, []string{
		"srg ra l2tp=20 srg=srg-2 del",
		lnsSesDel,
		strings.Replace(lns6Add, "id=21", "id=22", 1),
		strings.Replace(lnsRAAdd, "l2tp=20", "l2tp=21", 1),
	})
}

// A link RA the plugin refuses is the entity's error; the session line
// stays and the record carries no RA, so the next re-assert retries
// the RA alone. An RA whose removal fails keeps the session held, on a
// delete and on a change of identity alike: the session never leaves
// with its RA still in bng_srg under its index.
func TestL2tpLinkRaFailureIsRetriedAndNeverOutlivesItsSession(t *testing.T) {
	d, api := withL2tpRA(t)
	api.failNext = "srg ra l2tp=20"
	mustFail(t, d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", lns6)), "l2tp_session s-1: link ra")
	if s, ok := d.l2tpLocked().sessions["s-1"]; !ok || s.RA != nil {
		t.Fatalf("session after the refused ra: %+v %v", s, ok)
	}
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))
	assertCalls(t, api.calls, []string{lnsRAAdd})

	api.calls = nil
	api.failNext = "srg ra l2tp=20"
	mustFail(t, d.DeleteEntity("l2tp_session", "s-1"), "link ra")
	assertCalls(t, api.calls, []string{lnsRADel})
	if s, ok := d.l2tpLocked().sessions["s-1"]; !ok || s.RA == nil {
		t.Fatalf("session after the refused removal: %+v %v", s, ok)
	}

	api.calls = nil
	api.failNext = "srg ra l2tp=20"
	mustFail(t, d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, func(s *upv1.L2TpSession) { s.LocalSessionId = 22 })), "link ra")
	assertCalls(t, api.calls, []string{lnsRADel})
	if s := d.l2tpLocked().sessions["s-1"]; s.LocalID != 21 {
		t.Fatalf("the old session forgotten with its line still programmed: %+v", s)
	}
}

// ADR 0022: bng_srg dumps no link RA, so a session adoption found is
// claimed without a call of its own and its RA is asserted under the
// index the plugin holds it by; an identical one in the plugin changes
// nothing there.
func TestL2tpAdoptionClaimsTheSessionAndAssertsTheLinkRa(t *testing.T) {
	d, api := withL2tpRA(t)
	api.l2tpTunnels = map[uint32]l2tpTunnelArgs{4: {Local: "192.0.2.1", Peer: "198.51.100.7", LocalID: 11}}
	api.l2tpSessions = []l2tpHeldSession{{Index: 8, Term: l2tpSessionArgs{TunnelIndex: 4, LocalID: 21, PeerID: 31,
		IPv4: "10.9.0.5", SLAAC: "2001:db8:3:1::/64", MTU: 1400, Group: "srg-1"}}}
	if err := d.adoptL2tp(context.Background(), api, &adoptReport{}); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns6))
	assertCalls(t, api.calls, []string{strings.Replace(lnsRAAdd, "l2tp=20", "l2tp=8", 1)})
}

// adoptedLns is withL2tpRA after an agent restart: bng_l2tp holds the
// tunnel at index 4 and an IPv4 session at index 8, read by adoption
// and claimed by no entity yet; the tunnel's entity has claimed its
// own.
func adoptedLns(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withL2tpRA(t)
	api.l2tpTunnels = map[uint32]l2tpTunnelArgs{4: {Local: "192.0.2.1", Peer: "198.51.100.7", LocalID: 11}}
	api.l2tpSessions = []l2tpHeldSession{{Index: 8, Term: l2tpSessionArgs{TunnelIndex: 4, LocalID: 21, PeerID: 31,
		IPv4: "10.9.0.5", MTU: 1400, Group: "srg-1"}}}
	if err := d.adoptL2tp(context.Background(), api, &adoptReport{}); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil
	return d, api
}

func lns4(s *upv1.L2TpSession) { s.SrgId, s.PppMtu = "srg-1", 1400 }

// An L2TP link's RA is kept in bng_srg by bng_l2tp's session index,
// which the plugin gives to the next session, so one left behind an
// agent restart would be sent into another subscriber's session. The
// claim of an adopted session whose entity carries no ipv6_ra is
// therefore the one delete under its index; a re-assert after it is no
// call (rule 12), and the session's delete is then the session's
// alone.
func TestL2tpAdoptionWithoutIpv6RaClearsTheLinkRaOnce(t *testing.T) {
	d, api := adoptedLns(t)
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns4))
	assertCalls(t, api.calls, []string{"srg ra l2tp=8 srg=srg-1 del"})

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns4))
	assertCalls(t, api.calls, nil)

	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2tp session del tunnel=4 id=21"})
}

// The clear at the claim that fails is the entity's error and is not
// believed: the next apply issues it again, and a delete that comes
// first clears the RA under the index before the session goes.
func TestL2tpAdoptionsFailedClearIsRetriedByTheApplyAndByTheDelete(t *testing.T) {
	d, api := adoptedLns(t)
	api.failNext = "srg ra l2tp=8"
	mustFail(t, d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", lns4)), "l2tp_session s-1: link ra")
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns4))
	assertCalls(t, api.calls, []string{"srg ra l2tp=8 srg=srg-1 del"})

	d, api = adoptedLns(t)
	api.failNext = "srg ra l2tp=8"
	mustFail(t, d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", lns4)), "link ra")
	api.calls = nil
	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg ra l2tp=8 srg=srg-1 del", "l2tp session del tunnel=4 id=21"})
}

// A bng_srg that takes no L2TP link holds no such RA: the claim is no
// call at all, as it is with no bng_srg (TestL2tpAdoptionClaimsWithoutACall).
func TestL2tpAdoptionOnABngSrgWithoutTheL2tpLinkClearsNothing(t *testing.T) {
	d, api := adoptedLns(t)
	d.mu.Lock()
	d.caps.Srg.RaL2tpLink = false
	d.mu.Unlock()
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", lns4))
	assertCalls(t, api.calls, nil)
}

// What this UP refuses of an L2tpSession's ipv6_ra, each by name and
// none reaching VPP: a bng_srg that is absent or takes no L2TP link
// (older, or with no bng_l2tp beside it); a session with no group,
// whose identity is the RA's source; the addressless install at the
// ICCN (ADR 0087 point 1); a session with no ppp_mtu, the MTU the RA
// carries (ADR 0087 point 15); parameters outside rfc4861 6.2.1.
func TestL2tpLinkRaRefusalsByName(t *testing.T) {
	d, api := withL2tpRA(t)
	for name, tc := range map[string]struct {
		srg    *SrgCapabilities
		mutate func(*upv1.L2TpSession)
		want   string
	}{
		"no bng_srg":   {nil, func(*upv1.L2TpSession) {}, "ra_l2tp_link"},
		"no ra sender": {&SrgCapabilities{APIVersion: 1<<16 | 7, RaL2tpLink: true}, func(*upv1.L2TpSession) {}, "ra_l2tp_link"},
		"no l2tp link": {&SrgCapabilities{APIVersion: 1<<16 | 7, NaResponder: true, RaSender: true}, func(*upv1.L2TpSession) {}, "ra_l2tp_link"},
		"no group":     {srgCapsL2tpLink(), func(s *upv1.L2TpSession) { s.SrgId = "" }, "names no srg_id"},
		"no ppp_mtu":   {srgCapsL2tpLink(), func(s *upv1.L2TpSession) { s.PppMtu = 0 }, "no ppp_mtu"},
		"interval":     {srgCapsL2tpLink(), func(s *upv1.L2TpSession) { s.Ipv6Ra.MaxIntervalSeconds = 2 }, "rfc4861 6.2.1"},
	} {
		d.mu.Lock()
		d.caps.Srg = tc.srg
		d.mu.Unlock()
		err := d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", lns6, tc.mutate))
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "l2tp_session s-1: ") {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	assertCalls(t, api.calls, nil)
}

// bng_srg 1.7 on the wire: ra_l2tp_link is read from the capability
// reply, and an L2TP link's bng_srg_ra_config carries l2tp_link, the
// session's index, the group and the MTU, with no PPPoE session id (the
// plugin refuses the two together); its delete names the link alone.
func TestSrgRaConfigEncodesAnL2tpLink(t *testing.T) {
	ctx := context.Background()
	caps, err := querySrgCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_srg.BngSrgCapabilitiesGetReply)
		r.APIVersion, r.RaSender, r.RaL2tpLink = 1<<16|7, true, true
	}})
	if err != nil || !caps.RaL2tpLink {
		t.Fatalf("srg caps %+v, %v", caps, err)
	}

	var sent []*bng_srg.BngSrgRaConfig
	c := newGovppClient(&fakeConn{reply: func(req, _ api.Message) {
		if m, ok := req.(*bng_srg.BngSrgRaConfig); ok {
			sent = append(sent, m)
		}
	}})
	target := raTarget{l2tp: true, l2tpSession: 20, srg: "srg-1"}
	if err := c.SrgRaConfig(ctx, target, &raParams{MaxInterval: 6, RouterLifetime: 18, HopLimit: 64, MTU: 1400,
		Prefixes: []raPrefix{{Prefix: "2001:db8:3:1::/64", Autonomous: true, Valid: 120, Preferred: 60}}}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.SrgRaConfig(ctx, target, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 {
		t.Fatalf("sent %d messages", len(sent))
	}
	if add := sent[0]; !add.IsAdd || !add.L2tpLink || add.L2tpSessionIndex != 20 || add.SrgName != "srg-1" || add.Mtu != 1400 ||
		add.PppoeSessionID != 0 || add.MaxInterval != 6 || add.NPrefixes != 1 || add.PrefixFlags[0] != 0x40 {
		t.Fatalf("add sent %+v", add)
	}
	if del := sent[1]; del.IsAdd || !del.L2tpLink || del.L2tpSessionIndex != 20 || del.PppoeSessionID != 0 {
		t.Fatalf("delete sent %+v", del)
	}
}
