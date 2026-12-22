// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// byRemoteID is a document whose subscribers are named by their line's
// remote id, which an access node may insert into one family alone.
func byRemoteID(document string) string {
	return strings.ReplaceAll(document, `"username-format": "$mac-address$"`, `"username-format": "$remote-id$"`)
}

var line1 = append([]byte{2, 6}, "LINE-1"...)

// login4 is a DHCPv4 establishment with the option 82 given, and the
// address it ends with.
func (l *lab) login4(t *testing.T, acID string, relay []byte) string {
	t.Helper()
	l.punt(t, acID, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: relay})
	if l.inj.lastType(t) != dhcpv4.TypeOffer {
		t.Fatalf("no offer: %v", l.fe.counted())
	}
	offered := l.inj.last(t).yiaddr
	l.punt(t, acID, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, relay: relay, requested: offered, serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatalf("no ack: %v", l.fe.counted())
	}
	return offered.String()
}

// login6 is a rapid-commit DHCPv6 establishment, and the address it
// ends with; empty when the Solicit was not answered.
func (l *lab) login6(t *testing.T, acID string, ldra bool) string {
	t.Helper()
	n := len(l.inj.frames)
	l.punt6(t, acID, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true, ldra: ldra})
	if len(l.inj.frames) == n || ldra {
		return ""
	}
	_, rep := l.inj.last6(t)
	if rep.Type != dhcpv6.TypeReply || len(rep.IANA) != 1 || len(rep.IANA[0].Addresses) != 1 {
		t.Fatalf("reply %+v", rep)
	}
	return rep.IANA[0].Addresses[0].Address.String()
}

func (l *lab) oneSessionNamed(t *testing.T, username, remoteID string) {
	t.Helper()
	live := l.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)
	if len(live) != 1 {
		t.Fatalf("%d sessions", len(live))
	}
	for _, rec := range live {
		sc := rec.GetSessionContext()
		if sc.GetUsername() != username || sc.GetAuthEvidence().GetRemoteId() != remoteID {
			t.Fatalf("session of %q on line %q, want %q on %q", sc.GetUsername(), sc.GetAuthEvidence().GetRemoteId(), username, remoteID)
		}
	}
}

// ADR 0040 point 2: a client that lost power comes back on the session
// it still holds and establishes each family again. The family whose
// messages carry no line id is admitted under the one the session was
// admitted on, whichever comes first, and keeps its address.
func TestAReturningSubscriberIsAdmittedOnItsSessionsLine(t *testing.T) {
	l := rigDoc(t, byRemoteID(dualDocument))
	v4 := l.login4(t, "ac-1", line1)
	v6 := l.login6(t, "ac-1", false)
	if v6 == "" {
		t.Fatalf("the family did not join: %v", l.fe.counted())
	}
	// No Release: IPv6 returns first, then IPv4, then IPv6 again.
	if again := l.login6(t, "ac-1", false); again != v6 {
		t.Fatalf("ipv6 came back with %q, had %s: %v", again, v6, l.fe.counted())
	}
	if again := l.login4(t, "ac-1", line1); again != v4 {
		t.Fatalf("ipv4 came back with %s, had %s", again, v4)
	}
	if again := l.login6(t, "ac-1", false); again != v6 {
		t.Fatalf("ipv6 came back with %q, had %s: %v", again, v6, l.fe.counted())
	}
	if n := l.fe.counted()["refused: authenticate"]; n != 0 {
		t.Fatalf("%d refusals", n)
	}
	l.oneSessionNamed(t, "LINE-1", "LINE-1")
}

// The other way round: the line id came in DHCPv6, from an LDRA, and
// the DHCPv4 DISCOVER carries none.
func TestAReturningSubscribersIPv4TakesTheLineOfAnLdra(t *testing.T) {
	l := rigDoc(t, byRemoteID(dualDocument))
	l.login6(t, "ac-g", true)
	v4 := l.login4(t, "ac-g", nil)
	if again := l.login4(t, "ac-g", nil); again != v4 {
		t.Fatalf("ipv4 came back with %s, had %s", again, v4)
	}
	if n := l.fe.counted()["refused: authenticate"]; n != 0 {
		t.Fatalf("%d refusals", n)
	}
	l.oneSessionNamed(t, "DEV-1", "DEV-1")
}

// Nothing is guessed: with no session on the key, a message without a
// line id is refused as before, in both families.
func TestANewSubscriberWithNoLineIsRefused(t *testing.T) {
	l := rigDoc(t, byRemoteID(dualDocument))
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if n := l.fe.counted()["refused: authenticate"]; n != 2 || len(l.inj.frames) != 0 {
		t.Fatalf("%d refusals, %d replies", n, len(l.inj.frames))
	}
}

// What the message says wins, field by field: an access node that names
// another line is believed over the session.
func TestTheMessagesOwnLineWinsOverTheSessions(t *testing.T) {
	held := pipeline.Evidence{CircuitID: "c1", RemoteID: "r1", Hostname: "h1", PeerID: "p1"}
	for _, c := range []struct{ said, want pipeline.Evidence }{
		{pipeline.Evidence{}, pipeline.Evidence{CircuitID: "c1", RemoteID: "r1", Hostname: "h1"}},
		{pipeline.Evidence{CircuitID: "c2"}, pipeline.Evidence{CircuitID: "c2", Hostname: "h1"}},
		{pipeline.Evidence{RemoteID: "r2", Hostname: "h2"}, pipeline.Evidence{RemoteID: "r2", Hostname: "h2"}},
	} {
		if got := lineOf(c.said, held); got != c.want {
			t.Errorf("%+v over %+v: %+v, want %+v", c.said, held, got, c.want)
		}
	}
}

// The relay's twin: the upstream server is asked, not refused before.
func TestAReturningSubscribersSolicitReachesTheRelaysServer(t *testing.T) {
	l := rigDoc(t, byRemoteID(relay6Document))
	establish := func(ldra bool) {
		t.Helper()
		before := l.fe.counted()["refused: authenticate"]
		n := len(l.inj.frames)
		l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, pd: true, xid: 0x000001, ldra: ldra})
		if l.fe.counted()["refused: authenticate"] != before || len(l.inj.frames) == n {
			t.Fatalf("the solicit went to no server: %v", l.fe.counted())
		}
		l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, pd: true, xid: 0x000001})
		l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000002, ldra: ldra})
		l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, pd: true, xid: 0x000002, preferred: 120, valid: 180, t1: 60, t2: 96})
	}
	establish(true)
	l.oneSessionNamed(t, "DEV-1", "DEV-1")
	establish(false)
	l.oneSessionNamed(t, "DEV-1", "DEV-1")
}
