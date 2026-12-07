// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The relay half's refusals, each named and counted, none silent: the
// transaction store away, the forward or the delivery refused by the
// CPRi, the lock held elsewhere, the lease record refused, the install
// refused, a reply the relay cannot read or place.

// flakyJournal is the real journal until its allowance of appends is
// spent, then a refusing one: the allocator's record for a later step
// of an exchange fails while the earlier ones held.
type flakyJournal struct {
	*journal.Journal
	allow int
}

func (j *flakyJournal) Append(rec *journalv1.Record) (uint64, error) {
	if j.allow <= 0 {
		return 0, errors.New("disk full")
	}
	j.allow--
	return j.Journal.Append(rec)
}

// deadStore is a transaction store over a Redis nobody answers on.
func deadStore() *txStore { return newTxStore("127.0.0.1:1", "shard-test", "dhcp4tx") }

func bringRelayed(t *testing.T, l *lab) {
	t.Helper()
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if !installed(l, keyRelay) {
		t.Fatal("the relayed session did not come up")
	}
}

func TestRelayRefusesWhenTheTransactionStoreIsAway(t *testing.T) {
	l := relayRig(t)
	live := l.fe.tx
	l.fe.tx = deadStore()
	t.Cleanup(func() { l.fe.tx.close() })
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.forwards(t, 0)) != 0 || l.fe.counted()["refused: transaction store"] != 1 || inFlight(t, l, keyRelay) {
		t.Fatalf("forwarded without a record: %v", l.fe.counted())
	}
	// A reply with the store away is refused the same way; the record
	// it would have matched was written while the store was live.
	l.fe.tx = live
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.fe.tx = deadStore()
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if len(l.toClient(t, 0)) != 0 || l.fe.counted()["refused: transaction store"] != 2 {
		t.Fatalf("reply with the store away: %v", l.fe.counted())
	}
	// A record Redis holds but nobody can read is refused, not guessed.
	l.fe.tx = live
	l.redisSrv.Set(live.prefix+txID(gateway.String(), subMAC.String(), xid), "not json")
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if l.fe.counted()["refused: transaction store"] != 3 {
		t.Fatalf("corrupt record: %v", l.fe.counted())
	}
}

func TestRelayRefusesTheFrameWhenTheKeyIsHeldElsewhere(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	release, err := l.locker.Lock(context.Background(), keyRelay)
	if err != nil {
		t.Fatal(err)
	}
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	release()
	if c := l.fe.counted(); c["refused: lock"] != 2 || len(l.forwards(t, 2)) != 0 || len(l.toClient(t, 0)) != 0 {
		t.Fatalf("the held key was worked on: %v", c)
	}
}

func TestRelayCountsAForwardOrADeliveryTheCpriRefuses(t *testing.T) {
	l := relayRig(t)
	down := pipeline.New(slog.Default(), l.store, failingInjector{}, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), l.alloc, l.fe)
	down.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-relay", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}.build(t),
	})
	if l.fe.counted()["dhcpv4-forward-failures"] != 2 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	// The transaction was written, so the reply finds it and the
	// delivery is what fails.
	down.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180}.build(),
	})
	if l.fe.counted()["inject-failures"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

func TestRelayDropsRepliesItCannotReadOrPlace(t *testing.T) {
	l := relayRig(t)
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  []byte{1, 2, 3},
	})
	if l.fe.counted()["unparseable reply"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	// Replies without what a grant needs.
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, lease: 180})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100")})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, noServerID: true})
	c := l.fe.counted()
	if c["relay dropped: reply without yiaddr"] != 1 || c["relay dropped: reply without a lease time"] != 1 || c["relay dropped: reply without a server identifier"] != 1 || len(l.toClient(t, 0)) != 0 {
		t.Fatalf("counters %v", c)
	}
	// A record for a circuit the configuration no longer describes.
	tx := &transaction{Key: "ac-gone/x", AC: "ac-gone", Mode: ModeRelay, Gateway: gateway.String(), MAC: subMAC.String(), Xid: 7, Servers: []string{kea1.String()}, Started: t0}
	if _, err := l.fe.tx.begin(context.Background(), tx, 10*time.Second, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, xid: 7})
	if l.fe.counted()["refused: circuit is not configured"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

func TestRelayRefusesWhenTheLeaseRecordOrTheInstallIsRefused(t *testing.T) {
	l := relayRig(t)
	// The grant is the first record after the admission's two: an
	// allowance of two lets the admission through and refuses the grant
	// of an OFFER or of an ACK; three lets the ACK's grant through and
	// refuses its bind.
	for _, c := range []struct {
		allow   int
		reply   uint8
		counter string
		want    uint64
	}{{2, dhcpv4.TypeOffer, "grant-failures", 1}, {2, dhcpv4.TypeAck, "grant-failures", 2}, {3, dhcpv4.TypeAck, "bind-failures", 1}} {
		j := &flakyJournal{Journal: l.j, allow: c.allow}
		alloc := ipam.New(slog.Default(), l.ds, j)
		p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, j, l.locker, aaa.New(slog.Default(), l.ds), alloc, l.fe)
		punt := func(payload []byte, ref *cpriv1.CircuitRef) {
			p.HandlePunt("up", &cpriv1.UpFrame{Circuit: ref, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: payload})
		}
		access := &cpriv1.CircuitRef{AcId: "ac-relay", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}}
		core := &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}}
		punt(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}.build(t), access)
		punt(serverFrame{typ: c.reply, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180}.build(), core)
		if l.fe.counted()[c.counter] != c.want {
			t.Fatalf("%s after a %d: %v", c.counter, c.reply, l.fe.counted())
		}
		l.fe.tx.end(context.Background(), &transaction{Key: keyRelay, Gateway: gateway.String(), MAC: subMAC.String(), Xid: xid})
	}
	// The install refused by the server: the lease is bound, the ACK is
	// not relayed, the client retransmits and is admitted again.
	l.store.applyErr = errors.New("journal full")
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	mark := len(l.inj.frames)
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if l.fe.counted()["install-failures"] != 1 || len(l.toClient(t, mark)) != 0 {
		t.Fatalf("install refused: %v", l.fe.counted())
	}
}

// An ending the server refuses is logged and left to the timer, as in
// server mode: the forward happened, the lease is released by the
// routine's first step.
func TestRelayEndingsTheServerRefusesAreLogged(t *testing.T) {
	l := relayRig(t)
	bringRelayed(t, l)
	l.store.applyErr = errors.New("journal full")
	mark := len(l.inj.frames)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100"), serverID: kea1})
	if len(l.forwards(t, mark)) != 2 || l.fe.counted()["dhcpv4-releases"] != 1 {
		t.Fatalf("release with the store refusing: %v", l.fe.counted())
	}
	l.store.applyErr = nil
	bringRelayed(t, l)
	l.store.applyErr = errors.New("journal full")
	mark = len(l.inj.frames)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1})
	if len(l.forwards(t, mark)) != 2 || l.fe.counted()["dhcpv4-declines"] != 1 {
		t.Fatalf("decline with the store refusing: %v", l.fe.counted())
	}
	l.store.applyErr = nil
	bringRelayed(t, l)
	l.store.applyErr = errors.New("journal full")
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	l.reply(t, serverFrame{typ: dhcpv4.TypeNak, mac: subMAC})
	if l.fe.counted()["dhcpv4-relayed-naks"] != 1 {
		t.Fatalf("nak with the store refusing: %v", l.fe.counted())
	}
}

// The proxy's local answers beyond the ACK: a renewal for an address
// that is not the client's draws the engine's NAK, an INFORM from a
// wrong ciaddr is dropped; a NAK from the upstream to a proxied client
// carries the proxy's identifier; the access node's evidence reaches
// the session context through the transaction.
func TestProxyLocalNakAndDropAndTheUpstreamNakRewritten(t *testing.T) {
	l := relayRig(t)
	node := append([]byte{1, 5}, "olt-1"...)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: node})
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60, relay: node})
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: gateway, relay: node})
	l.reply(t, serverFrame{typ: dhcpv4.TypeAck, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180, t1: 60, relay: node})
	if sc := contextOf(t, l, keyProxy); sc == nil || sc.GetDhcpv4().GetAgentCircuitId() != "olt-1" {
		t.Fatalf("context %v", sc)
	}
	l.now = t0.Add(10 * time.Second)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.77")})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeNak {
		t.Fatalf("local renewal for another address: %+v", r)
	}
	mark := len(l.inj.frames)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.77")})
	if len(l.inj.frames) != mark || l.fe.counted()["dropped"] != 1 {
		t.Fatalf("inform from a wrong ciaddr: %v", l.fe.counted())
	}
	// The upstream's NAK to the proxied client's forwarded renewal.
	l.now = t0.Add(70 * time.Second)
	l.puntOn(t, "ac-proxy", 400, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.100")})
	l.reply(t, serverFrame{typ: dhcpv4.TypeNak, mac: subMAC, broadcast: true})
	out := l.toClient(t, len(l.inj.frames)-1)
	if len(out) != 1 || out[0].opts[dhcpv4.OptMessageType][0] != dhcpv4.TypeNak || !bytesEqual(out[0].opts[dhcpv4.OptServerID], gateway) {
		t.Fatalf("proxied nak %+v", out)
	}
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

// A key's new transaction under another xid replaces the previous
// record, which is deleted, not left to its timeout.
func TestANewTransactionReplacesTheKeysPrevious(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, xid: 0x1234})
	if _, err := l.fe.tx.get(context.Background(), gateway, subMAC, xid); err != errNoTransaction {
		t.Fatalf("the previous record survived: %v", err)
	}
	if tx, err := l.fe.tx.get(context.Background(), gateway, subMAC, 0x1234); err != nil || tx.Key != keyRelay {
		t.Fatalf("the new record: %v %v", tx, err)
	}
}
