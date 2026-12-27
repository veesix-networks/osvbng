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
