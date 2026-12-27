// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// A frame from the uplink is a PPP relay's only when the relay has
// records to find it in and the frame is a Relay-reply: a server that
// keeps none, a frame that does not parse and a server message outside
// a Relay-reply are left for whoever else takes replies.
func TestAFrameThatIsNoRelayReplyIsNotThePppRelays(t *testing.T) {
	never := func(string, func(PPPLink, PPPSession)) { t.Fatal("a session was asked for") }
	gateway, server := net.ParseIP("2001:db8:f::1"), net.ParseIP("2001:db8:ffff::547")
	advertise := Build(Reply{Type: TypeAdvertise, XID: 7, ServerID: []byte{0, 1}, ClientID: []byte{0, 3}})
	frame := append([]byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x86, 0xdd}, Datagram(server, gateway, ServerPort, ServerPort, advertise)...)
	if (&Server{}).UpstreamPPP(time.Now(), frame, "PPPOE", never) {
		t.Fatal("a server with no records took a frame")
	}
	s := &Server{Tx: NewTransactions(miniredis.RunT(t).Addr(), "shard-test")}
	t.Cleanup(func() { s.Tx.Close() })
	if s.UpstreamPPP(time.Now(), frame[:20], "PPPOE", never) {
		t.Fatal("a frame that does not parse was taken")
	}
	if s.UpstreamPPP(time.Now(), frame, "PPPOE", never) {
		t.Fatal("a server message outside a relay-reply was taken")
	}
}

// A record that is not one is an error of the store's, by name, and
// never a transaction: a record of the wrong Redis type, and one that
// is not the JSON a record is.
func TestARelayRecordThatIsNotOneIsAStoreError(t *testing.T) {
	mr := miniredis.RunT(t)
	tx := NewTransactions(mr.Addr(), "shard-test")
	t.Cleanup(func() { tx.Close() })
	ctx := context.Background()
	gateway, peer := net.ParseIP("2001:db8:f::1"), net.ParseIP("fe80::1")
	name := "osvbng:shard-test:dhcp6ppptx:" + pppTxID(gateway.String(), peer.String(), 7)

	mr.HSet(name, "not", "a record")
	if _, err := tx.get(ctx, gateway, peer, 7); err == nil || !strings.Contains(err.Error(), "transaction record") {
		t.Fatalf("a record of another type: %v", err)
	}
	mr.Del(name)
	mr.Set(name, "{not json")
	if _, err := tx.get(ctx, gateway, peer, 7); err == nil || !strings.Contains(err.Error(), "transaction record "+name) {
		t.Fatalf("a record that is not json: %v", err)
	}
	mr.Del(name)
	if _, err := tx.get(ctx, gateway, peer, 7); err != errNoTransaction {
		t.Fatalf("no record: %v", err)
	}
}

// rfc8106 5.1: an RA's RDNSS addresses are IPv6. An IPv4 address
// written as IPv6 is an ipv6-address to the schema's type and no
// recursive server a host on the link could use.
func TestAnRAsDnsServerIsAnIPv6Address(t *testing.T) {
	if err := VerifyRA("profile dual", RAConfig{RaInterval: 6, DNSServer: []string{"2001:db8::53"}}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"::ffff:192.0.2.53", "192.0.2.53", "dns.example"} {
		err := VerifyRA("profile dual", RAConfig{RaInterval: 6, DNSServer: []string{bad}})
		if err == nil || !strings.Contains(err.Error(), `profile dual: dns-server "`+bad+`" is not an IPv6 address`) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// rfc4649 3 and rfc4580 2: the Remote-ID and Subscriber-ID are opaque
// values a server matches exactly, expanded from the session's own
// facts. A tag the circuit does not carry expands to nothing, and no
// format is no option.
func TestARelayFormatExpandsFromTheSessionsFacts(t *testing.T) {
	v := RelayVars{Circuit: "ac-relay", Port: "access0", MAC: "02:00:00:00:00:07", SVLAN: 100, CVLAN: 7}
	for format, want := range map[string]string{
		"":                       "",
		"$circuit$:$svlan$":      "ac-relay:100",
		"$port$/$svlan$.$cvlan$": "access0/100.7",
		"$mac-address$":          "02:00:00:00:00:07",
	} {
		if got := RenderRelay(format, v); got != want {
			t.Errorf("%q: %q, want %q", format, got, want)
		}
	}
	v.SVLAN, v.CVLAN = 0, 0
	if got := RenderRelay("$port$", v); got != "access0" {
		t.Errorf("an untagged circuit's port: %q", got)
	}
	if got := RenderRelay("$svlan$$cvlan$", v); strings.ContainsAny(got, "0123456789") {
		t.Errorf("tags of an untagged circuit expanded to %q", got)
	}
}
