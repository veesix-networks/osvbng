// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// takeover ends the station's leader and starts the next one over the
// same tree, journal and user plane, a few seconds later.
func (st *station) takeover() {
	st.t.Helper()
	st.stop()
	st.life(st.now().Add(5 * time.Second))
}

// liveRecords is how many tunnel records the journal holds.
func liveRecords(t *testing.T, st *station) int {
	t.Helper()
	live := map[string]bool{}
	if err := st.j.Replay(journalv1.Kind_KIND_L2TP_TUNNEL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(live, rec.GetKey())
		} else {
			live[rec.GetKey()] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return len(live)
}

// ADR 0070 points 5 and 6 (design "The journal", "Resilience
// contract": what survives a CP takeover): a new leader resumes an
// established tunnel from its record and sends a Hello on it at once;
// its sessions are the ones whose contexts hold l2tp evidence naming
// it, still installed with their bridge members. From there the
// tunnel is as it was: the subscriber's end sends the CDN, the LNS's
// CDN ends a session through the routine with its cause, a new
// session joins the tunnel, and its Call Serial Number is above every
// one the old leader gave out (design choice 3: "A restart or a
// takeover starts at the stored top").
func TestATakeoverResumesAnEstablishedTunnelAndItsSessions(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first, second := st.handOff(firstMAC), st.handOff(secondMAC)
	ev1 := st.established(first)
	ev2 := st.established(second)
	tunnel := ev1.GetTunnelId()
	a.take()

	st.takeover()
	st.eventually("the Hello reaches the LNS", func() bool { return a.waiting() == 1 })
	if got := a.kinds(); got != "HELLO" {
		t.Fatalf("after the takeover the LNS heard %q", got)
	}
	st.settled()
	snap := st.held(tunnel).t.snapshot()
	if st.counter("tunnels-restored") != 1 || st.sessions() != 2 || snap.state != tunnelEstablished || snap.sessions != 2 || snap.peerTunnelID != a.idOf(tunnel) {
		t.Fatalf("restored %d tunnels with %d sessions: %+v", st.counter("tunnels-restored"), st.sessions(), snap)
	}
	if m := st.plane.session(first).GetL2Tp(); m.GetTunnelId() != tunnel || m.GetLocalSessionId() != ev1.GetLocalSessionId() {
		t.Fatalf("the member after the takeover %+v", m)
	}
	if len(st.fe.ended()) != 0 {
		t.Fatalf("the takeover ended %+v", st.fe.ended())
	}

	// The subscriber's end.
	if err := st.pipe.Terminate(first, userRequest); err != nil {
		t.Fatal(err)
	}
	st.eventually("the CDN reaches the LNS", func() bool { return a.waiting() == 1 })
	cdn := heardOf(t, a, msgCDN)
	wantU16(t, cdn, attrAssignedSessionID, uint16(ev1.GetLocalSessionId()))
	if cdn.h.sessionID != uint16(ev1.GetPeerSessionId()) {
		t.Fatalf("the CDN's header names session %d", cdn.h.sessionID)
	}
	// The LNS's end: the restored session has no Handoff, so the
	// routine is reached through the core.
	st.cdn(a, ev2, cdnAdministrative)
	st.endedWith(second, adminReset)
	st.settled()
	if st.sessions() != 0 || st.plane.session(second) != nil {
		t.Fatal("the restored session is still held")
	}
	// A new session joins the resumed tunnel.
	ev3 := st.established(st.handOff("02:00:00:00:00:03"))
	if ev3.GetTunnelId() != tunnel || ev3.GetCallSerialNumber() <= ev2.GetCallSerialNumber() || ev3.GetCallSerialNumber() < callSerialBlock {
		t.Fatalf("after the takeover a session got %+v, the last serial before it was %d", ev3, ev2.GetCallSerialNumber())
	}
	if st.counter("tunnels-opened") != 0 {
		t.Fatal("the new leader opened a tunnel beside the one it resumed")
	}
}

// ADR 0070 point 5 ("a session still in ICRQ, ICRP or ICCN, is
// withdrawn, never resumed"; ADR 0077 point 1: nothing of the link's
// record is restored): a call that was in its exchange at the
// takeover is withdrawn by its tunnel, and its session, which holds
// no l2tp evidence, is ended through the routine with Lost Service.
// The established session beside it and the tunnel are untouched.
func TestATakeoverWithdrawsACallInItsExchange(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first := st.handOff(firstMAC)
	ev := st.established(first)
	a.take()
	a.mu.Lock()
	a.holds = true
	a.mu.Unlock()
	second := st.handOff(secondMAC)
	st.eventually("the ICRQ reaches the LNS", func() bool { return a.waiting() == 1 })
	st.settled()

	st.takeover()
	st.endedWith(second, lostService)
	st.eventually("the Hello reaches the LNS", func() bool { return a.waiting() == 2 })
	st.settled()
	// The record held no session id of the LNS's for the call, so the
	// LNS is sent the Hello and no CDN (row S35).
	if got := a.kinds(); got != "ICRQ HELLO" {
		t.Fatalf("the LNS heard %q", got)
	}
	if st.sessions() != 1 || st.plane.session(second) != nil || st.plane.session(first).GetL2Tp() == nil || len(st.fe.ended()) != 1 {
		t.Fatalf("%d sessions held, endings %+v", st.sessions(), st.fe.ended())
	}
	if snap := st.held(ev.GetTunnelId()).t.snapshot(); snap.state != tunnelEstablished || snap.sessions != 1 {
		t.Fatalf("the resumed tunnel %+v", snap)
	}
}

// ADR 0070 point 5 ("A tunnel still in SCCRQ, SCCRP or SCCCN ... is
// withdrawn, never resumed ... and the entity is deleted"): the
// record and the entity go, and the session that waited on the tunnel
// is ended through the routine.
func TestATakeoverWithdrawsATunnelInItsExchange(t *testing.T) {
	st := newStation(t, twoLNS())
	tunnel := waitingOn(t, st)
	st.settled()
	st.takeover()
	st.endedWith(keyOf(firstMAC), lostService)
	st.eventually("the withdrawn tunnel's entity is deleted", func() bool { return st.plane.tunnel(tunnel) == nil })
	st.settled()
	if left := liveRecords(t, st); left != 0 {
		t.Fatalf("%d tunnel record(s) after the withdrawal", left)
	}
	if st.held(tunnel) != nil || st.counter("tunnels-restored") != 0 || st.sessions() != 0 {
		t.Fatal("the withdrawn tunnel is held")
	}
}

// ADR 0070 point 2 (component.go, Restore): a tunnel's record is
// deleted before its entity is, so a leader that died between the two
// left an entity no record names. The next leader deletes it, and
// keeps the entity of the tunnel whose record it resumed, with its
// session.
func TestARestoreRemovesATunnelEntityNoRecordNames(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first := st.handOff(firstMAC)
	ev := st.established(first)
	tunnel := ev.GetTunnelId()
	a.take()
	st.stop()
	// What the dead leader left: the entity of a tunnel whose record it
	// had deleted.
	const left = "l2tp-left-behind"
	if _, err := st.plane.Apply([]*upv1.Entity{{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{
		Id: left, SrgId: "srg-1", LocalIp: "192.0.2.1", PeerIp: lnsB, LocalTunnelId: 7}}}}, nil); err != nil {
		t.Fatal(err)
	}

	st.life(st.now().Add(5 * time.Second))
	// The restore is over when life returns.
	if st.plane.tunnel(left) != nil {
		t.Fatal("the entity no record names is still placed")
	}
	var deleted []string
	for _, ap := range st.plane.history() {
		if ap.entity == nil && ap.typ == entityTypeTunnel {
			deleted = append(deleted, ap.id)
		}
	}
	if len(deleted) != 1 || deleted[0] != left {
		t.Fatalf("tunnel entities deleted %v", deleted)
	}
	st.eventually("the Hello reaches the LNS", func() bool { return a.waiting() == 1 })
	st.settled()
	if st.plane.tunnel(tunnel) == nil || st.plane.session(first).GetL2Tp().GetTunnelId() != tunnel || len(st.fe.ended()) != 0 {
		t.Fatal("the resumed tunnel's entity or its session went with it")
	}
	if snap := st.held(tunnel).t.snapshot(); snap.state != tunnelEstablished || snap.sessions != 1 || st.counter("tunnels-restored") != 1 {
		t.Fatalf("the resumed tunnel %+v", snap)
	}
}

// component.go, resume and Restore: a record that cannot be resumed
// (its tunnel profile left the tree) is removed, its session is ended
// through the routine, and its entity is deleted after the session's,
// which names it: the plugin refuses a tunnel that still holds
// sessions.
func TestAnUnresumableTunnelsEntityGoesAfterItsSessions(t *testing.T) {
	st := newStation(t, twoLNS())
	first := st.handOff(firstMAC)
	tunnel := st.established(first).GetTunnelId()
	st.stop()
	var rec *journalv1.Record
	if err := st.j.Replay(journalv1.Kind_KIND_L2TP_TUNNEL, func(r *journalv1.Record) error {
		rec = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec.GetL2TpTunnel().TunnelProfile = "deleted"
	if _, err := st.j.Append(rec); err != nil {
		t.Fatal(err)
	}

	st.life(st.now().Add(5 * time.Second))
	st.endedWith(first, lostService)
	var deleted []string
	for _, ap := range st.plane.history() {
		if ap.entity == nil && (ap.typ == entityTypeTunnel || ap.typ == "pppoe_session") {
			deleted = append(deleted, ap.id)
		}
	}
	if got, want := strings.Join(deleted, " "), pipeline.SessionID(first)+" "+tunnel; got != want {
		t.Fatalf("deleted %q, want the session and then its tunnel %q", got, want)
	}
	if left := liveRecords(t, st); left != 0 || st.held(tunnel) != nil || st.sessions() != 0 {
		t.Fatalf("%d tunnel record(s) left", left)
	}
}

// The secret of a resumed tunnel (component.go, resume; ADR 0070
// point 1: the record holds none). A configured set entry names it
// again, so a takeover over the same tree hides as before. When the
// entries that would open the tunnel no longer agree on one, the
// tunnel resumes without it and a new session on it carries no proxy
// authentication AVP, which it could not hide; proxy LCP still goes.
func TestAResumedTunnelWithoutItsSecretSendsNoProxyAuthentication(t *testing.T) {
	st := newStation(t, secret(""))
	a := st.lns[lnsA]
	a.secret = []byte("s3cret")
	st.link = link(pppCHAP)
	ev := st.established(st.handOff(firstMAC))

	st.takeover()
	st.settled()
	if ht := st.held(ev.GetTunnelId()); ht.secretLost || string(ht.cfg.secret) != "s3cret" {
		t.Fatal("a takeover over the same tree lost the secret")
	}
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, secondMAC)
	if got := present(iccn, proxyAuthen...); len(got) != 5 {
		t.Fatalf("with the secret rebuilt the proxy authentication AVPs are %v", got)
	}

	w := secret("")
	w.sets += `, {"config": {"name": "lns-a2", "server-endpoint": "` + lnsA + `", "secret": "another"}}`
	if err := commit(t, st.ds, w.doc()); err != nil {
		t.Fatal(err)
	}
	st.takeover()
	st.settled()
	if ht := st.held(ev.GetTunnelId()); !ht.secretLost || len(ht.cfg.secret) != 0 {
		t.Fatal("two entries that disagree gave the tunnel a secret")
	}
	a.take()
	h := &staged{key: "k-chap", circuit: "ac-1", group: "srg-1", link: link(pppCHAP), sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA, Password: "s3cret"}}}
	st.c.Open(h)
	st.eventually("the session joins the resumed tunnel", func() bool { return h.wasEstablished() == 1 })
	if h.established[0].GetTunnelId() != ev.GetTunnelId() {
		t.Fatal("the session did not join the resumed tunnel")
	}
	joined := heardOf(t, a, msgICCN)
	if got := present(joined, proxyAuthen...); len(got) != 0 {
		t.Fatalf("a tunnel without its secret sent %v", got)
	}
	if got := present(joined, proxyLCP...); len(got) != 3 {
		t.Fatalf("proxy LCP AVPs %v", got)
	}
}

// restoredSecret: the entries that would open the tunnel (the same
// LNS, client name and assignment id) name its secret when they agree,
// two spellings of one IPv6 address being one LNS; no entry is no
// secret, and entries that disagree are no answer.
func TestTheSecretOfAResumedTunnelIsTheOneItsSetEntriesAgreeOn(t *testing.T) {
	rec := &journalv1.L2TpTunnelRecord{ClientName: "lac-1", AssignmentId: "grp"}
	peer := netip.MustParseAddr("2001:db8::1")
	entry := func(endpoint, client, assignment, secret string) pipeline.TunnelSet {
		return pipeline.TunnelSet{ServerEndpoint: endpoint, ClientAuthID: client, AssignmentID: assignment, Password: secret}
	}
	for name, c := range map[string]struct {
		sets map[string][]pipeline.TunnelSet
		want string
		none bool
	}{
		"one entry":             {map[string][]pipeline.TunnelSet{"a": {entry("2001:db8::1", "lac-1", "grp", "s1")}}, "s1", false},
		"two sets that agree":   {map[string][]pipeline.TunnelSet{"a": {entry("2001:DB8:0::1", "lac-1", "grp", "s1")}, "b": {entry("2001:db8::1", "lac-1", "grp", "s1")}}, "s1", false},
		"two that disagree":     {map[string][]pipeline.TunnelSet{"a": {entry("2001:db8::1", "lac-1", "grp", "s1"), entry("2001:db8::1", "lac-1", "grp", "s2")}}, "", true},
		"another LNS":           {map[string][]pipeline.TunnelSet{"a": {entry("2001:db8::2", "lac-1", "grp", "s1")}}, "", false},
		"another client name":   {map[string][]pipeline.TunnelSet{"a": {entry("2001:db8::1", "", "grp", "s1")}}, "", false},
		"another assignment id": {map[string][]pipeline.TunnelSet{"a": {entry("2001:db8::1", "lac-1", "", "s1")}}, "", false},
	} {
		got := restoredSecret(&configView{tunnelSets: c.sets}, peer, rec)
		if string(got) != c.want || (got == nil) != c.none {
			t.Errorf("%s: secret %q (nil %t)", name, got, got == nil)
		}
	}
}

// records is the pipeline's read side as a restore sees it.
type records struct {
	held         []pipeline.Record
	terminated   []string
	terminateErr error
}

func (r *records) InjectEntity(pipeline.EntityKind, string, string, cpriv1.Protocol, []byte) error {
	return nil
}
func (r *records) Terminate(key string, _ journalv1.TerminateCause) error {
	r.terminated = append(r.terminated, key)
	return r.terminateErr
}
func (r *records) EachRecord(_ config.Path, fn func(pipeline.Record)) {
	for _, rec := range r.held {
		fn(rec)
	}
}

// shaky is a journal whose replay or deletion fails.
type shaky struct {
	Journal
	replayErr, deleteErr error
}

func (s shaky) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	if s.replayErr != nil {
		return s.replayErr
	}
	return s.Journal.Replay(kind, fn)
}

func (s shaky) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if s.deleteErr != nil {
		return 0, s.deleteErr
	}
	return s.Journal.Delete(kind, key)
}

// What a restore does with what it cannot resume (component.go,
// Restore and resume): a record whose tunnel profile the tree no
// longer holds, or whose address does not parse, is removed with its
// entity; every handed-off session whose context names no resumed
// tunnel, or holds no evidence, is ended through the routine, and a
// session that is not handed off is not touched. A journal that
// cannot be replayed stops the restore; one that cannot delete, and a
// session the routine refuses to end, are logged.
func TestARestoreRemovesWhatItCannotResume(t *testing.T) {
	st := newStation(t, twoLNS())
	st.stop()
	record := func(id, profile, peer string) {
		if _, err := st.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_L2TP_TUNNEL, Key: id, Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{
			Id: id, TunnelProfile: profile, LocalAddress: "192.0.2.1", PeerAddress: peer, State: journalv1.L2TpTunnelRecord_STATE_ESTABLISHED}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.plane.Apply([]*upv1.Entity{{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: id}}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	record("l2tp-gone-profile", "deleted", lnsA)
	record("l2tp-bad-peer", "tp", "lns.example")
	record("l2tp-deleted", "tp", lnsA)
	if _, err := st.j.Delete(journalv1.Kind_KIND_L2TP_TUNNEL, "l2tp-deleted"); err != nil {
		t.Fatal(err)
	}
	context := func(tunnelType uint32, ev *journalv1.L2TpEvidence) *journalv1.SessionContext {
		return &journalv1.SessionContext{HandoffTunnelType: tunnelType, L2Tp: ev}
	}
	core := &records{held: []pipeline.Record{
		{Key: "k-orphan", Context: context(3, &journalv1.L2TpEvidence{TunnelId: "l2tp-gone-profile"})},
		{Key: "k-exchange", Context: context(3, nil)},
		{Key: "k-local", Context: context(0, nil)},
		{Key: "k-admission"},
	}, terminateErr: errors.New("the session is over")}
	c := New(slog.Default(), st.ds, core, st.plane, shaky{Journal: st.j, deleteErr: errors.New("journal closed")}, "v1")
	if err := c.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(core.terminated, " "); got != "k-orphan k-exchange" {
		t.Fatalf("terminated %q", got)
	}
	var deleted []string
	for _, ap := range st.plane.history() {
		if ap.entity == nil && ap.typ == "l2tp_tunnel" {
			deleted = append(deleted, ap.id)
		}
	}
	// The two records removed and the one already deleted: each one's
	// entity is one no record names.
	if len(deleted) != 3 || len(c.tunnels) != 0 || len(c.pending) != 0 {
		t.Fatalf("entities deleted %v, %d tunnels held", deleted, len(c.tunnels))
	}
	// With a journal that deletes, the records go too.
	c = New(slog.Default(), st.ds, &records{}, st.plane, st.j, "v1")
	if err := c.Restore(); err != nil {
		t.Fatal(err)
	}
	if left := liveRecords(t, st); left != 0 {
		t.Fatalf("%d record(s) left", left)
	}
	c = New(slog.Default(), st.ds, &records{}, st.plane, shaky{Journal: st.j, replayErr: errors.New("corrupt record")}, "v1")
	if err := c.Restore(); err == nil || !strings.Contains(err.Error(), "replay of the tunnel records: corrupt record") {
		t.Fatalf("a journal that cannot be replayed: %v", err)
	}
}

// ADR 0103 point 5 and the way back of ADR 0098 point 7, over the real
// journal: a tunnel with two sessions and unacknowledged messages is
// taken back to data format 1 between two leaders (what a rollback of
// the packages does to a stopped control plane), and the next leader,
// which meets a record of before, resumes it with both sessions and
// leaves it in its own shape.
func TestATakeoverResumesATunnelFromARecordOfBefore(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first, second := st.handOff(firstMAC), st.handOff(secondMAC)
	ev1 := st.established(first)
	st.established(second)
	tunnel := ev1.GetTunnelId()
	a.take()

	st.stop()
	if err := ToFormat1(st.j, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	before, err := replay(st.j)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.messages) != 0 || len(before.calls) != 0 || before.tunnels[tunnel] == nil {
		t.Fatalf("format 1 holds %d message and %d call records, the tunnel %t", len(before.messages), len(before.calls), before.tunnels[tunnel] != nil)
	}
	st.life(st.now().Add(5 * time.Second))

	st.eventually("the Hello reaches the LNS", func() bool { return a.waiting() >= 1 })
	st.settled()
	snap := st.held(tunnel).t.snapshot()
	if st.counter("tunnels-restored") != 1 || st.sessions() != 2 || snap.state != tunnelEstablished || snap.sessions != 2 {
		t.Fatalf("restored %d tunnels with %d sessions: %+v", st.counter("tunnels-restored"), st.sessions(), snap)
	}
	if len(st.fe.ended()) != 0 {
		t.Fatalf("the takeover ended %+v", st.fe.ended())
	}
	after, err := replay(st.j)
	if err != nil {
		t.Fatal(err)
	}
	if rec := after.tunnels[tunnel]; rec == nil || len(rec.GetQueue()) != 0 || len(rec.GetCalls()) != 0 {
		t.Fatalf("the resumed tunnel's record still holds its queue or its calls inside it: %+v", rec)
	}
}
