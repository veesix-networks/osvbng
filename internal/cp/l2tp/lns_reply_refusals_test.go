// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2/server"

	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
)

// relayedSolicit is an LNS station under RELAY with one session whose
// Solicit went upstream, and the Advertise a server answers it with.
func relayedSolicit(t *testing.T) (*station, *pppPeer, []byte) {
	t.Helper()
	w := lnsWorld()
	w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "preferred-lifetime": 1800, "valid-lifetime": 3600, "ra-interval": 6, "hop-limit": 64, "mtu": 1400,
	  "mode": "RELAY", "dhcpv6-server": ["2001:db8:ffff::547"]}`
	st := newLnsStation(t, w, lnsGateway6)
	// The frontend that owns DHCPv6 on the core side, which offers a
	// reply that is not its own.
	st.pipe.Register(&offering{})
	_, p := v6Session(st, 0x7001)
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9}
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, dhcpv6.Option(dhcpv6.OptClientID, duid), ia(dhcpv6.OptIANA, 5))
	st.forward("the solicit's forward")
	advertise := dhcpv6.Build(dhcpv6.Reply{Type: dhcpv6.TypeAdvertise, XID: 1, ServerID: lnsKeaDUID, ClientID: duid})
	return st, p, advertise
}

// PPR-4 for an LNS session: a server's reply reaches its session under
// the session's key and only while the session stands and its link
// carries IPv6. A reply for a session that ended, for one that ended
// while the reply waited for the key, for a link whose IPv6CP closed
// since the forward, or whose key cannot be had, is dropped and
// counted, and nothing is delivered.
func TestAnLnsRelayDropsAReplyItsSessionCannotTake(t *testing.T) {
	const noSession = "dhcpv6 relay dropped: reply for no session"

	st, p, advertise := relayedSolicit(t)
	if err := st.pipe.Terminate(p.key, adminReset); err != nil {
		t.Fatal(err)
	}
	p.ended()
	st.fromServer(advertise, peerLinkLocal)
	if st.dropped(noSession) != 1 || st.counter("dhcpv6-relayed-replies") != 0 {
		t.Fatalf("a reply for an ended session: dropped %d", st.dropped(noSession))
	}

	// The session goes between the reply's lookup and its turn with the
	// key, as an ending that held the key leaves it: the frontend's
	// table is emptied when the reply asks for the lock.
	st, p, advertise = relayedSolicit(t)
	var once sync.Once
	st.mini.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "set") && len(args) > 0 && strings.HasSuffix(args[0], p.key) {
			once.Do(func() {
				st.lnsFe.mu.Lock()
				delete(st.lnsFe.sessions, p.entity)
				st.lnsFe.mu.Unlock()
			})
		}
		return false
	})
	st.fromServer(advertise, peerLinkLocal)
	st.mini.Server().SetPreHook(nil)
	if st.dropped(noSession) != 1 || !p.silent(pppIPv6) {
		t.Fatalf("a reply behind an ending: dropped %d", st.dropped(noSession))
	}

	st, p, advertise = relayedSolicit(t)
	p.send(pppIPV6CP, termReq, 0x21, nil)
	p.want("the IPv6CP Terminate-Ack", pppIPV6CP, termAck)
	st.fromServer(advertise, peerLinkLocal)
	if why := "dhcpv6 relay dropped: reply for a link without ipv6"; st.dropped(why) != 1 || !p.silent(pppIPv6) {
		t.Fatalf("a reply for a link without ipv6: dropped %d", st.dropped(why))
	}

	// The key held elsewhere for longer than the lock waits.
	st, p, advertise = relayedSolicit(t)
	elsewhere := lock.New(st.redis, "shard-test")
	t.Cleanup(func() { elsewhere.Close() })
	unlock, err := elsewhere.Lock(context.Background(), p.key)
	if err != nil {
		t.Fatal(err)
	}
	st.fromServer(advertise, peerLinkLocal)
	unlock()
	if st.dropped("refused: lock") != 1 || !p.silent(pppIPv6) {
		t.Fatalf("the key held elsewhere: dropped %d", st.dropped("refused: lock"))
	}
}
