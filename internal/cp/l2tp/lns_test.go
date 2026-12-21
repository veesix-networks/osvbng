// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The LNS end to end on the station: a LAC from the codec opens a
// tunnel to tg-1 and places calls (group_test.go), the real frontend
// takes them, and behind each call a PPP peer written here from the
// RFCs' numbers speaks to the session's link. The user plane is the
// station's: it raises no punt of its own, so a frame of the peer is
// handed to the pipeline as the driver hands over a session's punt,
// PROTOCOL_PPP from the Protocol field with the session's circuit and
// its tunnel's and its own entity ids as the arrival (ADR 0087 point
// 2), and what the link sends is read off the entity-addressed inject.

// The PPP numbers the peer speaks beyond pppoe_lac_test.go's (rfc1661
// 5 and 6; rfc1994 4; rfc1332 3; rfc5072 4).
const (
	confNak                    = 3
	termReq, termAck           = 5, 6
	protoRej, echoReq, echoRep = 8, 9, 10
	optAuth                    = 3
	pppIPCP, pppIPV6CP         = 0x8021, 0x8057
	optIPAddress               = 3
	optInterfaceID             = 1
	chapFailure                = 4
)

// peerRequest is the peer's own Configure-Request: an MRU of 1492 and
// a Magic-Number.
var peerRequest = []byte{optMRU, 4, 0x05, 0xd4, optMagic, 6, 1, 2, 3, 4}

// lnsExtras is what an LNS's sessions need of the tree beside the
// world: the loopback tg-1 is unnumbered to (our IPCP address), users
// the LOCAL identity verifies a credential against by the peer's own
// name (the mac-address variable is empty for a session with no MAC,
// ADR 0087 point 5), and a SLAAC pool.
const lnsExtras = `{
  "network-instances": {"network-instance": [{"config": {"name": "default"}, "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]}}]},
  "subscriber-management": {
    "pd-pools": {"pd-pool": [{"config": {"name": "slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}}]},
    "aaa": {"policies": {"policy": [{"config": {"name": "any", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
      "users": {"user": [{"config": {"username": "alice", "password": "pw"}}, {"config": {"username": "bob", "password": "pw", "tunnel-set": "lns-pair"}}]}},
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "slaac-pool": ["slaac"]}}]}},
  "access": {"circuits": {"circuit": [{"config": {"id": "tg-1", "unnumbered-interface": "ci-lo0"}}]}}}`

// lnsWorld is the world with the l2tp profile serving IPv6.
func lnsWorld() world {
	w := twoLNS()
	w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "preferred-lifetime": 1800, "valid-lifetime": 3600, "ra-interval": 6, "hop-limit": 64, "mtu": 1400,
	  "dns-server": ["2001:db8::53"], "dns-search": ["lab.example"]}`
	return w
}

// v6Capabilities is a member that can hold a tunnel group and serve
// IPv6 on its sessions.
func v6Capabilities() *upv1.Capabilities {
	caps := lnsCapabilities()
	caps.Ipv6, caps.NdOffload = true, true
	return caps
}

// newLnsStation is a station whose component is the LNS of tg-1, with
// the real frontend on the pipeline, and whatever a case merges into
// the tree after lnsExtras.
func newLnsStation(t *testing.T, w world, more ...string) *station {
	t.Helper()
	st := startStation(t, w, func(st *station) {
		st.plane.caps = map[string]*upv1.Capabilities{"up1": v6Capabilities(), "up2": v6Capabilities()}
		st.serve, st.faults = true, &faultyAllocator{}
	})
	for _, doc := range append([]string{lnsExtras}, more...) {
		if err := commit(t, st.ds, doc); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// accounted is the pipeline's accounting provider as a case observes
// it: every session is accounted, and each Start and Stop is kept with
// the context it was handed. It acknowledges nothing.
type accounted struct {
	mu            sync.Mutex
	starts, stops []*journalv1.SessionContext
}

func (*accounted) Plan(*journalv1.SessionContext, uint32) pipeline.AccountingPlan {
	return pipeline.AccountingPlan{Enabled: true, Authentic: journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL}
}

func (r *accounted) Start(sc *journalv1.SessionContext) {
	r.mu.Lock()
	r.starts = append(r.starts, sc)
	r.mu.Unlock()
}

func (r *accounted) Stop(sc *journalv1.SessionContext, _ *upv1.SessionCounters) {
	r.mu.Lock()
	r.stops = append(r.stops, sc)
	r.mu.Unlock()
}

func (*accounted) Interim(*journalv1.SessionContext, *upv1.SessionCounters) {}
func (*accounted) On(string)                                                {}
func (*accounted) Groups() []string                                         { return nil }
func (*accounted) Drop(string)                                              {}

// stopped waits for a session's Stop and acknowledges it as the server
// would, which is what lets the core drop the session's record (ADR
// 0033 point 5). It returns the Stop.
func (r *accounted) stopped(st *station, key string) *journalv1.SessionContext {
	st.t.Helper()
	var stop *journalv1.SessionContext
	st.eventually("the Stop of "+key, func() bool {
		if _, stops := r.of(key); len(stops) > 0 {
			stop = stops[0]
		}
		return stop != nil
	})
	st.pipe.AccountingAcked(pipeline.AccountingAck{Kind: pipeline.AckStop, SubscriberKey: key, AcctSessionID: stop.GetAccountingSessionId()})
	return stop
}

// of is the Starts and the Stops of one session.
func (r *accounted) of(key string) (starts, stops []*journalv1.SessionContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sc := range r.starts {
		if sc.GetSubscriberKey() == key {
			starts = append(starts, sc)
		}
	}
	for _, sc := range r.stops {
		if sc.GetSubscriberKey() == key {
			stops = append(stops, sc)
		}
	}
	return starts, stops
}

func (r *accounted) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.starts) + len(r.stops)
}

// faultyAllocator is the Address stage with a fault a case sets: the
// named operation fails once per setting until the case clears it.
type faultyAllocator struct {
	pipeline.Allocator
	mu   sync.Mutex
	fail map[string]error
}

func (a *faultyAllocator) set(op string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail == nil {
		a.fail = map[string]error{}
	}
	a.fail[op] = err
}

func (a *faultyAllocator) fault(op string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fail[op]
}

func (a *faultyAllocator) Bind(key string, expires, release, renewal, rebinding time.Time) (pipeline.Binding, error) {
	if err := a.fault("Bind"); err != nil {
		return pipeline.Binding{}, err
	}
	return a.Allocator.Bind(key, expires, release, renewal, rebinding)
}

func (a *faultyAllocator) BindSLAAC(key string) (pipeline.Binding, error) {
	if err := a.fault("BindSLAAC"); err != nil {
		return pipeline.Binding{}, err
	}
	return a.Allocator.BindSLAAC(key)
}

func (a *faultyAllocator) OfferSLAAC(req pipeline.AddressRequest, until time.Time) (pipeline.Binding, error) {
	if err := a.fault("OfferSLAAC"); err != nil {
		return pipeline.Binding{}, err
	}
	return a.Allocator.OfferSLAAC(req, until)
}

// held is the session the frontend holds under an entity id.
func (f *LNS) held(id string) *lnsSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[id]
}

// record is a copy of a session's context, nil when the core holds no
// session for the key.
func (st *station) record(key string) *journalv1.SessionContext {
	var sc *journalv1.SessionContext
	st.pipe.EachRecord(pipeline.SubscriberEntry(pipeline.SessionID(key)), func(r pipeline.Record) {
		if r.Context != nil {
			sc = proto.Clone(r.Context).(*journalv1.SessionContext)
		}
	})
	return sc
}

// pppPeer is the PPP peer behind one call.
type pppPeer struct {
	t   *testing.T
	st  *station
	lac *lacPeer
	// The subscriber key and the L2tpSession's entity id, our session
	// id and the LAC's.
	key, entity   string
	local, remote uint16
}

// pppPacket is one packet the link sent the peer: a control packet's
// fields, and the Information field whole for a datagram.
type pppPacket struct {
	protocol uint16
	code, id uint8
	data     []byte
	info     []byte
}

// option is the data of the first option of a type in a packet's
// option list, nil when it has none.
func option(options []byte, typ byte) []byte {
	for len(options) >= 2 && int(options[1]) >= 2 && int(options[1]) <= len(options) {
		if options[0] == typ {
			return options[2:options[1]]
		}
		options = options[options[1]:]
	}
	return nil
}

// place is the LAC's ICRQ and ICCN for a call, with the case's AVPs.
func (st *station) place(l *lacPeer, session uint16, icrq []avp, iccn ...avp) *pppPeer {
	st.t.Helper()
	l.send(0, msgICRQ, lacICRQ(session, icrq...)...)
	local := l.next(msgICRP).u16(attrAssignedSessionID)
	l.send(local, msgICCN, lacICCN(iccn...)...)
	key := lnsKey("tg-1", l.tunnel, local)
	return &pppPeer{t: st.t, st: st, lac: l, key: key, entity: pipeline.SessionID(key), local: local, remote: session}
}

// dial places a call and waits for the frontend to hold its session.
func (st *station) dial(l *lacPeer, session uint16, iccn ...avp) *pppPeer {
	st.t.Helper()
	p := st.place(l, session, nil, iccn...)
	p.taken()
	return p
}

// taken waits for the frontend to hold the call's session.
func (p *pppPeer) taken() {
	p.t.Helper()
	p.st.eventually("the frontend holds the session of "+p.key, func() bool { return p.st.lnsFe.held(p.entity) != nil })
}

// punt hands the pipeline one frame as a member punts it for the
// session.
func (p *pppPeer) punt(up, circuit string, payload []byte) {
	p.st.pipe.HandlePunt(up, &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: payload,
		Circuit: &cpriv1.CircuitRef{AcId: circuit, Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: p.lac.tunnel, SessionId: p.entity}}}})
}

// send is one control packet from the peer.
func (p *pppPeer) send(protocol uint16, code, id uint8, data []byte) {
	n := 4 + len(data)
	p.punt("up1", "tg-1", append([]byte{byte(protocol >> 8), byte(protocol), code, id, byte(n >> 8), byte(n)}, data...))
}

// next waits for the next packet of a protocol the link sent the peer;
// protocol zero is any.
func (p *pppPeer) next(what string, protocol uint16) pppPacket {
	p.t.Helper()
	var frame *cpriv1.CpFrame
	p.st.eventually(what, func() bool {
		p.st.mu.Lock()
		defer p.st.mu.Unlock()
		for i, f := range p.st.access {
			b := f.GetPayload()
			if f.GetSessionEntity() != p.entity || len(b) < 6 || protocol != 0 && binary.BigEndian.Uint16(b) != protocol {
				continue
			}
			frame = f
			p.st.access = append(p.st.access[:i:i], p.st.access[i+1:]...)
			return true
		}
		return false
	})
	if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_PPP {
		p.t.Fatalf("%s: injected as %v", what, frame.GetProtocol())
	}
	b := frame.GetPayload()
	return pppPacket{protocol: binary.BigEndian.Uint16(b), code: b[2], id: b[3], data: b[6:], info: b[2:]}
}

// want is next for a packet of one code.
func (p *pppPeer) want(what string, protocol uint16, code uint8) pppPacket {
	p.t.Helper()
	got := p.next(what, protocol)
	if got.code != code {
		p.t.Fatalf("%s: protocol %#x code %d, want code %d", what, got.protocol, got.code, code)
	}
	return got
}

// quiet says nothing waits for the peer, and silent nothing of one
// protocol.
func (p *pppPeer) quiet() bool { return p.silent(0) }

func (p *pppPeer) silent(protocol uint16) bool {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	for _, f := range p.st.access {
		if b := f.GetPayload(); f.GetSessionEntity() == p.entity && (protocol == 0 || len(b) > 1 && binary.BigEndian.Uint16(b) == protocol) {
			return false
		}
	}
	return true
}

// remove deletes one node of the running tree.
func (st *station) remove(path string) {
	st.t.Helper()
	if _, err := st.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath(path))
	}); err != nil {
		st.t.Fatal(err)
	}
}

// refuseApplies has the user plane refuse every apply, or take them
// again.
func (st *station) refuseApplies(err error) {
	st.plane.mu.Lock()
	st.plane.applyErr = err
	st.plane.mu.Unlock()
}

// echo is an Echo-Request of the peer (rfc1661 5.8) with its
// Magic-Number.
func (p *pppPeer) echo(id uint8) { p.send(lcp, echoReq, id, []byte{1, 2, 3, 4}) }

// lcpUp negotiates LCP both ways (rfc1661 5.1, 5.2) and returns the
// options of our Configure-Request.
func (p *pppPeer) lcpUp() []byte {
	p.t.Helper()
	req := p.want("our Configure-Request", lcp, confReq)
	p.send(lcp, confAck, req.id, req.data)
	p.send(lcp, confReq, 1, peerRequest)
	p.want("our Configure-Ack", lcp, confAck)
	return req.data
}

// chap answers our Challenge with the MD5 of rfc1994 4.1 over a
// password, under a name, and returns the verdict.
func (p *pppPeer) chap(name, password string) pppPacket {
	p.t.Helper()
	ch := p.want("the Challenge", pppCHAP, chapChallenge)
	value := ch.data[1 : 1+int(ch.data[0])]
	sum := md5.Sum(append(append([]byte{ch.id}, password...), value...))
	p.send(pppCHAP, chapResponse, ch.id, append(append([]byte{16}, sum[:]...), name...))
	return p.next("the verdict", pppCHAP)
}

// ipcpUp negotiates IPCP both ways (rfc1332 3.3): the peer asks for an
// address with zeros, is Nak'd the one the Address stage offered and
// asks for it. It returns that address.
func (p *pppPeer) ipcpUp() net.IP {
	p.t.Helper()
	req := p.want("our IPCP Configure-Request", pppIPCP, confReq)
	p.send(pppIPCP, confAck, req.id, req.data)
	p.send(pppIPCP, confReq, 1, []byte{optIPAddress, 6, 0, 0, 0, 0})
	nak := p.want("the Nak with the peer's address", pppIPCP, confNak)
	p.send(pppIPCP, confReq, 2, nak.data)
	p.want("the IPCP Configure-Ack", pppIPCP, confAck)
	return net.IP(option(nak.data, optIPAddress))
}

// ipv6cpUp negotiates IPv6CP both ways (rfc5072 4.1) with the peer's
// own Interface-Identifier.
func (p *pppPeer) ipv6cpUp() {
	p.t.Helper()
	req := p.want("our IPv6CP Configure-Request", pppIPV6CP, confReq)
	p.send(pppIPV6CP, confAck, req.id, req.data)
	p.send(pppIPV6CP, confReq, 1, []byte{optInterfaceID, 10, 2, 0, 0, 0, 0, 0, 0, 9})
	p.want("the IPv6CP Configure-Ack", pppIPV6CP, confAck)
}

// online runs a taken call's link to the Network-Layer phase as alice
// with IPv4 installed, and returns the options of our
// Configure-Request.
func (p *pppPeer) online() []byte {
	p.t.Helper()
	ours := p.lcpUp()
	if v := p.chap("alice", "pw"); v.code != chapSuccess {
		p.t.Fatalf("alice was answered with code %d", v.code)
	}
	p.ipcpUp()
	return ours
}

// up is a call with its session installed.
func (st *station) up(l *lacPeer, session uint16, iccn ...avp) *pppPeer {
	st.t.Helper()
	p := st.dial(l, session, iccn...)
	p.online()
	return p
}

// ended waits until neither the frontend nor the core holds the
// session and its entity is off the members.
func (p *pppPeer) ended() {
	p.t.Helper()
	p.st.eventually("the session of "+p.key+" is gone", func() bool {
		return p.st.lnsFe.held(p.entity) == nil && p.st.record(p.key) == nil && p.st.plane.l2tpSession(p.entity) == nil
	})
}

// L2TP-RAD-43 (rfc2809 4.1.2.2; ADR 0071 point 2, ADR 0087 points 1,
// 2, 5 and 7; design steps 4 to 6): an LNS session is admitted through
// the pipeline's Authenticate stage under its tunnel group's
// subscriber profile. The link negotiates LCP, challenges under the
// tunnel profile's host-name, and the peer's Response is verified by
// the LNS's own AAA. IPCP and IPv6CP then run as for PPPoE, and Commit
// applies the L2tpSession the component placed at the ICCN again, in
// place, with its addressing. The session's context carries no MAC
// and no VLAN, the ppp arm and the l2tp evidence with role LNS. A wrong
// secret is a Failure and the call's CDN; an answer that carries
// tunnel sets is a reject, since an LNS has no handoff.
func TestAnLnsSessionAuthenticatesThroughThePipeline(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001)
	ours := p.lcpUp()
	if auth := option(ours, optAuth); len(auth) != 3 || binary.BigEndian.Uint16(auth) != pppCHAP || auth[2] != 5 {
		t.Fatalf("our Configure-Request asks for authentication %x", auth)
	}
	ch := p.want("the Challenge", pppCHAP, chapChallenge)
	value := ch.data[1 : 1+int(ch.data[0])]
	if name := string(ch.data[1+len(value):]); name != "osvbng-lac" {
		t.Fatalf("the Challenge's Name is %q, want the tunnel profile's host-name", name)
	}
	sum := md5.Sum(append(append([]byte{ch.id}, "pw"...), value...))
	p.send(pppCHAP, chapResponse, ch.id, append(append([]byte{16}, sum[:]...), "alice"...))
	p.want("the Success", pppCHAP, chapSuccess)
	// Admitted and not yet installed: the entity is still the
	// component's, with no address.
	if e := st.plane.l2tpSession(p.entity); e.GetAddressing() != nil || st.record(p.key) != nil {
		t.Fatalf("before any NCP: entity %+v, record %v", e, st.record(p.key))
	}
	address := p.ipcpUp()
	p.ipv6cpUp()

	sc := st.record(p.key)
	if sc.GetAccessProtocol() != "L2TP" || sc.GetCircuit() != "tg-1" || sc.GetResilienceGroup() != "srg-1" || sc.GetSubscriberProfile() != "homes" ||
		sc.GetUsername() != "alice" || sc.GetMacAddress() != "" || sc.GetOuterVlan() != 0 || sc.GetInnerVlan() != 0 || sc.GetPppoe() != nil {
		t.Fatalf("the session's context %+v", sc)
	}
	pe := sc.GetPpp()
	if pe.GetProfile() != "lns" || pe.GetPeerMru() != 1492 || pe.GetLocalMru() != 1500 || pe.GetPeerMagic() != 0x01020304 ||
		pe.GetLocalMagic() != binary.BigEndian.Uint32(option(ours, optMagic)) || pe.GetAuthenticationProtocol() != "CHAP" || pe.GetAuthenticationOutcome() != "ACCEPTED" ||
		!pe.GetIpcpOpened() || !pe.GetIpv6CpOpened() || pe.GetLocalInterfaceId() != "00005efffe000101" || pe.GetPeerInterfaceId() != "0200000000000009" {
		t.Fatalf("the ppp arm %+v", pe)
	}
	ev := sc.GetL2Tp()
	if ev.GetRole() != journalv1.L2TpTunnelRecord_ROLE_LNS || ev.GetTunnelId() != a.tunnel || ev.GetLocalSessionId() != uint32(p.local) || ev.GetPeerSessionId() != 0x7001 ||
		ev.GetCallSerialNumber() != 4242 || ev.GetTxConnectSpeed() != 100_000_000 || ev.GetSendSequence() ||
		ev.GetProxyLcp() != journalv1.L2TpEvidence_PROXY_RENEGOTIATED || ev.GetProxyAuthentication() != journalv1.L2TpEvidence_PROXY_RENEGOTIATED {
		t.Fatalf("the l2tp evidence %+v", ev)
	}
	// The tunnel as AAA names it (ADR 0074 points 9 and 10): the LAC is
	// the client end under the SCCRQ's Host Name, we are the server end
	// under the profile's.
	if tun := sc.GetTunnel(); tun.GetType() != 3 || tun.GetMedium() != 1 || tun.GetClientEndpoint() != lacA || tun.GetServerEndpoint() == "" ||
		tun.GetClientAuthId() != "lac.example" || tun.GetServerAuthId() != "osvbng-lac" || tun.GetConnection() != "4242" || tun.GetAssignmentId() != "" {
		t.Fatalf("the tunnel attributes %+v", tun)
	}
	e := st.plane.l2tpSession(p.entity)
	if e.GetTunnelId() != a.tunnel || e.GetLocalSessionId() != uint32(p.local) || e.GetPeerSessionId() != 0x7001 || e.GetAcId() != "tg-1" || e.GetSrgId() != "srg-1" ||
		e.GetPppMtu() != 1492 || e.GetAddressing().GetIpv4Address() != address.String() || e.GetAddressing().GetSlaacPrefix() == "" ||
		e.GetAddressing().GetIpv6NextHop() != "fe80::200:0:0:9" {
		t.Fatalf("the installed entity %+v", e)
	}
	// The link's RA is the UP's to send (ADR 0087 point 6): the profile's
	// leaves and the bound prefix with A set and L clear; O set, and M
	// clear for a session with no IA_NA source (L2TP-V6-9).
	ra := e.GetIpv6Ra()
	if ra.GetMaxIntervalSeconds() != 6 || ra.GetRouterLifetimeSeconds() != 18 || ra.GetHopLimit() != 64 || ra.GetMtu() != 1400 || ra.GetManaged() || !ra.GetOther() ||
		len(ra.GetDnsServers()) != 1 || ra.GetDnsServers()[0] != "2001:db8::53" || len(ra.GetDnsSearch()) != 1 || len(ra.GetPrefixes()) != 1 ||
		ra.GetPrefixes()[0].GetPrefix() != e.GetAddressing().GetSlaacPrefix() || !ra.GetPrefixes()[0].GetAutonomous() || ra.GetPrefixes()[0].GetOnLink() ||
		ra.GetPrefixes()[0].GetValidLifetimeSeconds() != 3600 || ra.GetPrefixes()[0].GetPreferredLifetimeSeconds() != 1800 {
		t.Fatalf("the link's RA %+v", ra)
	}
	if st.counter("sessions-installed") != 1 || st.counter("ipv6cp-opened") != 1 || st.lnsFe.LinkMTU(sc) != 1492 {
		t.Fatalf("installed %d, ipv6cp opened %d, link MTU %d", st.counter("sessions-installed"), st.counter("ipv6cp-opened"), st.lnsFe.LinkMTU(sc))
	}

	// A wrong secret: the Failure, the link's Terminate-Request, and
	// when the peer has acknowledged it the CDN of row S25 with the
	// entity the component placed.
	q := st.dial(a, 0x7002)
	q.lcpUp()
	if v := q.chap("alice", "wrong"); v.code != chapFailure {
		t.Fatalf("a wrong secret was answered with code %d", v.code)
	}
	term := q.want("the Terminate-Request", lcp, termReq)
	q.send(lcp, termAck, term.id, nil)
	cdn := a.next(msgCDN)
	wantResult(t, cdn, resultCallAdministrative)
	if cdn.h.sessionID != 0x7002 {
		t.Fatalf("the CDN is to session %#x", cdn.h.sessionID)
	}
	q.ended()

	// A user whose answer names a tunnel set.
	r := st.dial(a, 0x7003)
	r.lcpUp()
	if v := r.chap("bob", "pw"); v.code != chapFailure {
		t.Fatalf("an answer with tunnel sets was answered with code %d", v.code)
	}
	term = r.want("the Terminate-Request", lcp, termReq)
	r.send(lcp, termAck, term.id, nil)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	r.ended()
	if st.plane.l2tpSession(p.entity) == nil || st.counter("sessions-installed") != 1 {
		t.Fatal("a refused session touched the installed one")
	}
}

// L2TP-SEC-4 (rfc3193 3.2; ADR 0075 point 9, ADR 0072 point 3): the
// l2tp profile's max-mru is the link's MRU ceiling. Ours is requested
// at it, a peer's above it is Nak'd down to it, and the MRU the peer
// then holds is the session's PPP MTU and the link MTU the MSS clamp
// is derived from.
func TestLnsMruCeilingIsTheProfilesMaxMru(t *testing.T) {
	w := lnsWorld()
	w.profile += `, "max-mru": 1400`
	st := newLnsStation(t, w)
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001)
	req := p.want("our Configure-Request", lcp, confReq)
	if mru := option(req.data, optMRU); len(mru) != 2 || binary.BigEndian.Uint16(mru) != 1400 {
		t.Fatalf("our Configure-Request's MRU option %x", mru)
	}
	p.send(lcp, confAck, req.id, req.data)
	p.send(lcp, confReq, 1, peerRequest)
	nak := p.want("the Nak of an MRU above the ceiling", lcp, confNak)
	if mru := option(nak.data, optMRU); len(mru) != 2 || binary.BigEndian.Uint16(mru) != 1400 {
		t.Fatalf("the Nak's MRU option %x", mru)
	}
	p.send(lcp, confReq, 2, []byte{optMRU, 4, 0x05, 0x78, optMagic, 6, 1, 2, 3, 4})
	p.want("our Configure-Ack", lcp, confAck)
	if v := p.chap("alice", "pw"); v.code != chapSuccess {
		t.Fatalf("alice was answered with code %d", v.code)
	}
	p.ipcpUp()
	if e := st.plane.l2tpSession(p.entity); e.GetPppMtu() != 1400 || st.lnsFe.LinkMTU(st.record(p.key)) != 1400 {
		t.Fatalf("ppp_mtu %d, link MTU %d", e.GetPppMtu(), st.lnsFe.LinkMTU(st.record(p.key)))
	}
}

// L2TP-116, L2TP-169 (rfc2661 5.6, 7.4; row N9 and row S25; design
// step 7): an installed session that ends from our side, here by the
// pipeline's routine as an operator's clear runs it, is the frontend's
// Ending, which sends the CDN: to the LAC's session id, with ours as
// the Assigned Session ID and the Result Code of the cause. The
// routine deletes the entity. No rfc3145 AVP rides it (vbng #563).
func TestEndingSendsACdn(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.up(a, 0x7001)
	if err := st.pipe.Terminate(p.key, adminReset); err != nil {
		t.Fatal(err)
	}
	cdn := a.next(msgCDN)
	wantResult(t, cdn, resultCallAdministrative)
	wantU16(t, cdn, attrAssignedSessionID, p.local)
	// rfc3145 section 2: the PPP Disconnect Cause Code AVP is type 46.
	if _, carried := cdn.m.value(0, attr(46)); cdn.h.sessionID != 0x7001 || carried || len(cdn.m.avps) != 2 {
		t.Fatalf("the CDN is to session %#x with %d AVPs; a disconnect cause rides it: %v", cdn.h.sessionID, len(cdn.m.avps), carried)
	}
	p.ended()
	st.settled()
	if !a.heardNone() || st.held(a.tunnel).t.snapshot().sessions != 0 {
		t.Fatal("a second CDN, or the call is still on its tunnel")
	}
}

// L2TP-RAD-46 (rfc2809 section 5; ADR 0071 point 2): a client's PPP
// termination ends the session and the tunnel server then clears the
// call. The peer's Terminate-Request is acknowledged (rfc1661 5.5),
// and one Restart time later (3.7; 4.1, RTR in Opened; 4.4
// Zero-Restart-Count) the session ends through the routine as the
// peer's own request and the LAC gets the CDN, at each point of the
// session's life: installed (the routine deletes the entity), admitted
// with no NCP open yet, and not yet authenticated (the component
// deletes the entity it placed).
func TestAClientsTerminateRequestEndsTheLnsSessionWithACdn(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	installed := st.up(a, 0x7001)
	admitted := st.dial(a, 0x7002)
	admitted.lcpUp()
	if v := admitted.chap("alice", "pw"); v.code != chapSuccess {
		t.Fatalf("alice was answered with code %d", v.code)
	}
	establishing := st.dial(a, 0x7003)
	establishing.lcpUp()
	for _, p := range []*pppPeer{installed, admitted, establishing} {
		p.send(lcp, termReq, 9, nil)
		if ack := p.want("the Terminate-Ack", lcp, termAck); ack.id != 9 {
			t.Fatalf("the Terminate-Ack's Identifier is %d", ack.id)
		}
		st.advance(3 * time.Second)
		st.lnsFe.tick(st.now())
		cdn := a.next(msgCDN)
		wantResult(t, cdn, resultCallLostCarrier)
		if cdn.h.sessionID != p.remote {
			t.Fatalf("the CDN is to session %#x, want %#x", cdn.h.sessionID, p.remote)
		}
		p.ended()
	}
	st.settled()
	if st.counter("terminate-requests-received") != 3 || st.held(a.tunnel).t.snapshot().sessions != 0 {
		t.Fatalf("terminate-requests-received %d, sessions %d", st.counter("terminate-requests-received"), st.held(a.tunnel).t.snapshot().sessions)
	}
}

// rfc1661 3.7: the receiver of a Terminate-Request "MUST NOT
// disconnect until at least one Restart time has passed after sending
// a Terminate-Ack"; 4.1 gives the Opened state tld, zrc, sta and
// Stopping for the event, and 4.4's Zero-Restart-Count is the pause
// "allowing traffic to be processed by the peer". An LNS session's
// disconnect is its call's CDN, which a LAC turns into the link going
// down under the client: sent at once it can overtake the
// Terminate-Ack. So the Ack leaves, no CDN leaves and the session
// stays for one Restart time (the l2tp profile's restart-timer, 3 s),
// a second Terminate-Request inside the pause is acknowledged again
// and does not extend it (4.1, RTR in Stopping: sta), and then the
// session ends once, as the peer's own request, with the CDN of that
// cause (row S25).
func TestAClientsTerminateRequestIsAcknowledgedOneRestartTimeBeforeTheCdn(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.up(a, 0x7001)
	s := st.lnsFe.held(p.entity)
	p.send(lcp, termReq, 9, nil)
	if ack := p.want("the Terminate-Ack", lcp, termAck); ack.id != 9 {
		t.Fatalf("the Terminate-Ack's Identifier is %d", ack.id)
	}
	st.advance(2 * time.Second)
	st.lnsFe.tick(st.now())
	p.send(lcp, termReq, 10, nil)
	if ack := p.want("the second Terminate-Ack", lcp, termAck); ack.id != 10 {
		t.Fatalf("the second Terminate-Ack's Identifier is %d", ack.id)
	}
	st.advance(time.Second - time.Millisecond)
	st.lnsFe.tick(st.now())
	st.settled()
	if st.lnsFe.held(p.entity) != s || st.record(p.key) == nil || st.plane.l2tpSession(p.entity) == nil || !a.heardNone() {
		t.Fatal("the session ended, or a CDN left, before one Restart time had passed")
	}
	st.advance(time.Millisecond)
	st.lnsFe.tick(st.now())
	cdn := a.next(msgCDN)
	wantResult(t, cdn, releaseResult(userRequest))
	if cdn.h.sessionID != p.remote {
		t.Fatalf("the CDN is to session %#x, want %#x", cdn.h.sessionID, p.remote)
	}
	a.ack()
	p.ended()
	s.mu.Lock()
	cause := s.closeCause
	s.mu.Unlock()
	if cause != userRequest {
		t.Fatalf("the session ended with %v, want the peer's own request", cause)
	}
	// Once: a later tick finds nothing to end and nothing more is sent.
	st.advance(10 * time.Second)
	st.lnsFe.tick(st.now())
	st.settled()
	if !a.heardNone() || !p.silent(lcp) || st.held(a.tunnel).t.snapshot().sessions != 0 || st.counter("terminate-requests-received") != 2 {
		t.Fatalf("a second goodbye, or the call stays: %d sessions", st.held(a.tunnel).t.snapshot().sessions)
	}
}

// A CDN from the LAC inside the pause that follows a client's
// Terminate-Request (rows N8 and R5; design reading 18): the LAC
// cleared the call first, so the session ends then, once, and no CDN
// answers, at the time or when the pause would have run out.
func TestACdnFromTheLacInsideThePauseAfterATerminateRequestEndsTheSessionOnce(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.up(a, 0x7001)
	p.send(lcp, termReq, 9, nil)
	p.want("the Terminate-Ack", lcp, termAck)
	st.advance(time.Second)
	st.lnsFe.tick(st.now())
	a.send(p.local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, p.remote)...)
	p.ended()
	st.advance(5 * time.Second)
	st.lnsFe.tick(st.now())
	st.settled()
	if !a.heardNone() || !p.silent(lcp) || st.held(a.tunnel).t.snapshot().sessions != 0 {
		t.Fatalf("a CDN was answered, or the call stays: %d sessions", st.held(a.tunnel).t.snapshot().sessions)
	}
}

// L2TP-76 to L2TP-80, L2TP-RAD-35 (rfc2661 4.4.4, 4.4.5; rfc2809
// 4.1.2.2; design readings 6 and 24): an LNS keeps the call's Calling
// Number, Called Number, Sub-Address, connect speeds and Private Group
// ID on the session's evidence and shows them in the subscriber's l2tp
// block, with the role, the tunnel, both session ids, what became of
// the proxy AVPs and whether Ns is sent. No call is refused by them.
// The counters the session's link and its install feed are leaves of
// the module.
func TestAnLnsKeepsTheCallsNumbersAsEvidence(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.place(a, 0x7001, []avp{avpOctets(attrCallingNumber, []byte("0123")), avpOctets(attrCalledNumber, []byte("4567")), avpOctets(attrSubAddress, []byte("89"))},
		avpU32(attrRxConnectSpeed, 20_000_000), avpOctets(attrPrivateGroupID, []byte("vpn-7")))
	p.taken()
	p.online()
	ev := st.record(p.key).GetL2Tp()
	if ev.GetCallingNumber() != "0123" || ev.GetCalledNumber() != "4567" || ev.GetSubAddress() != "89" || ev.GetPrivateGroupId() != "vpn-7" ||
		ev.GetTxConnectSpeed() != 100_000_000 || ev.GetRxConnectSpeed() != 20_000_000 {
		t.Fatalf("the evidence %+v", ev)
	}
	// ADR 0128: the ICRQ's AVPs and then the ICCN's, as they arrived.
	if kept := ev.GetCallAvps(); !bytes.Contains(kept, []byte("0123")) || !bytes.Contains(kept, []byte("vpn-7")) ||
		bytes.Index(kept, []byte("0123")) > bytes.Index(kept, []byte("vpn-7")) {
		t.Fatalf("the call's AVPs %x", kept)
	}
	if err := st.comp.AddProviders(st.pipe.StateProvider(), NewStateProvider(st.pipe), st.c.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, st.comp)
	tree, err := st.comp.State(context.Background(), nil, []config.Path{l2tpRoot, pipeline.SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	sub := "/subscriber-management/subscribers/subscriber[id=" + p.entity + "]/state/"
	counters := "/subscriber-management/l2tp/statistics/state/counters/"
	for leaf, want := range map[string]string{
		sub + "access-protocol":           "osvbng-l2tp:L2TP",
		sub + "mac-address":               "<absent>",
		sub + "l2tp/role":                 "LNS",
		sub + "l2tp/tunnel":               a.tunnel,
		sub + "l2tp/local-session-id":     itoa(uint64(p.local)),
		sub + "l2tp/peer-session-id":      itoa(0x7001),
		sub + "l2tp/call-serial-number":   "4242",
		sub + "l2tp/calling-number":       "0123",
		sub + "l2tp/called-number":        "4567",
		sub + "l2tp/sub-address":          "89",
		sub + "l2tp/tx-connect-speed":     "100000000",
		sub + "l2tp/rx-connect-speed":     "20000000",
		sub + "l2tp/private-group-id":     "vpn-7",
		sub + "l2tp/proxy-lcp":            "RENEGOTIATED",
		sub + "l2tp/proxy-authentication": "RENEGOTIATED",
		sub + "l2tp/sequencing":           "false",
		counters + "sessions-installed":   "1",
		counters + "calls-accepted":       "1",
	} {
		if got := leafOf(tree, leaf); got != want {
			t.Errorf("%s = %q, want %q", leaf, got, want)
		}
	}
}

// L2TP-110, L2TP-114, L2TP-83, L2TP-109 (rfc2661 5.4; ADR 0069 point
// 6): the LNS never enables data sequencing by itself. The entity
// Commit installs sends Ns exactly when the ICCN carried Sequencing
// Required, as the entity the component placed did, and the evidence
// and the state say the same.
func TestAnLnsSessionSendsNoNsUnlessTheIccnRequiredIt(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	plain, sequenced := st.up(a, 0x7001), st.up(a, 0x7002, avpOctets(attrSequencingRequired, nil))
	for p, want := range map[*pppPeer]bool{plain: false, sequenced: true} {
		e := st.plane.l2tpSession(p.entity)
		if e.GetAddressing().GetIpv4Address() == "" || e.GetSendSequence() != want || st.record(p.key).GetL2Tp().GetSendSequence() != want {
			t.Errorf("a session whose ICCN required sequencing %v: entity %+v", want, e)
		}
	}
}

// L2TP-TR-8, L2TP-TR-21, L2TP-TR-22 (TR-459 R-27, R-106, R-107; ADR
// 0073 point 2, ADR 0087 point 1): the L2tpSession Commit installs
// requests the LCP echo offload for that session, with the profile's
// interval and misses and both Magic-Numbers of the link, ours for the
// Echo-Requests the UP sends and the peer's for those it verifies. A
// profile with echo-interval 0 asks for none. The entity is built from
// the record alone, an empty one included, which is how the core
// learns its type.
func TestL2tpSessionEntityCarriesTheEchoOffload(t *testing.T) {
	w := lnsWorld()
	w.profile += `, "echo-interval": 20, "echo-misses": 4`
	st := newLnsStation(t, w)
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001)
	ours := p.online()
	echo := st.plane.l2tpSession(p.entity).GetLcpEchoOffload()
	if !echo.GetEnabled() || echo.GetIntervalSeconds() != 20 || echo.GetMaxMissed() != 4 || echo.GetRxMagic() != 0x01020304 ||
		echo.GetTxMagic() != binary.BigEndian.Uint32(option(ours, optMagic)) || echo.GetTxMagic() == 0 {
		t.Fatalf("the echo offload %+v", echo)
	}
	sc := st.record(p.key)
	sc.GetPpp().EchoIntervalSeconds = 0
	off := st.lnsFe.Entity(sc, pipeline.EntityCommon{ID: p.entity}).GetL2TpSession()
	if off.GetLcpEchoOffload().GetEnabled() || off.GetId() != p.entity || off.GetTunnelId() != a.tunnel {
		t.Fatalf("with echo-interval 0: %+v", off)
	}
	if empty := st.lnsFe.Entity(&journalv1.SessionContext{AccessProtocol: "L2TP"}, pipeline.EntityCommon{}); empty.GetL2TpSession() == nil {
		t.Fatalf("the entity of an empty record: %+v", empty)
	}
}

// What a LAC that answered the call forwards of the link (rfc2661
// 4.4.5): the Configure-Request it last sent the client, from its
// first option, asking for CHAP with MD5 or for PAP, each with a
// Magic-Number, and the client's own, which is peerRequest.
var (
	lastSentCHAP = []byte{optAuth, 5, 0xc2, 0x23, 5, optMagic, 6, 9, 9, 9, 9}
	lastSentPAP  = []byte{optAuth, 4, 0xc0, 0x23, optMagic, 6, 9, 9, 9, 9}
)

// forwardedLCP is the three proxy LCP AVPs with a Last Sent request.
func forwardedLCP(lastSent []byte) []avp {
	return []avp{avpOctets(attrInitialReceivedConfreq, peerRequest), avpOctets(attrLastSentConfreq, lastSent), avpOctets(attrLastReceivedConfreq, peerRequest)}
}

// proxyCHAP is the five proxy authentication AVPs of a CHAP exchange
// the LAC ran with alice under Identifier 7: the Response is rfc1994
// 4.1's MD5 over the Identifier, a secret and the Challenge.
func proxyCHAP(secret string) []avp {
	challenge := []byte("the LAC's challenge")
	sum := md5.Sum(append(append([]byte{7}, secret...), challenge...))
	return []avp{avpU16(attrProxyAuthenType, proxyAuthenCHAP), avpOctets(attrProxyAuthenName, []byte("alice")),
		avpOctets(attrProxyAuthenChallenge, challenge), avpU16(attrProxyAuthenID, 7), avpOctets(attrProxyAuthenResponse, sum[:])}
}

// adopting is the world whose l2tp profile adopts both halves of what
// a LAC forwards.
func adopting() world {
	w := lnsWorld()
	w.profile += `, "proxy-lcp": "ADOPT", "proxy-authentication": "ADOPT"`
	return w
}

// proxies is what became of the proxy AVPs on a session's record.
func (st *station) proxies(key string) (lcp, authentication journalv1.L2TpEvidence_Proxy) {
	ev := st.record(key).GetL2Tp()
	return ev.GetProxyLcp(), ev.GetProxyAuthentication()
}

const (
	adopted      = journalv1.L2TpEvidence_PROXY_ADOPTED
	renegotiated = journalv1.L2TpEvidence_PROXY_RENEGOTIATED
)

// L2TP-87, L2TP-88 (rfc2661 4.4.5; ADR 0077 point 7): "This AVP MUST be
// present if proxy authentication is to be utilized. If it is not
// present ... requiring a restart of the authentication phase at the
// LNS". Under a profile that adopts both halves, an ICCN with the
// proxy LCP AVPs and no Proxy Authen Type has its LCP adopted, no
// Configure-Request leaving, and the LNS authenticates the subscriber
// itself with a fresh Challenge, sent when the call is established.
// The same holds for a Type whose set lacks an AVP the section
// requires with it.
func TestTheLnsAuthenticatesItselfWithoutAProxyAuthenType(t *testing.T) {
	st := newLnsStation(t, adopting())
	a := st.lac(lacA, 0x5001)
	a.open()
	incomplete := append(forwardedLCP(lastSentCHAP), proxyCHAP("pw")[:2]...)
	for i, iccn := range [][]avp{forwardedLCP(lastSentCHAP), incomplete} {
		p := st.dial(a, 0x7001+uint16(i), iccn...)
		if v := p.chap("alice", "pw"); v.code != chapSuccess {
			t.Fatalf("our own Challenge was answered and the verdict is code %d", v.code)
		}
		p.ipcpUp()
		if lcp, authentication := st.proxies(p.key); lcp != adopted || authentication != renegotiated {
			t.Fatalf("proxy lcp %v, proxy authentication %v", lcp, authentication)
		}
		// The link's sides are the record's: ours what the LAC sent.
		if pe := st.record(p.key).GetPpp(); pe.GetLocalMagic() != 0x09090909 || pe.GetPeerMagic() != 0x01020304 || pe.GetPeerMru() != 1492 || pe.GetAuthenticationProtocol() != "CHAP" {
			t.Fatalf("the adopted link %+v", pe)
		}
	}
}

// ADR 0077 points 6 and 7 (design reading 31, row N5): under the
// default, RENEGOTIATE, the LNS negotiates LCP from the start and runs
// its own authentication whatever the ICCN carried, and the session's
// evidence says so for both halves.
func TestRenegotiateRunsItsOwnAuthenticationAtTheLns(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001, append(forwardedLCP(lastSentCHAP), proxyCHAP("pw")...)...)
	ours := p.online()
	if magic := option(ours, optMagic); len(magic) != 4 || binary.BigEndian.Uint32(magic) == 0x09090909 {
		t.Fatalf("our Configure-Request's Magic-Number %x is the LAC's", magic)
	}
	if lcp, authentication := st.proxies(p.key); lcp != renegotiated || authentication != renegotiated {
		t.Fatalf("proxy lcp %v, proxy authentication %v", lcp, authentication)
	}
	// An ICCN without the Initial Received request (rfc2661 6.8: each
	// of the three "MAY" be there) is treated the same.
	q := st.dial(a, 0x7002, avpOctets(attrLastSentConfreq, lastSentCHAP), avpOctets(attrLastReceivedConfreq, peerRequest))
	q.online()
	if lcp, authentication := st.proxies(q.key); lcp != renegotiated || authentication != renegotiated {
		t.Fatalf("proxy lcp %v, proxy authentication %v", lcp, authentication)
	}
}

// ADR 0077 point 8, L2TP-RAD-43 (rfc2661 4.4.5): adopted
// authentication goes "to the LNS's own AAA as the credentials of the
// subscriber": the proxy Challenge, Identifier and Response as the
// CHAP credential, or the proxy Response as the PAP password. Nothing
// is sent when the call is established: the link is opened by the
// session's first frame, whose context the Authenticate stage runs
// in, and that frame, an NCP request of a peer the LAC has already
// told it is authenticated, is then answered. A rejection ends the
// session with the link's Terminate-Request and the call's CDN, with
// no second attempt by renegotiation. A record that is not acceptable
// (an MRU above the ceiling) is not adopted and the link negotiates.
func TestAdoptedProxyAuthenticationReachesAaaAsTheCredentials(t *testing.T) {
	st := newLnsStation(t, adopting())
	a := st.lac(lacA, 0x5001)
	a.open()
	pap := []avp{avpU16(attrProxyAuthenType, proxyAuthenPAP), avpOctets(attrProxyAuthenName, []byte("alice")), avpU16(attrProxyAuthenID, 3), avpOctets(attrProxyAuthenResponse, []byte("pw"))}
	for i, c := range []struct {
		iccn     []avp
		protocol string
	}{
		{append(forwardedLCP(lastSentCHAP), proxyCHAP("pw")...), "CHAP"},
		{append(forwardedLCP(lastSentPAP), pap...), "PAP"},
	} {
		p := st.dial(a, 0x7001+uint16(i), c.iccn...)
		st.settled()
		if !p.quiet() || st.record(p.key) != nil {
			t.Fatalf("%s: something left before the peer spoke", c.protocol)
		}
		p.send(pppIPCP, confReq, 1, []byte{optIPAddress, 6, 0, 0, 0, 0})
		req := p.want("our IPCP Configure-Request", pppIPCP, confReq)
		p.send(pppIPCP, confAck, req.id, req.data)
		nak := p.want("the Nak with the peer's address", pppIPCP, confNak)
		p.send(pppIPCP, confReq, 2, nak.data)
		p.want("the IPCP Configure-Ack", pppIPCP, confAck)
		sc := st.record(p.key)
		if lcp, authentication := st.proxies(p.key); lcp != adopted || authentication != adopted || sc.GetUsername() != "alice" ||
			sc.GetPpp().GetAuthenticationProtocol() != c.protocol || sc.GetPpp().GetAuthenticationOutcome() != "ACCEPTED" {
			t.Fatalf("%s: proxy lcp %v, proxy authentication %v, context %+v", c.protocol, lcp, authentication, sc)
		}
	}

	// The LAC's exchange does not verify here.
	refused := st.dial(a, 0x7003, append(forwardedLCP(lastSentCHAP), proxyCHAP("wrong")...)...)
	refused.send(pppIPCP, confReq, 1, []byte{optIPAddress, 6, 0, 0, 0, 0})
	term := refused.want("the Terminate-Request", 0, termReq)
	if term.protocol != lcp || !refused.quiet() {
		t.Fatalf("a refused adopted authentication was answered with protocol %#x, or with more", term.protocol)
	}
	refused.send(lcp, termAck, term.id, nil)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	refused.ended()

	// Nothing acceptable to adopt: negotiated from the first frame on.
	wide := []byte{optMRU, 4, 0x06, 0x40, optAuth, 5, 0xc2, 0x23, 5, optMagic, 6, 9, 9, 9, 9}
	p := st.dial(a, 0x7004, append(forwardedLCP(wide), proxyCHAP("pw")...)...)
	p.send(pppIPCP, confReq, 1, []byte{optIPAddress, 6, 0, 0, 0, 0})
	p.online()
	if lcp, authentication := st.proxies(p.key); lcp != renegotiated || authentication != renegotiated {
		t.Fatalf("an unacceptable record: proxy lcp %v, proxy authentication %v", lcp, authentication)
	}
}

// Design step 4 as built: a link that waits for its first frame is not
// kept for ever. A peer that never speaks is given the time a
// negotiating LCP gives a silent one, Max-Configure Restart timers
// (rfc1661 4.6), and the call is then ended with the CDN for a lost
// carrier and its entity deleted.
func TestAnAdoptedLinkWhosePeerNeverSpeaksIsEnded(t *testing.T) {
	w := adopting()
	w.profile += `, "restart-timer": 2, "max-configure": 3`
	st := newLnsStation(t, w)
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001, append(forwardedLCP(lastSentCHAP), proxyCHAP("pw")...)...)
	st.settled()
	st.advance(5 * time.Second)
	st.lnsFe.tick(st.now())
	st.settled()
	if st.lnsFe.held(p.entity) == nil || !a.heardNone() {
		t.Fatal("the link was given up before Max-Configure Restart timers")
	}
	st.advance(time.Second)
	st.lnsFe.tick(st.now())
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	p.ended()
	if !p.quiet() || st.dropped("refused: no frame before the link opened") != 1 {
		t.Fatalf("the silent peer was sent something, or its end was not counted: %d", st.dropped("refused: no frame before the link opened"))
	}

	// The same from the frontend's own timer, as main runs it.
	q := st.dial(a, 0x7002, append(forwardedLCP(lastSentCHAP), proxyCHAP("pw")...)...)
	st.settled()
	st.advance(6 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		st.lnsFe.Run(ctx)
		close(done)
	}()
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	q.ended()
	cancel()
	<-done
}

// L2TP-RAD-48 with the LNS's half of ADR 0071 point 5 (rows N8 and R5;
// design reading 18 and step 7): a CDN from the LAC, or a StopCCN,
// ends the session through the pipeline's one routine, whose steps
// stop its accounting, and no CDN is sent in answer. The routine
// deletes the entity of a session the core holds and of an admission
// in flight; a link that was not admitted has nothing with the core
// and the component deletes the entity it placed.
//
// rfc2809 section 5, "the tunnel server stops accounting": the
// installed session was accounted from its Commit, one Start, and the
// CDN draws exactly one Stop for it, sent on the serving member's
// final report with the terminate cause the CDN's Result Code maps to
// (design, after table R: 1 is LOST_CARRIER). A session that never
// reached Commit has no Start and no Stop.
func TestACdnFromTheLacEndsTheLnsSessionWithAStop(t *testing.T) {
	st := newLnsStation(t, twoLNS())
	acct := &accounted{}
	st.pipe.SetAccounting(acct)
	a := st.lac(lacA, 0x5001)
	a.open()
	installed := st.up(a, 0x7001)
	if starts, stops := acct.of(installed.key); len(starts) != 1 || len(stops) != 0 {
		t.Fatalf("at Commit: %d Starts, %d Stops", len(starts), len(stops))
	}
	admitted := st.dial(a, 0x7002)
	admitted.lcpUp()
	if v := admitted.chap("alice", "pw"); v.code != chapSuccess {
		t.Fatalf("alice was answered with code %d", v.code)
	}
	establishing := st.dial(a, 0x7003)
	for _, p := range []*pppPeer{installed, admitted, establishing} {
		a.send(p.local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, p.remote)...)
		if p != installed {
			p.ended()
		}
	}
	// The routine took the session off the members and holds its
	// record STOP_PENDING for the serving member's last counters (ADR
	// 0033 point 5); no Stop has gone yet.
	st.eventually("the installed session is off the members", func() bool {
		return st.lnsFe.held(installed.entity) == nil && st.plane.l2tpSession(installed.entity) == nil
	})
	st.settled()
	if _, stops := acct.of(installed.key); len(stops) != 0 || st.record(installed.key).GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING {
		t.Fatalf("before the final report: %d Stops, record %v", len(stops), st.record(installed.key).GetAccountingState())
	}
	// The final report, as a UP sends it once the entity is gone
	// (TR-459 R-100), sends the Stop; the server's acknowledgement
	// ends the record.
	st.pipe.OnSessionStats(bus.Event{Key: "up1", Msg: &upv1.SessionStatsReport{SessionId: installed.entity, Final: true}})
	stop := acct.stopped(st, installed.key)
	installed.ended()
	starts, stops := acct.of(installed.key)
	if len(starts) != 1 || len(stops) != 1 || stop.GetTerminateCause() != lostCarrier ||
		stop.GetAccountingSessionId() == "" || stop.GetAccountingSessionId() != starts[0].GetAccountingSessionId() {
		t.Fatalf("%d Starts, %d Stops, the Stop %+v", len(starts), len(stops), stop)
	}
	if n := acct.total(); n != 2 {
		t.Fatalf("%d accounting records, want the one session's Start and Stop", n)
	}
	if !a.heardNone() || st.held(a.tunnel).t.snapshot().sessions != 0 || st.counter("sessions-installed") != 1 {
		t.Fatalf("a CDN was answered, or a call stays: %d sessions", st.held(a.tunnel).t.snapshot().sessions)
	}
	// No Terminate-Request follows the call: the link went with it.
	st.mu.Lock()
	for _, f := range st.access {
		if b := f.GetPayload(); len(b) > 2 && binary.BigEndian.Uint16(b) == lcp && b[2] == termReq {
			t.Error("a Terminate-Request was sent on a call the LAC cleared")
		}
	}
	st.mu.Unlock()

	// The tunnel going under its sessions.
	b := st.lac(lacA, 0x5002)
	b.open()
	last := st.up(b, 0x7001)
	b.send(0, msgStopCCN, avpU16(attrAssignedTunnelID, 0x5002), avpResult(result{code: stopShuttingDown}))
	// A StopCCN's cause is LOST_SERVICE (design, after table R). The
	// member still holds the session's counters, so its Stop waits for
	// the final report like any other ending's and goes once (ADR 0033
	// point 5 as its amendment of 2026-12-14 reads it; osvbng #664).
	// The report is the member's answer to the session leaving it, so
	// the test waits for that as the first ending above does: sent
	// before the routine holds the record STOP_PENDING, the report
	// finds no Stop to complete and the Stop waits for the ten second
	// bound, which failed this case under a loaded `make ci`.
	st.eventually("the session under the tunnel is off the members", func() bool {
		return st.lnsFe.held(last.entity) == nil && st.plane.l2tpSession(last.entity) == nil &&
			st.record(last.key).GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING
	})
	st.settled()
	if _, stops := acct.of(last.key); len(stops) != 0 {
		t.Fatalf("%d Stops before the member's final report", len(stops))
	}
	st.pipe.OnSessionStats(bus.Event{Key: "up1", Msg: &upv1.SessionStatsReport{SessionId: last.entity, Final: true}})
	if stop := acct.stopped(st, last.key); stop.GetTerminateCause() != lostService {
		t.Fatalf("the Stop after a StopCCN carries %v", stop.GetTerminateCause())
	}
	last.ended()
}

// ADR 0087 point 1, ADR 0070 point 5, ADR 0032 point 1 (design "The
// journal"; RS-7): after a CP restart an installed session is rebuilt
// from its record by its next frame, with nothing renegotiated: the
// peer's Echo-Request is answered with our Magic-Number, and both NCPs
// are Opened as the record left them. A call a restore finds established
// whose session never reached the record is ended with the CDN of row
// S35 and its entity deleted. A session on record whose call did not
// resume (its ICCN was still unacknowledged in the tunnel's record, so
// the tunnel withdrew it) is ended through the routine.
func TestATakeoverRebuildsAnLnsSessionFromItsRecord(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	kept := st.dial(a, 0x7001)
	ours := kept.online()
	kept.ipv6cpUp()
	unrecorded := st.dial(a, 0x7002)
	// The acknowledgement of both ICCNs leaves, and with it the record
	// that no longer lists the calls as in their exchange.
	st.advance(zlbDelay)
	st.settled()
	late := st.up(a, 0x7003)
	before := st.plane.l2tpSession(kept.entity)
	st.takeover()

	a.next(msgHello)
	a.ack()
	ended := map[uint16]bool{}
	for range 2 {
		cdn := a.next(msgCDN)
		a.ack()
		wantResult(t, cdn, resultCallWithdrawn)
		ended[cdn.h.sessionID] = true
	}
	if !ended[0x7002] || !ended[0x7003] {
		t.Fatalf("the calls withdrawn: %v", ended)
	}
	unrecorded.ended()
	late.ended()
	if st.record(kept.key) == nil || st.lnsFe.held(kept.entity) != nil || st.counter("sessions-rebuilt") != 0 {
		t.Fatal("the kept session is gone, or was rebuilt before a frame of it")
	}

	// rfc1661 5.8: an Echo-Reply carries the sender's Magic-Number.
	kept.send(lcp, echoReq, 5, []byte{1, 2, 3, 4})
	reply := kept.want("the Echo-Reply", lcp, echoRep)
	if reply.id != 5 || string(reply.data[:4]) != string(option(ours, optMagic)) || st.counter("sessions-rebuilt") != 1 {
		t.Fatalf("the Echo-Reply %+v; rebuilt %d", reply, st.counter("sessions-rebuilt"))
	}
	s := st.lnsFe.held(kept.entity)
	if !kept.quiet() || !proto.Equal(st.plane.l2tpSession(kept.entity), before) || !s.installed || !s.v4Installed || !s.v6Installed || !s.link.IPv6Opened() {
		t.Fatalf("something was renegotiated, or the entity changed:\n%+v\n%+v", st.plane.l2tpSession(kept.entity), before)
	}
	// A frame of a session with no record is nobody's.
	late.send(lcp, echoReq, 6, []byte{1, 2, 3, 4})
	if !late.silent(lcp) || st.dropped("dropped: frame for an unknown session") != 1 {
		t.Fatal("a frame of an ended session was answered")
	}
	// The rebuilt session ends like any other.
	if err := st.pipe.Terminate(kept.key, adminReset); err != nil {
		t.Fatal(err)
	}
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	kept.ended()
}

// ADR 0087 points 2 and 3, ADR 0065 point 3 (design step 4): a PPP
// frame is the session's the arrival names, on the session's own
// circuit. A frame whose arrival names no session, or one nobody
// holds, and a frame on another circuit are dropped and counted; with
// the key's lock away nothing runs. A frame the user plane will not
// send is counted and nothing more. The Place stage refuses nothing on
// a tunnel group's circuit, which is in one group; what it says of a
// frame that came on a circuit of several (another member's copy, a
// group the circuit is not in) is obeyed all the same.
func TestAFrameThatIsNoSessionsIsDropped(t *testing.T) {
	w := twoLNS()
	w.acConfig = `, "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "resilience-groups": ["srg-1", "srg-2"], "subscriber-profile": "homes", "pppoe-profile": "ppp-std"`
	w.locals2 = `{"config": {"network-instance": "default", "address": "192.0.2.2"}}`
	st := newLnsStation(t, w, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-3", "virtual-mac": "02:00:5e:00:01:03", "active-member": "up1"}, "members": {"member": [{"config": {"user-plane": "up1"}}]}}]}}}`)
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.up(a, 0x7001)
	unknown := "dropped: frame for an unknown session"
	request := []byte{0xc0, 0x21, echoReq, 1, 0, 8, 1, 2, 3, 4}

	st.pipe.HandlePunt("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: request,
		Circuit: &cpriv1.CircuitRef{AcId: "tg-1", Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: a.tunnel}}}})
	(&pppPeer{t: t, st: st, lac: a, entity: "sess-nobody"}).echo(1)
	p.punt("up1", "ac-1", request)
	if st.dropped(unknown) != 3 || !p.quiet() {
		t.Fatalf("%d frames dropped as nobody's", st.dropped(unknown))
	}
	// A frame of a session the core does not hold yet, on a circuit of
	// two groups, from the member that is not its group's active one.
	fresh := st.dial(a, 0x7002)
	fresh.want("our Configure-Request", lcp, confReq)
	fresh.punt("up2", "ac-1", request)
	if st.dropped(unknown) != 3 || !fresh.quiet() {
		t.Fatal("another member's copy was answered or counted")
	}
	p.echo(2)
	if reply := p.want("the Echo-Reply", lcp, echoRep); reply.id != 2 {
		t.Fatalf("the Echo-Reply's Identifier is %d", reply.id)
	}

	st.mu.Lock()
	st.injectErr = errors.New("the stream is down")
	st.mu.Unlock()
	p.echo(3)
	st.mu.Lock()
	st.injectErr = nil
	st.mu.Unlock()
	if st.counter("inject-failures") != 1 || !p.quiet() {
		t.Fatalf("inject-failures %d", st.counter("inject-failures"))
	}

	// A session of a group the frame's circuit is not in.
	stray := &pppPeer{t: t, st: st, lac: a, key: lnsKey("tg-1", a.tunnel, 9)}
	stray.entity = pipeline.SessionID(stray.key)
	st.provider(func() {
		st.lnsFe.established(lnsCall{connectedCall: connectedCall{key: stray.key, localSessionID: 9}, entity: stray.entity, tunnel: a.tunnel,
			circuit: "tg-1", resilienceGroup: "srg-3", l2tpProfile: "lns", hostName: "osvbng-lac"})
	})
	stray.want("the stray session's Configure-Request", lcp, confReq)
	stray.punt("up1", "ac-1", request)
	if st.dropped("refused: placement") != 1 || !stray.quiet() {
		t.Fatalf("refused at the place stage: %d", st.dropped("refused: placement"))
	}

	// A record that went between the lookup and the key's lock.
	st.pipe.HandlePunt("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION,
		Circuit: &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100}}}})
	if st.lnsFe.rebuild(st.fe.fctx, "tg-1/nobody.1", "sess-nobody") != nil {
		t.Fatal("a session was rebuilt from no record")
	}

	st.mini.Close()
	p.echo(5)
	if st.dropped("refused: lock") != 1 || !p.quiet() {
		t.Fatalf("refused for the lock: %d", st.dropped("refused: lock"))
	}
}

// Design step 6 ("IPCP and IPv6CP as for PPPoE") and ADR 0087 points
// 5, 6 and 23: the Network-Layer phase serves the families it can. The
// IPv6 half is refused, by a counted reason, when a member of the
// group does not advertise IPv6 and the ND offload, when the peer
// offers no Interface-Identifier, when the peer's MRU is below 1280
// (rfc5072 sec 2) and when the Address stage refuses the SLAAC offer,
// and the peer's IPv6CP then draws a Protocol-Reject (rfc1661 5.7).
// IPv4 is refused when the circuit gives IPCP no address of ours. A
// session with one family is served with it, an IPv6-only one ending
// when its IPv6CP closes; one with neither is closed, Lost Service
// after an accepted credential. A session with no SLAAC source is not
// refused: IPv6CP opens, the session commits without a prefix and its
// RA carries none, as a PPPoE session's. An IPv6 datagram the UP punts
// that is no DHCPv6 message is dropped and counted.
func TestTheNetworkPhaseServesTheFamiliesItCan(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	interfaceID := []byte{optInterfaceID, 10, 2, 0, 0, 0, 0, 0, 0, 9}
	rejected := func(p *pppPeer, what string) {
		t.Helper()
		p.send(pppIPV6CP, confReq, 1, interfaceID)
		if rej := p.want(what, lcp, protoRej); binary.BigEndian.Uint16(rej.data) != pppIPV6CP {
			t.Fatalf("%s: the Protocol-Reject names %#x", what, rej.data[:2])
		}
	}

	// A member that cannot serve IPv6: IPv4 alone.
	st.plane.mu.Lock()
	st.plane.caps["up2"] = lnsCapabilities()
	st.plane.mu.Unlock()
	v4 := st.up(a, 0x7001)
	rejected(v4, "IPv6CP on a group whose member lacks the ND offload")
	st.plane.mu.Lock()
	st.plane.caps["up2"] = v6Capabilities()
	st.plane.mu.Unlock()
	if e := st.plane.l2tpSession(v4.entity); e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() != nil || st.counter("protocol-rejects") != 1 {
		t.Fatalf("the IPv4-only session %+v", e)
	}

	// A peer that rejects IPCP (rfc1661 5.7): IPv6 alone. Its IPv6CP
	// closing takes the prefix and leaves the link (rfc1661 3.7; ADR
	// 0040's amendment of 2026-12-06): what ends the session is LCP,
	// which the link closes once IPv6CP has finished with no other NCP
	// open or opening (Link.ncpFinished).
	v6 := st.dial(a, 0x7002)
	v6.lcpUp()
	v6.chap("alice", "pw")
	v6.want("our IPCP Configure-Request", pppIPCP, confReq)
	v6.send(lcp, protoRej, 1, []byte{0x80, 0x21, confReq, 1, 0, 4})
	v6.ipv6cpUp()
	e := st.plane.l2tpSession(v6.entity)
	if e.GetAddressing().GetIpv4Address() != "" || e.GetAddressing().GetSlaacPrefix() == "" || e.GetIpv6Ra() == nil || st.record(v6.key).GetPpp().GetIpcpOpened() ||
		st.counter("ipcp-rejected-by-peer") != 1 || st.counter("ncp-finished") != 1 {
		t.Fatalf("the IPv6-only session %+v", e)
	}
	v6.punt("up1", "tg-1", append([]byte{0x00, 0x57}, make([]byte, 48)...))
	if st.dropped("dhcpv6 unparseable") != 1 || !v6.silent(0x0057) {
		t.Fatal("an IPv6 datagram that is no DHCPv6 message was not counted")
	}
	v6.send(pppIPV6CP, termReq, 3, nil)
	v6.want("the IPv6CP Terminate-Ack", pppIPV6CP, termAck)
	if e, b := st.plane.l2tpSession(v6.entity), st.binding(v6.key); e == nil || e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() != nil || b.AnyBound() ||
		st.lnsFe.held(v6.entity) == nil || st.record(v6.key).GetPpp().GetIpv6CpOpened() {
		t.Fatalf("the link whose only NCP closed: entity %+v, binding %+v", e, b)
	}
	v6.echo(9)
	v6.want("the Echo-Reply of a link with no NCP open", lcp, echoRep)
	for range 12 {
		st.advance(time.Second)
		st.lnsFe.tick(st.now())
	}
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	v6.ended()

	// A peer with no Interface-Identifier is Nak'd one, random with the
	// u bit zero since the session has no MAC to form it from (rfc5072
	// 4.1; ADR 0087 point 5), and refused when it still offers none.
	bare := st.up(a, 0x7003)
	bare.want("our IPv6CP Configure-Request", pppIPV6CP, confReq)
	bare.send(pppIPV6CP, confReq, 1, nil)
	suggested := option(bare.want("the Nak with an identifier", pppIPV6CP, confNak).data, optInterfaceID)
	if len(suggested) != 8 || suggested[0]&0x02 != 0 || string(suggested) == string(make([]byte, 8)) {
		t.Fatalf("the suggested Interface-Identifier %x", suggested)
	}
	bare.send(pppIPV6CP, confReq, 2, nil)
	if st.dropped("refused ipv6: peer has no interface identifier") != 1 || st.record(bare.key) == nil {
		t.Fatalf("a peer with no identifier: %d", st.dropped("refused ipv6: peer has no interface identifier"))
	}

	// No address of ours for IPCP: IPv6 alone where the link serves it.
	st.remove("/access/circuits/circuit[id=tg-1]/config/unnumbered-interface")
	unnumbered := st.dial(a, 0x7004)
	unnumbered.lcpUp()
	unnumbered.chap("alice", "pw")
	unnumbered.ipv6cpUp()
	if !unnumbered.silent(pppIPCP) || st.dropped("ipv4 refused: address") != 1 || st.plane.l2tpSession(unnumbered.entity).GetAddressing().GetSlaacPrefix() == "" {
		t.Fatalf("a session with no IPCP address: %d", st.dropped("ipv4 refused: address"))
	}
	// A narrowing the user plane refuses is logged, and the session
	// stays the core's to end.
	st.refuseApplies(errors.New("the user plane refuses"))
	unnumbered.send(pppIPV6CP, termReq, 3, nil)
	st.refuseApplies(nil)
	if st.record(unnumbered.key) == nil {
		t.Fatal("a refused withdrawal lost the session")
	}

	// Neither family: an MRU IPv6 does not fit in, and no IPCP address.
	narrow := st.dial(a, 0x7005)
	req := narrow.want("our Configure-Request", lcp, confReq)
	narrow.send(lcp, confAck, req.id, req.data)
	narrow.send(lcp, confReq, 1, []byte{optMRU, 4, 0x03, 0xe8, optMagic, 6, 1, 2, 3, 4})
	narrow.want("our Configure-Ack", lcp, confAck)
	narrow.chap("alice", "pw")
	term := narrow.want("the Terminate-Request", lcp, termReq)
	narrow.send(lcp, termAck, term.id, nil)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	narrow.ended()
	if st.dropped("refused ipv6: peer mru below 1280") != 1 || st.dropped("refused: address") != 1 {
		t.Fatalf("mru %d, address %d", st.dropped("refused ipv6: peer mru below 1280"), st.dropped("refused: address"))
	}

	// A SLAAC offer the Address stage refuses: IPv4 alone.
	if err := commit(t, st.ds, lnsExtras); err != nil {
		t.Fatal(err)
	}
	st.faults.set("OfferSLAAC", errors.New("the address stage is away"))
	unoffered := st.up(a, 0x7006)
	st.faults.set("OfferSLAAC", nil)
	rejected(unoffered, "IPv6CP on a session whose SLAAC offer was refused")
	if st.dropped("refused ipv6: slaac") != 1 {
		t.Fatalf("a refused SLAAC offer: %d", st.dropped("refused ipv6: slaac"))
	}

	// No SLAAC prefix source: IPv6CP opens all the same, the session is
	// committed without a prefix and its RA carries none (ADR 0087 point
	// 23).
	st.remove("/subscriber-management/subscriber-profiles/subscriber-profile[name=homes]/config/slaac-pool")
	poolless := st.up(a, 0x7007)
	poolless.ipv6cpUp()
	e = st.plane.l2tpSession(poolless.entity)
	if ra := e.GetIpv6Ra(); st.dropped("slaac: no source") != 0 || st.dropped("refused ipv6: slaac") != 1 || e.GetAddressing().GetSlaacPrefix() != "" ||
		e.GetAddressing().GetIpv6NextHop() != "fe80::200:0:0:9" || ra == nil || len(ra.GetPrefixes()) != 0 || !ra.GetOther() || ra.GetManaged() ||
		!st.record(poolless.key).GetPpp().GetIpv6CpOpened() {
		t.Fatalf("a session with no SLAAC source: no source %d, entity %+v", st.dropped("slaac: no source"), e)
	}
}

// Design step 6 and ADR 0087 point 1 (TR-459 4.5.2.2, 4.5.18 step 11:
// a family is programmed before its Configure-Ack leaves): an install
// that fails sends no Ack and the peer's retransmission tries it
// again, whether the Address stage could not bind or the user plane
// refused the entity, in which case the core holds the session all the
// same and it is counted installed once. An IPv6CP that closes on its
// own narrows the session to IPv4 and takes the next hop and the RA
// with it; when it opens again a prefix is offered and bound again.
// When the link itself closes the NCPs go with it and the session
// keeps its addressing until the routine ends it.
func TestAnInstallThatFailsIsTriedAgainByThePeersRetransmission(t *testing.T) {
	st := newLnsStation(t, lnsWorld())
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001)
	p.lcpUp()
	p.chap("alice", "pw")
	req := p.want("our IPCP Configure-Request", pppIPCP, confReq)
	p.send(pppIPCP, confAck, req.id, req.data)
	p.send(pppIPCP, confReq, 1, []byte{optIPAddress, 6, 0, 0, 0, 0})
	nak := p.want("the Nak with the peer's address", pppIPCP, confNak)

	st.faults.set("Bind", errors.New("the address stage is away"))
	p.send(pppIPCP, confReq, 2, nak.data)
	st.faults.set("Bind", nil)
	if !p.silent(pppIPCP) || st.counter("install-failures") != 1 || st.record(p.key) != nil {
		t.Fatalf("an address that was not bound: install-failures %d", st.counter("install-failures"))
	}
	st.plane.mu.Lock()
	st.plane.refuse = "l2tp_session"
	st.plane.mu.Unlock()
	p.send(pppIPCP, confReq, 3, nak.data)
	st.plane.mu.Lock()
	st.plane.refuse = ""
	st.plane.mu.Unlock()
	if !p.silent(pppIPCP) || st.counter("install-failures") != 2 || st.counter("sessions-installed") != 1 || st.record(p.key) == nil {
		t.Fatalf("an entity the user plane refused: install-failures %d, installed %d", st.counter("install-failures"), st.counter("sessions-installed"))
	}
	p.send(pppIPCP, confReq, 4, nak.data)
	p.want("the IPCP Configure-Ack", pppIPCP, confAck)
	if st.counter("sessions-installed") != 1 || st.plane.l2tpSession(p.entity).GetAddressing().GetIpv4Address() == "" {
		t.Fatalf("installed %d times", st.counter("sessions-installed"))
	}

	interfaceID := []byte{optInterfaceID, 10, 2, 0, 0, 0, 0, 0, 0, 9}
	req = p.want("our IPv6CP Configure-Request", pppIPV6CP, confReq)
	p.send(pppIPV6CP, confAck, req.id, req.data)
	st.faults.set("BindSLAAC", errors.New("the address stage is away"))
	p.send(pppIPV6CP, confReq, 1, interfaceID)
	st.faults.set("BindSLAAC", nil)
	if !p.silent(pppIPV6CP) || st.counter("install-failures") != 3 {
		t.Fatalf("a prefix that was not bound: install-failures %d", st.counter("install-failures"))
	}
	p.send(pppIPV6CP, confReq, 2, interfaceID)
	p.want("the IPv6CP Configure-Ack", pppIPV6CP, confAck)
	first := st.plane.l2tpSession(p.entity).GetAddressing().GetSlaacPrefix()
	if first == "" {
		t.Fatal("no SLAAC prefix on the entity")
	}

	// IPv6CP closes alone (rfc1661 4.4, This-Layer-Down).
	p.send(pppIPV6CP, termReq, 5, nil)
	p.want("the IPv6CP Terminate-Ack", pppIPV6CP, termAck)
	e := st.plane.l2tpSession(p.entity)
	if e.GetAddressing().GetSlaacPrefix() != "" || e.GetAddressing().GetIpv6NextHop() != "" || e.GetIpv6Ra() != nil || e.GetAddressing().GetIpv4Address() == "" ||
		st.record(p.key).GetPpp().GetIpv6CpOpened() {
		t.Fatalf("after IPv6CP closed: %+v", e)
	}
	// Its Restart timer runs it to Stopped, from where the peer's next
	// request opens it again (rfc1661 4.1).
	st.advance(4 * time.Second)
	st.lnsFe.tick(st.now())
	p.send(pppIPV6CP, confReq, 6, interfaceID)
	req = p.want("our IPv6CP Configure-Request again", pppIPV6CP, confReq)
	p.send(pppIPV6CP, confAck, req.id, req.data)
	p.want("the IPv6CP Configure-Ack again", pppIPV6CP, confAck)
	if e := st.plane.l2tpSession(p.entity); e.GetAddressing().GetSlaacPrefix() == "" || e.GetIpv6Ra() == nil {
		t.Fatalf("after IPv6CP opened again: %+v", e)
	}

	// The link closes: one Restart time after the Terminate-Ack the
	// routine ends the session with both families.
	p.send(lcp, termReq, 7, nil)
	p.want("the Terminate-Ack", lcp, termAck)
	st.advance(3 * time.Second)
	st.lnsFe.tick(st.now())
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	p.ended()
}

// rfc1661 4.6 and design step 7: the frontend's timer runs every
// link's Restart timers. A peer that stops answering in Link
// Establishment costs Max-Configure requests and its call is ended
// with the CDN for a lost carrier, the entity deleted by the
// component. One that stops after its admission is closed with
// Terminate-Requests and ended through the routine from the timer,
// which releases its admission. A session whose frame path holds it is
// skipped for a tick. An ending the user plane refuses is logged.
func TestTimersEndALinkWhosePeerStopsAnswering(t *testing.T) {
	w := twoLNS()
	w.profile += `, "restart-timer": 1, "max-configure": 2, "max-terminate": 2`
	st := newLnsStation(t, w)
	a := st.lac(lacA, 0x5001)
	a.open()
	step := func(n int) {
		for range n {
			st.advance(time.Second)
			st.lnsFe.tick(st.now())
		}
	}
	p := st.dial(a, 0x7001)
	p.want("our Configure-Request", lcp, confReq)
	s := st.lnsFe.held(p.entity)
	s.mu.Lock()
	step(1)
	s.mu.Unlock()
	if !p.quiet() {
		t.Fatal("a session its frame path holds was ticked")
	}
	step(1)
	p.want("the Configure-Request again", lcp, confReq)
	step(3)
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	p.ended()

	admitted := st.dial(a, 0x7002)
	admitted.lcpUp()
	admitted.chap("alice", "pw")
	step(8)
	wantResult(t, a.next(msgCDN), resultCallLostCarrier)
	admitted.ended()

	refused := st.dial(a, 0x7003)
	refused.lcpUp()
	refused.chap("alice", "pw")
	step(3)
	st.refuseApplies(errors.New("the user plane refuses"))
	step(5)
	a.next(msgCDN)
	st.refuseApplies(nil)
	if st.lnsFe.held(refused.entity) != nil {
		t.Fatal("the frontend holds a session whose link finished")
	}
}

// ADR 0087 point 1 with the routine's own rule (a withdrawal the user
// plane refuses leaves the session with the core, to be ended again):
// an ending that fails is logged by whoever started it, the peer's
// Terminate-Request or the LAC's CDN or a restore, and the session's
// call is cleared when the routine does run to its end.
func TestAnEndingTheUserPlaneRefusesStaysTheCores(t *testing.T) {
	st := newLnsStation(t, twoLNS())
	a := st.lac(lacA, 0x5001)
	a.open()
	down := errors.New("the user plane refuses")
	p := st.up(a, 0x7001)
	p.send(lcp, termReq, 9, nil)
	p.want("the Terminate-Ack", lcp, termAck)
	// A Terminate-Ack of the peer's inside the pause finishes the
	// layer on the frame path (rfc1661 4.1, RTA in Stopping: tlf).
	st.refuseApplies(down)
	p.send(lcp, termAck, 9, nil)
	st.refuseApplies(nil)
	if st.record(p.key) == nil || st.lnsFe.held(p.entity) != nil || !a.heardNone() {
		t.Fatal("a refused ending was taken for done")
	}
	if err := st.pipe.Terminate(p.key, lostService); err != nil {
		t.Fatal(err)
	}
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	p.ended()

	q := st.up(a, 0x7002)
	st.refuseApplies(down)
	a.send(q.local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, q.remote)...)
	st.eventually("the frontend lets the session go", func() bool { return st.lnsFe.held(q.entity) == nil })
	st.settled()
	st.refuseApplies(nil)
	if st.record(q.key) == nil {
		t.Fatal("a refused ending was taken for done")
	}
	if err := st.pipe.Terminate(q.key, lostCarrier); err != nil {
		t.Fatal(err)
	}
	q.ended()

	// A session whose call a restore withdrew, and whose ending fails.
	st.advance(zlbDelay)
	st.settled()
	late := st.up(a, 0x7003)
	st.refuseApplies(down)
	st.takeover()
	st.provider(func() {})
	st.refuseApplies(nil)
	if st.record(late.key) == nil {
		t.Fatal("a refused ending at the restore was taken for done")
	}
}

// ADR 0075 point 9 and design "The tree" (a session runs under the
// leaves it was admitted with, and a restored one under the profile
// its record names): a call whose l2tp profile the tree no longer
// holds, or whose group it no longer holds, cannot be served and is
// ended with its entity; a session whose profile went while the CP
// was away is not rebuilt.
func TestACallWhoseProfileIsGoneIsRefused(t *testing.T) {
	st := newLnsStation(t, twoLNS())
	a := st.lac(lacA, 0x5001)
	a.open()
	kept := st.up(a, 0x7001)
	st.advance(zlbDelay)
	st.settled()
	if err := commit(t, st.ds, `{"subscriber-management": {"l2tp": {"profiles": {"profile": [{"config": {"name": "other", "tunnel-profile": "tp"}}]}}},
	  "access": {"circuits": {"circuit": [{"config": {"id": "tg-1", "l2tp-profile": "other"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	st.remove("/subscriber-management/l2tp/profiles/profile[name=lns]")
	gone := "refused: l2tp profile is not configured"
	p := st.place(a, 0x7002, nil)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	st.eventually("the refused call's entity is deleted", func() bool { return st.plane.l2tpSession(p.entity) == nil })
	st.provider(func() {
		st.lnsFe.established(lnsCall{connectedCall: connectedCall{key: "tg-1/nobody.1"}, l2tpProfile: "other", resilienceGroup: "srg-9"})
	})
	if st.dropped(gone) != 1 || st.dropped("refused: resilience group is not configured") != 1 || st.lnsFe.held(p.entity) != nil {
		t.Fatalf("profile gone %d, group gone %d", st.dropped(gone), st.dropped("refused: resilience group is not configured"))
	}

	st.takeover()
	a.next(msgHello)
	a.ack()
	kept.echo(1)
	if st.dropped(gone) != 1 || st.dropped("dropped: frame for an unknown session") != 1 || !kept.quiet() || st.lnsFe.held(kept.entity) != nil {
		t.Fatalf("a session with no profile was rebuilt: %d", st.dropped(gone))
	}
}

// The link's RA carries the profile's router-lifetime when it is set,
// and three times the interval otherwise (rfc4861 6.2.1, as the pppoe
// frontend's).
func TestTheLinksRaTakesTheProfilesRouterLifetime(t *testing.T) {
	lifetime := uint16(900)
	leaves := ipv6Leaves{HopLimit: 64}
	leaves.RaInterval = 200
	if ra := linkRA(&leaves, false, nil, "2001:db8:3::/64"); ra.GetRouterLifetimeSeconds() != 600 {
		t.Fatalf("router lifetime %d", ra.GetRouterLifetimeSeconds())
	}
	leaves.RouterLifetime = &lifetime
	if ra := linkRA(&leaves, false, nil, "2001:db8:3::/64"); ra.GetRouterLifetimeSeconds() != 900 || ra.GetMaxIntervalSeconds() != 200 {
		t.Fatalf("router lifetime %d", ra.GetRouterLifetimeSeconds())
	}
}
