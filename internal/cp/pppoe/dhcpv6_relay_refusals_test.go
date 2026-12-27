// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// padded is a client message with an option of n octets nobody reads,
// for a message longer than a session keeps or than a relay forwards.
func padded(msg []byte, n int) []byte {
	return append(msg, dhcpv6.Option(9999, make([]byte, n))...)
}

// rfc9915 16 and 19.1.1 with ADR 0128: what the relay cannot forward
// is dropped under its reason; a message longer than a session keeps
// is forwarded whole and counted as cut; one whose Relay-forward would
// pass the IPv6 minimum MTU is discarded (rfc6221 5.3.1); and a
// forward the user plane does not take is counted.
func TestAPppoeRelayDropsOrCountsWhatItCannotForwardWhole(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	noClientID := []byte{dhcpv6.TypeSolicit, 0, 5, 1}
	if out := c.send6(noClientID); len(out) != 0 || l.dropped("dhcpv6 relay dropped: no client identifier") != 1 {
		t.Fatalf("a solicit with no client identifier: %d frames", len(out))
	}

	long := padded(clientMessage(dhcpv6.TypeSolicit, 0x000502, nil, false), 1050)
	if fw, _ := forward6(t, c.send6(long)); len(fw.Relays[0].Message) != len(long) || l.counter("request-truncated") != 1 {
		t.Fatalf("a solicit of %d octets: forwarded %d, counted %d", len(long), len(fw.Relays[0].Message), l.counter("request-truncated"))
	}

	if out := c.send6(padded(clientMessage(dhcpv6.TypeSolicit, 0x000503, nil, false), 1300)); len(out) != 0 ||
		l.dropped("dhcpv6 relay dropped: relay-forward too large") != 1 {
		t.Fatalf("a solicit past the relay's budget: %d frames", len(out))
	}

	l.inj.err = errors.New("cpri down")
	c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000504, nil, false))
	l.inj.err = nil
	if l.counter("dhcpv6-forward-failures") != 1 {
		t.Fatalf("a forward the user plane did not take: counted %d", l.counter("dhcpv6-forward-failures"))
	}
}

// bound6 takes a relayed session through Solicit, Advertise, Request
// and Reply, so the upstream's address and prefix are bound.
func bound6(t *testing.T, l *lab, c *client, xid uint32) {
	t.Helper()
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, xid, nil, false)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, xid, lifecycleDUID, 3600, 7200), lifecyclePeer))
	forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, xid+1, relayKeaDUID, true)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, xid+1, lifecycleDUID, 3600, 7200), lifecyclePeer))
	if bind, _ := l.alloc.Lookup(c.key); bind.NA == nil || bind.PD == nil {
		t.Fatalf("not bound: %+v", bind)
	}
}

// rfc9915 18.3.8 with TR-187 R-42: a Decline on the way up frees the
// address, is counted, and narrows the session; the prefix and the link
// stay.
func TestADeclineThroughAPppoeRelayFreesTheAddress(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	bound6(t, l, c, 0x000601)
	decline := []byte{dhcpv6.TypeDecline, 0, 6, 9}
	decline = append(decline, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	decline = append(decline, dhcpv6.Option(dhcpv6.OptServerID, relayKeaDUID)...)
	decline = append(decline, dhcpv6.IAOption(dhcpv6.OptIANA, 1, 0, 0, dhcpv6.IAAddrOption(relayAddr, 0, 0))...)
	forward6(t, c.send6(decline))
	bind, _ := l.alloc.Lookup(c.key)
	if bind.NA != nil || bind.PD == nil || l.counter("dhcpv6-declines") != 1 {
		t.Fatalf("after the decline: binding %+v, counted %d", bind, l.counter("dhcpv6-declines"))
	}
	if e := l.store.last(t).GetAddressing(); e.GetIpv6Address() != "" || e.GetDelegatedPrefix() == "" {
		t.Fatalf("entity after the decline %+v", e)
	}
	if s := l.session(c.key); s == nil || !s.link.IPv6Opened() {
		t.Fatal("the link went with the declined address")
	}
}

// ADR 0040 point 10: a proxy answers by itself what needs no upstream:
// an Information-request, and a Release or a Decline from a client
// that holds nothing. Nothing is forwarded for either.
func TestAPppoeProxyAnswersWhatNeedsNoUpstream(t *testing.T) {
	l, c := relayRig(t, "ac-proxy")
	info := []byte{dhcpv6.TypeInfoRequest, 0, 7, 1}
	info = append(info, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	if m := delivered6(t, c.send6(info)); m.Type != dhcpv6.TypeReply {
		t.Fatalf("an information-request: %+v", m)
	}
	for _, typ := range []uint8{dhcpv6.TypeRelease, dhcpv6.TypeDecline} {
		msg := clientMessage(typ, 0x000702+uint32(typ), relayOurDUID, true)
		if m := delivered6(t, c.send6(msg)); m.Type != dhcpv6.TypeReply {
			t.Fatalf("type %d from a client that holds nothing: %+v", typ, m)
		}
	}
	if l.counter("dhcpv6-relay-forwards") != 0 {
		t.Fatalf("%d messages went upstream", l.counter("dhcpv6-relay-forwards"))
	}
}

// fromServerRaw punts a datagram from the server's address as the
// uplink received it, whatever it carries.
func (l *lab) fromServerRaw(msg []byte) []injected {
	l.inj.frames = nil
	frame := append([]byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x86, 0xdd}, dhcpv6.Datagram(relayServer, relayGateway, dhcpv6.ServerPort, dhcpv6.ServerPort, msg)...)
	l.p.HandlePunt("up1", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  frame,
	})
	out := l.inj.frames
	l.inj.frames = nil
	return out
}

// rfc9915 19.2 (PPR-4): what comes back from the server side reaches a
// session only as the one Relay-reply level this relay made, for the
// link's own peer, carrying a message a server sends. Anything else is
// dropped and nothing is delivered.
func TestAPppoeRelayDropsWhatIsNotItsServersReply(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000801, nil, false)))
	advertise := serverMessage(dhcpv6.TypeAdvertise, 0x000801, lifecycleDUID, 3600, 7200)
	level := dhcpv6.Relay{LinkAddress: relayGateway, PeerAddress: lifecyclePeer, InterfaceID: []byte("ac-relay")}

	// Not a Relay-reply at all: no session's.
	if out := l.fromServerRaw(advertise); len(out) != 0 {
		t.Fatalf("a server message outside a relay-reply drew %d frames", len(out))
	}
	// Two levels: a relay beyond us that this one never put there.
	nested := dhcpv6.RelayReply(level, dhcpv6.RelayReply(level, advertise, nil), nil)
	if out := l.fromServerRaw(nested); len(out) != 0 || l.dropped("dhcpv6 relay dropped: relay-reply with more than our level") != 1 {
		t.Fatalf("two relay levels: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: relay-reply with more than our level"))
	}
	// A message only a client sends.
	solicit := dhcpv6.RelayReply(level, clientMessage(dhcpv6.TypeSolicit, 0x000801, nil, false), nil)
	if out := l.fromServerRaw(solicit); len(out) != 0 || l.dropped("dhcpv6 relay dropped: unexpected message type from the server side") != 1 {
		t.Fatalf("a solicit from the server side: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: unexpected message type from the server side"))
	}

}

// relayRigFlaky is relayRig over a journal a test makes refuse a kind
// of record.
func relayRigFlaky(t *testing.T, acID string) (*lab, *client, *flakyJournal) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, labDocument); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, relayDocument); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	srv := miniredis.RunT(t)
	fj := &flakyJournal{Journal: j}
	l := rigOverJournal(t, ds, j, fj, srv.Addr(), &fakeStore{})
	l.redisSrv = srv
	c := newClient(t, l, acID, 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	return l, c, fj
}

// RS-2: nothing is announced that the journal does not hold. An
// Advertise or a Reply whose grant the journal refuses is not
// delivered, and a Reply whose session record it refuses is not
// either; each is counted and the client retransmits.
func TestAPppoeRelayDeliversNothingTheJournalDidNotTake(t *testing.T) {
	l, c, fj := relayRigFlaky(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000901, nil, false)))
	fj.failKind = journalv1.Kind_KIND_LEASE
	if out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000901, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 || l.counter("install-failures") != 1 {
		t.Fatalf("an advertise whose grant was refused: %d frames, counted %d", len(out), l.counter("install-failures"))
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000901, lifecycleDUID, 3600, 7200), lifecyclePeer))

	forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000902, relayKeaDUID, true)))
	fj.failKind = journalv1.Kind_KIND_LEASE
	if out := l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000902, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 || l.counter("install-failures") != 2 {
		t.Fatalf("a reply whose lease was refused: %d frames, counted %d", len(out), l.counter("install-failures"))
	}
	fj.failKind = journalv1.Kind_KIND_SESSION_CONTEXT
	if out := l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000902, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 || l.counter("install-failures") != 3 {
		t.Fatalf("a reply whose session record was refused: %d frames, counted %d", len(out), l.counter("install-failures"))
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED
	if rep := delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000902, lifecycleDUID, 3600, 7200), lifecyclePeer)); rep.Type != dhcpv6.TypeReply {
		t.Fatalf("the reply once the journal takes it: %+v", rep)
	}
}

// The lease is granted and then bound, two records: a Reply whose
// bound record the journal refuses is not delivered either.
func TestAPppoeRelayDeliversNoReplyWhoseBoundRecordWasRefused(t *testing.T) {
	l, c, fj := relayRigFlaky(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000a01, nil, false)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000a01, lifecycleDUID, 3600, 7200), lifecyclePeer))
	forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000a02, relayKeaDUID, true)))
	fj.failKind, fj.pass = journalv1.Kind_KIND_LEASE, 1
	if out := l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000a02, lifecycleDUID, 3600, 7200), lifecyclePeer); len(out) != 0 || l.counter("install-failures") != 1 {
		t.Fatalf("a reply whose bound record was refused: %d frames, counted %d", len(out), l.counter("install-failures"))
	}
	if bind, _ := l.alloc.Lookup(c.key); bind.NA != nil && bind.NA.Bound {
		t.Fatalf("bound without its record: %+v", bind.NA)
	}
}

// The relay's records are in the shard's Redis. A message whose record
// cannot be written is not forwarded, and a reply whose record went
// while it waited for the key, the other server's reply having ended
// the exchange, is dropped.
func TestAPppoeRelayWithoutItsRecordForwardsAndDeliversNothing(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	// The key's index holds something that is no index.
	l.redisSrv.HSet("osvbng:shard-test:dhcp6ppptx:key:"+c.key, "not", "an index")
	if out := c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000b01, nil, false)); len(out) != 0 || l.dropped("dhcpv6 relay dropped: transaction store") != 1 {
		t.Fatalf("a record that cannot be written: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: transaction store"))
	}
	l.redisSrv.Del("osvbng:shard-test:dhcp6ppptx:key:" + c.key)

	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000b02, nil, false)))
	// The record goes when the reply asks for the key's lock, which is
	// after its first read of the record and before its second: the
	// store's own order of commands places it, with no clock in it (a
	// count of commands against a held lock failed on a slower runner).
	var once sync.Once
	l.redisSrv.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "set") && len(args) > 0 && strings.HasSuffix(args[0], c.key) {
			once.Do(l.redisSrv.FlushAll)
		}
		return false
	})
	out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000b02, lifecycleDUID, 3600, 7200), lifecyclePeer)
	l.redisSrv.Server().SetPreHook(nil)
	if len(out) != 0 || l.dropped("dhcpv6 relay dropped: reply for an unknown transaction") != 1 {
		t.Fatalf("a reply whose record went: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: reply for an unknown transaction"))
	}
}

// rfc9915 19.2: a reply is relayed to the peer-address of its level,
// which is the link's one peer. A record left by a peer the link no
// longer has, the same exchange under another link-local, is not this
// link's to answer.
func TestAPppoeRelayDropsAReplyForAPeerTheLinkNoLongerHas(t *testing.T) {
	l, c := relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000c01, nil, false)))
	was := net.ParseIP("fe80::9")
	prefix := "osvbng:shard-test:dhcp6ppptx:"
	record, err := l.redisSrv.Get(prefix + relayGateway.String() + ":" + lifecyclePeer.String() + ":000c01")
	if err != nil {
		t.Fatal(err)
	}
	l.redisSrv.Set(prefix+relayGateway.String()+":"+was.String()+":000c01", record)
	if out := l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000c01, lifecycleDUID, 3600, 7200), was); len(out) != 0 ||
		l.dropped("dhcpv6 relay dropped: peer-address is not the link's peer") != 1 {
		t.Fatalf("a reply for another peer: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: peer-address is not the link's peer"))
	}
}

// ADR 0040 point 10: with the upstream silent a proxy answers renewals
// from its record with what is left of the upstream's lease, and at the
// floor it retires the arms, so the client is told lifetimes 0 and
// solicits again.
func TestAPppoeProxyRetiresTheLeaseAtTheUpstreamsFloor(t *testing.T) {
	l, c := relayRig(t, "ac-proxy")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000d01, nil, false)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeAdvertise, 0x000d01, lifecycleDUID, 3600, 7200), lifecyclePeer))
	forward6(t, c.send6(clientMessage(dhcpv6.TypeRequest, 0x000d02, relayOurDUID, true)))
	delivered6(t, l.fromServer(serverMessage(dhcpv6.TypeReply, 0x000d02, lifecycleDUID, 3600, 7200), lifecyclePeer))
	// Twenty-five seconds of the upstream's lease left, a Renew that
	// no server answers, and its retransmission.
	l.now = l.now.Add(7175 * time.Second)
	forward6(t, c.send6(clientMessage(dhcpv6.TypeRenew, 0x000d03, relayOurDUID, true)))
	l.now = l.now.Add(11 * time.Second)
	l.redisSrv.FastForward(11 * time.Second)
	out := c.send6(clientMessage(dhcpv6.TypeRenew, 0x000d03, relayOurDUID, true))
	if len(out) == 0 || l.counter("dhcpv6-proxy-retired") != 1 {
		t.Fatalf("a renew at the floor: %d frames, retired %d", len(out), l.counter("dhcpv6-proxy-retired"))
	}
	if m := delivered6(t, out[:1]); m.Type != dhcpv6.TypeReply || len(m.IANA) != 1 || m.IANA[0].Addresses[0].Valid != 0 {
		t.Fatalf("the answer at the floor: %+v", m)
	}
}

// ADR 0128 for DHCPv6 served in band: the message a Reply binds the
// session on is kept, its first octets where it is longer than a
// session keeps, and counted as cut.
func TestALongDhcpv6RequestServedInBandIsCutAndCounted(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	msg := append([]byte{dhcpv6.TypeSolicit, 1, 2, 9}, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...)
	msg = append(msg, dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...)
	msg = padded(append(msg, dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...), 1100)
	rs := c.pppRaw(protoIP6, dhcpv6.Datagram(lifecyclePeer, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, msg))
	if len(rs) != 1 || serverDatagram(t, rs[0].raw).Type != dhcpv6.TypeReply || l.counter("request-truncated") != 1 {
		t.Fatalf("a long solicit: %s, counted %d", describe(rs), l.counter("request-truncated"))
	}
}

// A server's reply reaches its session under the session's key, on
// the group the session is in, and only while the link still carries
// IPv6: one whose key cannot be had, whose group the circuit left, or
// whose IPv6CP closed since the forward, is dropped and counted.
func TestAPppoeRelayDropsAReplyItsSessionCannotTake(t *testing.T) {
	advertise := func(xid uint32) []byte { return serverMessage(dhcpv6.TypeAdvertise, xid, lifecycleDUID, 3600, 7200) }

	// The key held elsewhere for longer than the lock waits.
	l, c := relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000e01, nil, false)))
	elsewhere := lock.New(l.redis, "shard-test")
	t.Cleanup(func() { elsewhere.Close() })
	unlock, err := elsewhere.Lock(context.Background(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	l.locker.Acquire = 20 * time.Millisecond
	if out := l.fromServer(advertise(0x000e01), lifecyclePeer); len(out) != 0 || l.dropped("refused: lock") != 1 {
		t.Fatalf("the key held elsewhere: %d frames, dropped %d", len(out), l.dropped("refused: lock"))
	}
	unlock()

	// IPv6CP closed between the forward and the reply.
	l, c = relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000e02, nil, false)))
	if rs := c.ppp(protoIPV6CP, packet{code: codeTermReq, id: 0x21}); !hasControl(rs, protoIPV6CP, codeTermAck) {
		t.Fatalf("ipv6cp terminate-ack: %s", describe(rs))
	}
	if out := l.fromServer(advertise(0x000e02), lifecyclePeer); len(out) != 0 || l.dropped("dhcpv6 relay dropped: reply for a link without ipv6") != 1 {
		t.Fatalf("a link without ipv6: %d frames, dropped %d", len(out), l.dropped("dhcpv6 relay dropped: reply for a link without ipv6"))
	}

	// The circuit narrowed to two groups, neither the one the session
	// was placed in (ADR 0065 point 3).
	l, c = relayRig(t, "ac-relay")
	forward6(t, c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000e03, nil, false)))
	if err := commit(t, l.ds, twoGroups); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, l.ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-3", "virtual-mac": "02:00:5e:00:01:03", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]},
	  "circuits": {"circuit": [{"config": {"id": "ac-relay", "resilience-groups": ["srg-2", "srg-3"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	before := l.dropped("refused: placement")
	if out := l.fromServer(advertise(0x000e03), lifecyclePeer); len(out) != 0 || l.dropped("refused: placement") != before+1 {
		t.Fatalf("a group the circuit left: %d frames, dropped %d", len(out), l.dropped("refused: placement")-before)
	}
}

// ADR 0128 for PPPoE: the session keeps its PADR's tags, the first
// octets of them where they are longer than a session keeps, counted
// as cut, and the PADS is sent all the same.
func TestALongPadrIsCutAndCounted(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	rs := c.padi()
	if len(rs) != 1 || rs[0].fr.Code != codePADO {
		t.Fatalf("pado: %s", describe(rs))
	}
	c.cookie, _ = rs[0].fr.Tag(tagACCookie)
	// rfc2516 App A 0x0105, Vendor-Specific: octets an AC may ignore.
	c.tags = []Tag{{Type: 0x0105, Value: make([]byte, 1100)}}
	if rs = c.padr(); len(rs) == 0 || rs[0].fr.Code != codePADS || l.counter("request-truncated") != 1 {
		t.Fatalf("a long padr: %s, counted %d", describe(rs), l.counter("request-truncated"))
	}
}

// ADR 0106 point 1: a relayed message leaves in the network instance
// of the circuit's unnumbered interface, from that interface's first
// IPv6 address: a loopback in an L3VRF forwards in the VRF.
func TestAPppoeRelayForwardsInTheCircuitsNetworkInstance(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, relayDocument); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, l.ds, `{
	  "network-instances": {"network-instance": [{"config": {"name": "cust", "type": "L3VRF"}, "interfaces": {"interface": [
	    {"config": {"id": "ci-lo7", "type": "LOOPBACK", "ipv4-address": ["10.7.0.1/24"], "ipv6-address": ["2001:db8:7::1/128"]}}]}}]},
	  "access": {"circuits": {"circuit": [
	    {"config": {"id": "ac-relayvrf", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo7", "subscriber-profile": "dual6", "pppoe-profile": "v6relay"},
	     "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 213}}]}}}]}}}`); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, l, "ac-relayvrf", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	out := c.send6(clientMessage(dhcpv6.TypeSolicit, 0x000f01, nil, false))
	if len(out) != 1 {
		t.Fatalf("%d frames, want the one forward", len(out))
	}
	ni, routed := out[0].frame.GetTarget().(*cpriv1.CpFrame_NetworkInstance)
	p := out[0].frame.GetPayload()
	if !routed || ni.NetworkInstance != "cust" || len(p) < 40 || !net.IP(p[8:24]).Equal(net.ParseIP("2001:db8:7::1")) {
		t.Fatalf("forwarded in %v from %s", out[0].frame.GetTarget(), net.IP(p[8:24]))
	}
}
