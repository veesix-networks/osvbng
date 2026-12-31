// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// clientFrame builds a client-side DHCP frame as it would be punted:
// QinQ tags intact, straight off the wire.
type clientFrame struct {
	msgType   uint8
	mac       net.HardwareAddr
	srcMAC    net.HardwareAddr
	ciaddr    net.IP
	giaddr    net.IP
	requested net.IP
	serverID  net.IP
	broadcast bool
	lease     uint32
	params    []byte
	clientID  []byte
	hostname  string
	relay     []byte
	maxSize   uint16
	// hops and giaddr as a relay closer to the client left them
	// (rfc1542 4.1.1); short leaves the message under the BOOTP
	// minimum of 300 octets (rfc1542 2.1), as rfc2131 clients send it.
	hops  uint8
	short bool
	// xid when the exchange needs one other than the default.
	xid uint32
	// vendor is octets of vendor-specific information (option 43),
	// 255 an option, for a request longer than a session keeps.
	vendor int
}

func (c clientFrame) build(t *testing.T) []byte {
	t.Helper()
	dhcp := make([]byte, 236, 320)
	dhcp[0] = 1 // BOOTREQUEST
	dhcp[1] = 1
	dhcp[2] = 6
	dhcp[3] = c.hops
	dhcp[4], dhcp[5], dhcp[6], dhcp[7] = 0xde, 0xad, 0xbe, 0xef
	if c.xid != 0 {
		binary.BigEndian.PutUint32(dhcp[4:8], c.xid)
	}
	if c.broadcast {
		binary.BigEndian.PutUint16(dhcp[10:12], 0x8000)
	}
	if c.ciaddr != nil {
		copy(dhcp[12:16], c.ciaddr.To4())
	}
	if c.giaddr != nil {
		copy(dhcp[24:28], c.giaddr.To4())
	}
	copy(dhcp[28:34], c.mac)
	dhcp = append(dhcp, dhcpv4.MagicCookie...)
	dhcp = append(dhcp, dhcpv4.OptMessageType, 1, c.msgType)
	if c.requested != nil {
		dhcp = append(dhcp, dhcpv4.OptRequestedIP, 4)
		dhcp = append(dhcp, c.requested.To4()...)
	}
	if c.serverID != nil {
		dhcp = append(dhcp, dhcpv4.OptServerID, 4)
		dhcp = append(dhcp, c.serverID.To4()...)
	}
	if c.lease != 0 {
		dhcp = append(dhcp, dhcpv4.OptLeaseTime, 4)
		dhcp = append(dhcp, dhcpv4.U32(c.lease)...)
	}
	if len(c.params) > 0 {
		dhcp = append(dhcp, dhcpv4.OptParamRequest, byte(len(c.params)))
		dhcp = append(dhcp, c.params...)
	}
	if len(c.clientID) > 0 {
		dhcp = append(dhcp, dhcpv4.OptClientID, byte(len(c.clientID)))
		dhcp = append(dhcp, c.clientID...)
	}
	if c.hostname != "" {
		dhcp = append(dhcp, dhcpv4.OptHostname, byte(len(c.hostname)))
		dhcp = append(dhcp, c.hostname...)
	}
	if len(c.relay) > 0 {
		dhcp = append(dhcp, dhcpv4.OptRelayAgent, byte(len(c.relay)))
		dhcp = append(dhcp, c.relay...)
	}
	if c.maxSize != 0 {
		dhcp = append(dhcp, dhcpv4.OptMaxMessageSize, 2, byte(c.maxSize>>8), byte(c.maxSize))
	}
	for left := c.vendor; left > 0; left -= 255 {
		n := min(left, 255)
		dhcp = append(dhcp, 43, byte(n))
		dhcp = append(dhcp, make([]byte, n)...)
	}
	dhcp = append(dhcp, dhcpv4.OptEnd)
	// Clients pad to the BOOTP minimum (rfc951, rfc1542 2.1); a relay
	// discards what is shorter (DH4-36).
	for !c.short && len(dhcp) < 300 {
		dhcp = append(dhcp, 0)
	}

	udp := make([]byte, 8, 8+len(dhcp))
	udp[1] = dhcpv4.ClientPort
	udp[3] = dhcpv4.ServerPort
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(dhcp)))
	udp = append(udp, dhcp...)

	ip := make([]byte, 20, 20+len(udp))
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(20+len(udp)))
	ip[8] = 64
	ip[9] = 17
	copy(ip[16:20], net.IPv4bcast.To4())
	ip = append(ip, udp...)

	frame := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	src := c.srcMAC
	if src == nil {
		src = c.mac
	}
	frame = append(frame, src...)
	frame = append(frame, 0x81, 0x00, 0x00, 100, 0x81, 0x00, 0x00, 7)
	frame = append(frame, 0x08, 0x00)
	frame = append(frame, ip...)
	return frame
}

// reply is an injected payload taken apart: L2-ignorant payloads start
// at IP, then UDP, BOOTP, cookie, options.
type reply struct {
	typ            uint8
	dst            net.IP
	dstPort        uint16
	yiaddr, ciaddr net.IP
	codes          []byte
	opts           map[byte][]byte
	mac            string
}

func decodeReply(t *testing.T, f *cpriv1.CpFrame) reply {
	t.Helper()
	p := f.GetPayload()
	if p[0]>>4 != 4 {
		t.Fatalf("payload does not start at IPv4: %x", p[0])
	}
	r := reply{dst: net.IP(p[16:20]), dstPort: binary.BigEndian.Uint16(p[22:24]),
		yiaddr: net.IP(p[28+16 : 28+20]), ciaddr: net.IP(p[28+12 : 28+16]), opts: map[byte][]byte{}, mac: f.GetClientMac()}
	o := p[28+240:]
	for len(o) >= 1 && o[0] != dhcpv4.OptEnd {
		code, n := o[0], int(o[1])
		r.codes = append(r.codes, code)
		r.opts[code] = o[2 : 2+n]
		o = o[2+n:]
	}
	r.typ = r.opts[dhcpv4.OptMessageType][0]
	return r
}

type fakeInjector struct {
	frames []*cpriv1.CpFrame
	// ups is the UP each frame was injected through, beside frames.
	ups []string
	// err makes every inject fail: the CPRi away.
	err error
}

func (f *fakeInjector) Inject(up string, frame *cpriv1.CpFrame) error {
	if f.err != nil {
		return f.err
	}
	f.frames = append(f.frames, frame)
	f.ups = append(f.ups, up)
	return nil
}

func (f *fakeInjector) last(t *testing.T) reply {
	t.Helper()
	if len(f.frames) == 0 {
		t.Fatal("no reply injected")
	}
	return decodeReply(t, f.frames[len(f.frames)-1])
}

func (f *fakeInjector) lastType(t *testing.T) uint8 { return f.last(t).typ }

type fakeStore struct {
	entities  []*upv1.Entity
	deletions []*upv1.Deletion
	// noIpoe: the member's Hello did not advertise IPoE; noServerCpri:
	// it did not advertise the server CPRi (ADR 0039 point 2); noIpv6:
	// it did not advertise IPv6 forwarding and the ND offload (ADR 0040
	// point 11).
	noIpoe       bool
	noServerCpri bool
	noIpv6       bool
	// noSlaac: it did not advertise a prefix of its own to an IPoE
	// subscriber (ADR 0104, Capabilities.ipoe_slaac).
	noSlaac bool
	// noRs: it did not advertise the Router Solicitation trigger (ADR
	// 0105, Capabilities.ipoe_rs_trigger).
	noRs bool
	// bfd: the members that advertised subscriber BFD (ADR 0109,
	// Capabilities.ipoe_bfd); none unless a test names them.
	bfd map[string]bool
	// away: the member is not associated, so it advertised nothing
	// (ADR 0036 point 6 as amended 2026-11-10).
	away map[string]bool
	// applyErr makes every Apply fail: the server's journal refusing.
	applyErr error
	// status is the latest StatusReport by member, none when nil: a
	// member that reports a logical port down cannot serve its group
	// (the Place stage, ADR 0065 point 3).
	status map[string]*upv1.StatusReport
}

func (f *fakeStore) Apply(entities []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error) {
	if f.applyErr != nil {
		return 0, f.applyErr
	}
	f.entities = append(f.entities, entities...)
	f.deletions = append(f.deletions, deletions...)
	return 1, nil
}

// Associated: every member but the ones a test put away.
func (f *fakeStore) Associated(up string) bool { return !f.away[up] }

func (f *fakeStore) UpStatus(up string) *upv1.StatusReport { return f.status[up] }

func (f *fakeStore) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }

func (f *fakeStore) SrgOrders() uint64 { return 0 }

func (f *fakeStore) Capabilities(up string) (*upv1.Capabilities, bool) {
	if f.away[up] {
		return nil, false
	}
	if f.noIpoe {
		return &upv1.Capabilities{}, true
	}
	return &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE}, ServerCpri: !f.noServerCpri, Ipv6: !f.noIpv6, NdOffload: !f.noIpv6,
		NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}, IpoeSlaac: !f.noSlaac, IpoeRsTrigger: !f.noSlaac && !f.noRs, IpoeBfd: f.bfd[up]}, true
}

func (f *fakeStore) QueryStats(string, []string) error { return nil }

func (f *fakeStore) HasEntity(_, id string) bool {
	has := false
	for _, e := range f.entities {
		if e.GetIpoeSession().GetId() == id {
			has = true
		}
	}
	for _, d := range f.deletions {
		if d.GetEntityId() == id {
			has = false
		}
	}
	return has
}

var (
	serverIP = net.ParseIP("10.1.1.1").To4()
	otherSrv = net.ParseIP("10.9.9.9")
	subMAC   = net.HardwareAddr{2, 0, 0, 0, 0, 7}
	t0       = time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
)

// The lab's shape: one UP, a loopback lending 10.1.1.1/24 to the
// circuit, a pool in it with a DNS server, a subscriber profile naming
// the pool, a CONNECTED_SUBNET profile with a 300 s lease, and the
// circuit bound to both (design/subscriber-management.md).
const labDocument = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "access9"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access9"}}]}}
  ]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
    {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
    {"config": {"id": "ci-lo1", "type": "LOOPBACK", "ipv4-address": ["10.255.0.1/32"]}},
    {"config": {"id": "ci-lo2", "type": "LOOPBACK"}}
  ]}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.12", "dns-server": ["9.9.9.9", "1.1.1.1"]}},
      {"config": {"name": "ptp", "prefix": "100.64.0.0/24"}}
    ]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "local-mac", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}},
        {"config": {"name": "line", "authentication-provider": "LOCAL", "username-format": "$circuit-id$"}}
      ]},
      "users": {"user": [
        {"config": {"username": "02:00:00:00:00:09", "ipv4-address": "10.1.1.50", "ipv4-netmask": "255.255.255.128", "dns-server": ["8.8.8.8"]}},
        {"config": {"username": "line-7"}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "ptp", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["ptp"]}},
      {"config": {"name": "poolless", "aaa-policy": "mac", "service-profile": "basic"}},
      {"config": {"name": "locals", "aaa-policy": "local-mac", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "lines", "aaa-policy": "line", "service-profile": "basic", "ipv4-pool": ["homes"]}}
    ]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dhcp-std", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300, "domain-name": "lab.example", "lease-grace": 30}}},
      {"config": {"name": "dhcp-ptp", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "UNNUMBERED_PTP", "lease-time": 600, "renewal-time": 100, "rebinding-time": 500}}},
      {"config": {"name": "dhcp-v6", "mode": "SERVER"}, "ipv6": {"config": {"enabled": true, "server-duid": "lab-bng"}}}
    ]}}
  },
  "access": {"circuits": {"circuit": [
    {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}, {"config": {"position": 2, "vid": 7}}]}}},
    {"config": {"id": "ac-ptp", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo1", "subscriber-profile": "ptp", "ipoe-profile": "dhcp-ptp"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}},
    {"config": {"id": "ac-noprofile", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 201}}]}}},
    {"config": {"id": "ac-nosub", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 202}}]}}},
    {"config": {"id": "ac-nopool", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "poolless", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 203}}]}}},
    {"config": {"id": "ac-nolo", "punt-protocol": ["DHCPV4"], "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 204}}]}}},
    {"config": {"id": "ac-wronglo", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo1", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 205}}]}}},
    {"config": {"id": "ac-noaddr", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo2", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 208}}]}}},
    {"config": {"id": "ac-v6only", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-v6"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 209}}]}}},
    {"config": {"id": "ac-local", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "locals", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 206}}]}}},
    {"config": {"id": "ac-line", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "lines", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 207}}]}}},
    {"config": {"id": "ac-g", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
     "handover": {"config": {"parent-type": "PORT", "port": "access9"}, "tags": {"tag": [{"config": {"position": 1, "vid": 209}}]}}}
  ]},
  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-g", "virtual-mac": "02:00:5e:00:01:09", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1"},
    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access9"]}}, {"config": {"user-plane": "up2", "logical-port": ["access9"]}}]}},
    {"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}}
}`

type lab struct {
	p        *pipeline.Pipeline
	inj      *fakeInjector
	store    *fakeStore
	alloc    *ipam.Allocator
	locker   *lock.Redis
	redis    string
	redisSrv *miniredis.Miniredis
	j        *journal.Journal
	fe       *Frontend
	ds       *config.Datastore
	comp     *config.Component
	provided bool
	now      time.Time
}

func rig(t *testing.T) *lab { return rigDoc(t, labDocument) }

// rigDoc is rig over another document (the relay lab of relay_test.go).
func rigDoc(t *testing.T, document string) *lab {
	t.Helper()
	comp := startComponent(t)
	ds := comp.Datastore()
	if err := commit(t, ds, document); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	srv := miniredis.RunT(t)
	l := rigOver(t, ds, j, srv.Addr(), &fakeStore{})
	l.redisSrv = srv
	l.comp = comp
	return l
}

// state is the tree under root as the assembly renders it, the
// frontend's own provider registered on first use.
func (l *lab) state(t *testing.T, root config.Path) (*config.Tree, error) {
	t.Helper()
	if !l.provided {
		if err := l.comp.AddProviders(l.fe.StateProvider()); err != nil {
			t.Fatal(err)
		}
		l.provided = true
	}
	// The re-exports (the profiles' entries) come from the applied
	// generation, which the drivers reach on their own goroutines. The
	// lab never converges (the access driver re-places everything on
	// its placer that stores nothing), so the wait is on the applied
	// generation alone.
	_, gen := l.comp.Datastore().Running()
	applied := func() bool {
		for _, st := range l.comp.Statuses() {
			if st.Generation != gen {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(3 * time.Second); !applied(); {
		if time.Now().After(deadline) {
			t.Fatalf("the drivers did not apply generation %d", gen)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return l.comp.State(context.Background(), nil, []config.Path{root})
}

// leafOf is a leaf's lexical in the tree, "<absent>" for none.
func leafOf(tree *config.Tree, p string) string {
	n, err := tree.Get(config.MustParsePath(p))
	if err != nil {
		return "<absent>"
	}
	return n.Lexical()
}

// rigOver is one CP life over a datastore, a journal, a Redis and the
// desired state the server holds: the real allocator, aaa service and
// lock client, the frontend on the pipeline, both restores run as
// main runs them.
func rigOver(t *testing.T, ds *config.Datastore, j *journal.Journal, redisAddr string, store *fakeStore) *lab {
	t.Helper()
	l := &lab{inj: &fakeInjector{}, store: store, ds: ds, j: j, redis: redisAddr, now: t0, alloc: ipam.New(slog.Default(), ds, j)}
	if _, err := l.alloc.Restore(); err != nil {
		t.Fatal(err)
	}
	l.locker = lock.New(redisAddr, "shard-test")
	l.locker.Acquire = 100 * time.Millisecond
	t.Cleanup(func() { l.locker.Close() })
	l.fe = New(slog.Default(), ds, redisAddr, "shard-test")
	t.Cleanup(func() { l.fe.Close() })
	l.fe.now = func() time.Time { return l.now }
	l.fe.engine.Fuzz = func(n int64) int64 { return n / 2 } // no fuzz: the midpoint
	l.p = pipeline.New(slog.Default(), l.store, l.inj, ds, j, l.locker, aaa.New(slog.Default(), ds), l.alloc, l.fe)
	if _, _, err := l.p.Restore(); err != nil {
		t.Fatal(err)
	}
	return l
}

// restore plants a bound lease with no instants in the journal, as a
// record written by a build before the instants existed would replay,
// and replays it.
// leaseRecords is the live lease kind as the journal replays it.
func (l *lab) leaseRecords(t *testing.T) map[string]*journalv1.Lease {
	t.Helper()
	out := map[string]*journalv1.Lease{}
	if err := l.j.Replay(journalv1.Kind_KIND_LEASE, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(out, rec.GetKey())
		} else {
			out[rec.GetKey()] = rec.GetLease()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func (l *lab) restore(t *testing.T, key string, ip net.IP) {
	t.Helper()
	rec := &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: key, Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{
		Address: ip.String(), Pool: "homes", Circuit: "ac-1", Status: journalv1.LeaseStatus_LEASE_STATUS_BOUND}}}
	if _, err := l.j.Append(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := l.alloc.Restore(); err != nil {
		t.Fatal(err)
	}
}

func (l *lab) punt(t *testing.T, acID string, c clientFrame) {
	t.Helper()
	l.puntFrom(t, "up", acID, c)
}

// ADR 0065 point 3 (LB-7, LB-18, LB-25; TR-459 4.4.8, 4.5.47.1): on a
// port in two groups a DISCOVER is placed once, the OFFER leaves from
// the chosen group's active member naming the group whichever member's
// copy arrived, the REQUEST's copy from another member is dropped, the
// session carries its group, and the next subscriber goes to the group
// whose active member holds fewer sessions.
func TestDhcpv4OnAPortInTwoGroupsFollowsThePlacedGroup(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-h", "virtual-mac": "02:00:5e:00:01:0a", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access9"]}}, {"config": {"user-plane": "up2", "logical-port": ["access9"]}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	last := func() (string, string, uint8) {
		n := len(l.inj.frames) - 1
		return l.inj.ups[n], l.inj.frames[n].GetSrgId(), l.inj.lastType(t)
	}
	// No session anywhere: the tie goes to srg-g, whose active is up1.
	// up2's copy of the broadcast arrives first and is the other
	// member's: dropped, with the placement pending for up1's copy.
	l.puntFrom(t, "up2", "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.inj.frames) != 0 {
		t.Fatalf("the other member's discover was answered")
	}
	l.puntFrom(t, "up1", "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if up, group, typ := last(); up != "up1" || group != "srg-g" || typ != dhcpv4.TypeOffer {
		t.Fatalf("offer through %s naming %q, type %d", up, group, typ)
	}
	offered := l.inj.last(t).yiaddr
	// The attempt is on record: up2's copy of the REQUEST is dropped,
	// up1's is acknowledged from the same group.
	sent := len(l.inj.frames)
	request := clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: offered, serverID: serverIP}
	l.puntFrom(t, "up2", "ac-g", request)
	if len(l.inj.frames) != sent {
		t.Fatalf("the other member's request was answered")
	}
	l.puntFrom(t, "up1", "ac-g", request)
	if up, group, typ := last(); up != "up1" || group != "srg-g" || typ != dhcpv4.TypeAck {
		t.Fatalf("ack through %s naming %q, type %d", up, group, typ)
	}
	if e := l.store.entities[len(l.store.entities)-1].GetIpoeSession(); e.GetSrgId() != "srg-g" {
		t.Fatalf("the session's group %q", e.GetSrgId())
	}
	// The second subscriber: up1 is active for one session, up2 for
	// none, so srg-h and its active member.
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	sent = len(l.inj.frames)
	l.puntFrom(t, "up1", "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	if len(l.inj.frames) != sent {
		t.Fatalf("up1's copy of a discover placed in srg-h was answered")
	}
	l.puntFrom(t, "up2", "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	if up, group, typ := last(); up != "up2" || group != "srg-h" || typ != dhcpv4.TypeOffer {
		t.Fatalf("second offer through %s naming %q, type %d", up, group, typ)
	}
	// A renewal of the first session that up2 punted (a broadcast
	// REBINDING) is the other group's member's copy.
	sent = len(l.inj.frames)
	l.puntFrom(t, "up2", "ac-g", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: offered})
	if len(l.inj.frames) != sent {
		t.Fatalf("a rebinding request from the other member was answered")
	}
}

func (l *lab) puntFrom(t *testing.T, up, acID string, c clientFrame) {
	t.Helper()
	l.p.HandlePunt(up, &cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{
			AcId: acID,
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port: "access0", OuterVlan: 100, InnerVlan: 7,
			}},
		},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  c.build(t),
	})
}

func u32(b []byte) uint32 { return binary.BigEndian.Uint32(b) }

const key7 = "ac-1/02:00:00:00:00:07"

// The lab exchange end to end through the configured modules: the
// OFFER reserves, the SELECTING REQUEST binds and installs the
// session, and the reply carries the profile's lease, T1 and T2 at
// the rfc2131 4.4.5 fractions, the pool's mask and DNS servers, the
// gateway as router and server identifier (DH4-2 to DH4-6, DH4-12,
// DH4-16).
// ADR 0036 point 6: a member whose Hello did not advertise IPoE
// refuses the DISCOVER by name before any address is offered, as the
// pppoe frontend refuses the PADI without the echo offload.
func TestDiscoverRefusedWhenAMemberDoesNotAdvertiseIpoe(t *testing.T) {
	l := rig(t)
	l.store.noIpoe = true
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6}})
	if len(l.inj.frames) != 0 || l.fe.counted()["refused: ipoe not advertised"] != 1 {
		t.Fatalf("frames %d, counters %v", len(l.inj.frames), l.fe.counted())
	}
	l.store.noIpoe = false
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6}})
	if l.inj.lastType(t) != dhcpv4.TypeOffer {
		t.Fatal("no offer once the member advertises ipoe")
	}
}

// ADR 0036 point 6 as amended 2026-11-10 (SGA-1 to SGA-3): a member of
// the circuit's group that is not associated does not refuse the
// DISCOVER; the admission proceeds on the members that are there,
// logged and counted, and the session is placed as any other (the
// absent member gets it from its full sync at its return). A member
// that is there without IPoE still refuses by name (SGA-5).
func TestDiscoverAdmittedWithAMemberNotAssociated(t *testing.T) {
	l := rig(t)
	l.store.away = map[string]bool{"up2": true}
	l.punt(t, "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6}})
	if l.inj.lastType(t) != dhcpv4.TypeOffer {
		t.Fatalf("no offer with a member away: %v", l.fe.counted())
	}
	c := l.fe.counted()
	if c["admitted: member absent"] != 1 || c["refused: ipoe not advertised"] != 0 {
		t.Fatalf("counters %v", c)
	}
	l.store.away = nil
	l.store.noIpoe = true
	l.punt(t, "ac-g", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}, params: []byte{1, 3, 6}})
	if l.fe.counted()["refused: ipoe not advertised"] != 1 {
		t.Fatalf("a present member without ipoe admitted: %v", l.fe.counted())
	}
}

func TestFullExchangeSelecting(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6, 15, 28}})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeOffer || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 10)) || len(l.store.entities) != 0 {
		t.Fatalf("offer %+v, sessions %d", r, len(l.store.entities))
	}
	if u32(r.opts[dhcpv4.OptLeaseTime]) != 300 || u32(r.opts[dhcpv4.OptRenewalT1]) != 150 || u32(r.opts[dhcpv4.OptRebindingT2]) != 262 {
		t.Fatalf("lease timers %v %v %v", r.opts[51], r.opts[58], r.opts[59])
	}
	if !bytes.Equal(r.opts[dhcpv4.OptSubnetMask], []byte{255, 255, 255, 0}) || !bytes.Equal(r.opts[dhcpv4.OptRouter], serverIP) ||
		!bytes.Equal(r.opts[dhcpv4.OptServerID], serverIP) || !bytes.Equal(r.opts[dhcpv4.OptDNS], []byte{9, 9, 9, 9, 1, 1, 1, 1}) ||
		string(r.opts[dhcpv4.OptDomainName]) != "lab.example" || !bytes.Equal(r.opts[dhcpv4.OptBroadcast], []byte{10, 1, 1, 255}) {
		t.Fatalf("parameters %+v", r.opts)
	}
	if !bytes.Equal(r.codes, []byte{53, 54, 51, 58, 59, 1, 3, 6, 15, 28}) {
		t.Fatalf("option order %v", r.codes)
	}
	b, _ := l.alloc.Lookup(key7)
	// The offer is held for the profile's default offer-timeout, 60 s
	// (DH4-3).
	if b.Bound || !b.ReleaseAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("offer binding %+v", b)
	}

	l.now = t0.Add(time.Second)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	r = l.inj.last(t)
	if r.typ != dhcpv4.TypeAck || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 10)) || !r.dst.Equal(net.IPv4(10, 1, 1, 10)) || r.mac != subMAC.String() {
		t.Fatalf("ack %+v", r)
	}
	if len(l.store.entities) != 1 {
		t.Fatalf("sessions = %d", len(l.store.entities))
	}
	sess := l.store.entities[0].GetIpoeSession()
	if sess.GetAddressing().GetIpv4Address() != "10.1.1.10" || sess.GetId() != "sess-ac-1-020000000007" || sess.GetAcId() != "ac-1" {
		t.Fatalf("session = %+v", sess)
	}
	b, _ = l.alloc.Lookup(key7)
	if !b.Bound || !b.ExpiresAt.Equal(l.now.Add(300*time.Second)) || !b.ReleaseAt.Equal(l.now.Add(330*time.Second)) ||
		!b.RenewalAt.Equal(l.now.Add(150*time.Second)) || !b.RebindingAt.Equal(l.now.Add(262*time.Second)) {
		t.Fatalf("bound binding %+v", b)
	}
	if c := l.fe.counted(); c["dhcpv4-offers"] != 1 || c["dhcpv4-acks"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// rfc2131 4.3.1 (DH4-4): a bound client that discovers again and asks
// for no lease is offered its remaining time on its own address; one
// that asks for a lease gets the profile's.
func TestDiscoverFromABoundClientOffersTheRemainingLease(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	l.now = t0.Add(100 * time.Second)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeOffer || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 10)) || u32(r.opts[dhcpv4.OptLeaseTime]) != 200 || u32(r.opts[dhcpv4.OptRenewalT1]) != 100 {
		t.Fatalf("re-discover %+v", r)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, lease: 7200})
	if u32(l.inj.last(t).opts[dhcpv4.OptLeaseTime]) != 300 {
		t.Fatal("requested lease not answered with the profile's")
	}
	// A restored binding has no expiry: the profile's lease again.
	l.restore(t, "ac-1/02:00:00:00:00:08", net.ParseIP("10.1.1.11"))
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}})
	if r := l.inj.last(t); !r.yiaddr.Equal(net.IPv4(10, 1, 1, 11)) || u32(r.opts[dhcpv4.OptLeaseTime]) != 300 {
		t.Fatalf("restored client %+v", r)
	}
}

// rfc2131 4.3.2 SELECTING (DH4-7): another server's REQUEST releases
// our offer at once and silently; ours for an address we never offered
// is a NAK, ours for the offered address an ACK.
func TestSelectingAnotherServerReleasesTheOffer(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	replies := len(l.inj.frames)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: otherSrv})
	if len(l.inj.frames) != replies || len(l.store.entities) != 0 {
		t.Fatal("answered or installed a request meant for another server")
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("reservation not freed after client went elsewhere")
	}
	// Nothing was installed, so nothing is withdrawn: the attempt's
	// record goes and the reservation with it.
	if len(l.store.deletions) != 0 {
		t.Fatalf("deletions %d", len(l.store.deletions))
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("selecting us with no offer was not naked")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("selecting us without the requested address was not naked")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.12"), serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("selecting us for another address was not naked")
	}
}

// rfc2131 4.3.2 INIT-REBOOT (DH4-8): wrong network is a NAK whoever
// asks; on the right network a client with no record gets silence, a
// wrong address a NAK, the right one an ACK.
func TestInitRebootPaths(t *testing.T) {
	l := rig(t)
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	replies := len(l.inj.frames)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: other, requested: net.ParseIP("10.1.1.50")})
	if len(l.inj.frames) != replies {
		t.Fatal("answered an init-reboot for an unknown client")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: other, requested: net.ParseIP("192.168.5.5")})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeNak || !r.dst.Equal(net.IPv4bcast) {
		t.Fatalf("wrong network: %+v", r)
	}
	l.restore(t, key7, net.ParseIP("10.1.1.11"))
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.99")})
	if l.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("init-reboot with wrong address was not naked")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.11")})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeAck || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 11)) || len(l.store.entities) != 1 {
		t.Fatalf("init-reboot with matching lease: %+v", r)
	}
}

// rfc2131 4.3.2, 4.4.5 (DH4-9, DH4-16): RENEWING unicast and REBINDING
// broadcast are verified by ciaddr, extended to a full lease with
// fresh T1 and T2, and a client we do not hold is NAKed.
func TestRenewAndRebind(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	l.now = t0.Add(150 * time.Second)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeAck || !r.dst.Equal(net.IPv4(10, 1, 1, 10)) || !r.ciaddr.Equal(net.IPv4(10, 1, 1, 10)) || u32(r.opts[dhcpv4.OptLeaseTime]) != 300 {
		t.Fatalf("renew %+v", r)
	}
	b, _ := l.alloc.Lookup(key7)
	if !b.ExpiresAt.Equal(l.now.Add(300 * time.Second)) {
		t.Fatalf("renewal did not extend: %+v", b)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10"), broadcast: true})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeAck || !r.dst.Equal(net.IPv4(10, 1, 1, 10)) {
		t.Fatalf("rebind: %+v (ciaddr wins the destination, 4.1)", r)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.99")})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeNak || r.opts[dhcpv4.OptLeaseTime] != nil || !bytes.Equal(r.codes, []byte{53, 54, 56}) {
		t.Fatalf("bad renew = %+v, want a bare nak (DH4-5)", r)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: net.HardwareAddr{2, 0, 0, 0, 0, 9}, ciaddr: net.ParseIP("10.1.1.12")})
	if l.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("renew from an unknown client was not naked")
	}
}

// rfc2131 4.3.4 (DH4-14): a RELEASE from the lease holder ends the
// session; one naming another address or another server is ignored,
// as is one from a client with no binding.
func TestReleaseTerminatesSession(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.11")})
	l.restore(t, key7, net.ParseIP("10.1.1.11"))
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.12")})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.11"), serverID: otherSrv})
	if len(l.store.deletions) != 0 {
		t.Fatalf("a release that was not the client's ended the session: %+v", l.store.deletions)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.11"), serverID: serverIP})
	// A lease with no session on record (restored without its context)
	// frees its arm and withdraws nothing: no entity was ever applied.
	if len(l.store.deletions) != 0 {
		t.Fatalf("deletions = %+v", l.store.deletions)
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("lease survived the release")
	}
	// An installed session ends through the one routine when its last
	// arm is released: the entity is withdrawn.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	offered := l.inj.last(t).yiaddr
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: offered, serverID: serverIP})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: offered, serverID: serverIP})
	if len(l.store.deletions) != 1 || l.store.deletions[0].GetEntityType() != "ipoe_session" {
		t.Fatalf("deletions = %+v", l.store.deletions)
	}
	if c := l.fe.counted(); c["dhcpv4-releases"] != 2 || c["dropped"] != 3 {
		t.Fatalf("counters %v", c)
	}
}

// rfc2131 4.3.3 (DH4-13): a DECLINE withholds the address from every
// client and ends the attempt, loudly; one without the address is
// dropped.
func TestDeclineWithholdsTheAddress(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC})
	if _, held := l.alloc.Lookup(key7); !held {
		t.Fatal("a decline without an address dropped the binding")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.10")})
	if _, held := l.alloc.Lookup(key7); held || len(l.store.deletions) != 0 {
		t.Fatal("decline did not end the attempt")
	}
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	if l.inj.last(t).yiaddr.Equal(net.IPv4(10, 1, 1, 10)) {
		t.Fatal("withheld address reissued")
	}
	if c := l.fe.counted(); c["dhcpv4-declines"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// rfc2131 4.3.3, 4.4.1 Table 5 (DH4-13, #1048): a DECLINE is acted on
// only when it names the address the client was given and no other
// server. One that names another address, a client with none, or
// another server's identifier withholds nothing and ends nothing, so a
// client cannot take a pool's free addresses out of use.
func TestADeclineOfAnAddressThatIsNotTheClientsWithholdsNothing(t *testing.T) {
	l := rig(t)
	stranger := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	// A client with no offer declines the first two addresses.
	for _, ip := range []string{"10.1.1.10", "10.1.1.11"} {
		l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: stranger, requested: net.ParseIP(ip), serverID: serverIP})
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if got := l.inj.last(t).yiaddr; !got.Equal(net.IPv4(10, 1, 1, 10)) {
		t.Fatalf("offered %v: a stranger's decline withheld the address", got)
	}
	// The client itself declines an address that is not its own, then
	// its own to another server: the offer stands.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.11"), serverID: serverIP})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: net.IPv4(192, 0, 2, 9)})
	if bind, held := l.alloc.Lookup(key7); !held || !bind.Address.Equal(net.IPv4(10, 1, 1, 10)) {
		t.Fatalf("the offer after two declines that were not about it: %+v %v", bind, held)
	}
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	if got := l.inj.last(t).yiaddr; !got.Equal(net.IPv4(10, 1, 1, 11)) {
		t.Fatalf("the next client was offered %v: 10.1.1.11 was withheld", got)
	}
	if c := l.fe.counted(); c["dhcpv4-declines"] != 0 {
		t.Fatalf("counters %v", c)
	}
	// Its own address, naming us: withheld, the attempt over.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if _, held := l.alloc.Lookup(key7); held || l.fe.counted()["dhcpv4-declines"] != 1 {
		t.Fatalf("the client's own decline: held %v, counters %v", held, l.fe.counted())
	}
}

// rfc2131 4.3.5 (DH4-15): an INFORM from a held client is answered to
// ciaddr with the parameters and no lease, no yiaddr; anyone else gets
// silence.
func TestInformAnswersHeldClientsWithoutALease(t *testing.T) {
	l := rig(t)
	replies := len(l.inj.frames)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")}) // offered, not bound
	if len(l.inj.frames) != replies+1 {
		t.Fatal("inform answered for a client we do not hold bound")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10"), params: []byte{6, 1}})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeAck || !r.dst.Equal(net.IPv4(10, 1, 1, 10)) || !r.yiaddr.Equal(net.IPv4zero) || r.opts[dhcpv4.OptLeaseTime] != nil ||
		!bytes.Equal(r.codes, []byte{53, 54, 6, 1}) {
		t.Fatalf("inform ack %+v", r)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("10.1.1.12")})
	if l.inj.last(t).codes[2] != 6 {
		t.Fatal("inform for another address answered")
	}
}

// rfc2131 4.1, rfc3046 2.2 (DH4-10, DH4-11, DH4-20, DH4-22): a relayed
// message is answered through giaddr on the server port, framed toward
// the relay, with option 82 echoed last; a NAK through a relay carries
// the broadcast bit.
func TestRelayedMessagesAreAnsweredThroughGiaddr(t *testing.T) {
	l := rig(t)
	relayMAC := net.HardwareAddr{2, 0, 0, 0, 0xaa, 0xaa}
	relay := []byte{1, 2, 'p', '1', 2, 3, 'c', 'p', 'e'}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, srcMAC: relayMAC, giaddr: net.ParseIP("10.1.1.2"), relay: relay, broadcast: true})
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeOffer || !r.dst.Equal(net.IPv4(10, 1, 1, 2)) || r.dstPort != dhcpv4.ServerPort || r.mac != relayMAC.String() {
		t.Fatalf("relayed offer %+v", r)
	}
	if r.codes[len(r.codes)-1] != dhcpv4.OptRelayAgent || !bytes.Equal(r.opts[dhcpv4.OptRelayAgent], relay) {
		t.Fatalf("option 82 not echoed last: %v", r.codes)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, srcMAC: relayMAC, giaddr: net.ParseIP("10.1.1.2"), requested: net.ParseIP("10.1.1.12"), serverID: serverIP, relay: relay})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeNak || !r.dst.Equal(net.IPv4(10, 1, 1, 2)) || r.codes[len(r.codes)-1] != dhcpv4.OptRelayAgent {
		t.Fatalf("relayed nak %+v", r)
	}
	// Option 82 that cannot fit is left out and counted.
	long := append([]byte{1, 253}, bytes.Repeat([]byte{'x'}, 253)...)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: long, hostname: "h"})
	if r := l.inj.last(t); r.opts[dhcpv4.OptRelayAgent] != nil {
		t.Fatal("oversize option 82 echoed")
	}
	if c := l.fe.counted(); c["relay agent information dropped"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// rfc3046 3.1, 3.2 (DH4-21): the circuit id and remote id ride as
// evidence and never choose the circuit: a frame whose option 82 names
// another line is answered on the circuit it arrived on, under that
// circuit's key.
func TestOption82IsEvidenceAndNeverSelectsTheCircuit(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: []byte{1, 6, 'a', 'c', '-', 'p', 't', 'p'}})
	last := l.inj.frames[len(l.inj.frames)-1]
	if last.GetCircuit().GetAcId() != "ac-1" {
		t.Fatalf("reply circuit %q", last.GetCircuit().GetAcId())
	}
	if _, held := l.alloc.Lookup(key7); !held {
		t.Fatal("binding not under the arrival circuit's key")
	}
	m, _ := dhcpv4.Parse(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: []byte{1, 2, 'c', '1', 2, 1, 'r'}, hostname: "h"}.build(t))
	if e := m.Evidence(); e.AgentCircuitID != "c1" || e.AgentRemoteID != "r" || e.Hostname != "h" {
		t.Fatalf("evidence %+v", e)
	}
}

// rfc2131 4.2 (DH4-1): a client identifier keys the binding; the same
// chaddr with another identifier is another subscriber, and the same
// chaddr on another circuit too.
func TestClientMacKeysTheBinding(t *testing.T) {
	l := rig(t)
	// ADR 0040 point 2: the subscriber key is the circuit plus the
	// client MAC for both families; option 61 is the IPv4 lease arm's
	// identity on the record (rfc2131 4.2), never the session's. One
	// MAC with three client identifiers is one subscriber and one
	// address; another MAC is another.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, clientID: []byte{0, 'a'}})
	first := l.inj.last(t).yiaddr
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, clientID: []byte{0, 'b'}})
	second := l.inj.last(t).yiaddr
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	third := l.inj.last(t).yiaddr
	if !first.Equal(second) || !second.Equal(third) {
		t.Fatalf("one MAC took three addresses: %v %v %v", first, second, third)
	}
	if _, held := l.alloc.Lookup(key7); !held {
		t.Fatal("binding not keyed by the client MAC")
	}
	if rec := l.leaseRecords(t)[key7]; rec.GetClientIdentity() != "id:0061" {
		t.Fatalf("the lease arm's identity is %q, want the first DISCOVER's option 61", rec.GetClientIdentity())
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}, clientID: []byte{0, 'a'}})
	if l.inj.last(t).yiaddr.Equal(first) {
		t.Fatal("two MACs shared an address")
	}
}

// rfc3442 (DH4-23): under UNNUMBERED_PTP the client gets a /32, the
// default route as option 121 and the router option beside it unless
// it asked for 121; the profile's T1 and T2 are used as set.
func TestUnnumberedPtpDeliversSlash32AndClasslessRoute(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	r := l.inj.last(t)
	gw := net.ParseIP("10.255.0.1").To4()
	if !bytes.Equal(r.opts[dhcpv4.OptSubnetMask], []byte{255, 255, 255, 255}) || !bytes.Equal(r.opts[dhcpv4.OptServerID], gw) ||
		!bytes.Equal(r.opts[dhcpv4.OptRouter], gw) || !bytes.Equal(r.opts[dhcpv4.OptClasslessRoute], append([]byte{0}, gw...)) ||
		r.opts[dhcpv4.OptBroadcast] != nil || r.opts[dhcpv4.OptDNS] != nil {
		t.Fatalf("ptp offer %+v", r.opts)
	}
	if u32(r.opts[dhcpv4.OptLeaseTime]) != 600 || u32(r.opts[dhcpv4.OptRenewalT1]) != 100 || u32(r.opts[dhcpv4.OptRebindingT2]) != 500 {
		t.Fatalf("profile timers not used: %v", r.opts)
	}
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{121, 3, 1}})
	r = l.inj.last(t)
	if r.opts[dhcpv4.OptRouter] != nil || r.opts[dhcpv4.OptClasslessRoute] == nil || !bytes.Equal(r.codes, []byte{53, 54, 51, 58, 59, 1, 121}) {
		t.Fatalf("router sent beside a requested 121: %v", r.codes)
	}
}

// rfc2132 9.8 (DH4-6): requested parameters come in the client's
// order, each once, only those configuration provides; unknown codes
// are omitted; the mask stays ahead of the router (rfc2132 3.3).
func TestRequestedParametersInTheClientsOrder(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{15, 3, 6, 6, 42, 1, 121, 28}})
	r := l.inj.last(t)
	if !bytes.Equal(r.codes, []byte{53, 54, 51, 58, 59, 1, 15, 3, 6, 28}) {
		t.Fatalf("order %v", r.codes)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{3}})
	if r := l.inj.last(t); !bytes.Equal(r.codes, []byte{53, 54, 51, 58, 59, 1, 3}) {
		t.Fatalf("only the router: %v", r.codes)
	}
}

// DH4-17: the lease timer ends the session at expiry plus the
// profile's grace, through the pipeline's one terminate routine.
func TestLeaseExpiryPlusGraceEndsTheSession(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if n := l.p.Tick(t0.Add(300 * time.Second)); n != 0 {
		t.Fatal("terminated inside the grace")
	}
	if n := l.p.Tick(t0.Add(330 * time.Second)); n != 1 || len(l.store.deletions) != 1 {
		t.Fatalf("expiry: %d terminated, %d deletions", n, len(l.store.deletions))
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("expired binding still held")
	}
	// An offer that timed out ends nothing.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if n := l.p.Tick(t0.Add(400 * time.Second)); n != 0 || len(l.store.deletions) != 1 {
		t.Fatal("a timed-out offer ended a session")
	}
}

// Frames the engine drops without a reply, each counted: a REQUEST
// with none of the state fields, an INFORM from nobody.
func TestFramesWithNoStateFieldsAreDropped(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC})
	l.p.HandlePunt("up", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: []byte{1, 2, 3}})
	if len(l.inj.frames) != 0 {
		t.Fatalf("%d replies to frames that deserve none", len(l.inj.frames))
	}
	if c := l.fe.counted(); c["dropped"] != 2 || c["unparseable"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// Rule 10 (DH4-28, DH4-29): the key, the server identifier and the
// parameters are the circuit's, so the other member of the group
// answers a renewal from the same binding with the same identity.
func TestRenewalAfterSwitchoverIsAnsweredFromTheSameBinding(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	before, _ := l.alloc.Lookup(key7)
	l.p.HandlePunt("up-2", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")}.build(t),
	})
	r := l.inj.last(t)
	after, _ := l.alloc.Lookup(key7)
	if r.typ != dhcpv4.TypeAck || !bytes.Equal(r.opts[dhcpv4.OptServerID], serverIP) || !after.Address.Equal(before.Address) || len(l.store.entities) != 2 {
		t.Fatalf("renewal via the other member: %+v, binding %+v", r, after)
	}
	if l.store.entities[1].GetIpoeSession().GetId() != l.store.entities[0].GetIpoeSession().GetId() {
		t.Fatal("the session id changed with the member")
	}
}

// DH4-26 and the precedence table: under a LOCAL policy the user's
// static address is the one offered, with the pool's mask and DNS; a
// client with no user is refused before any address is offered; once
// bound, a renewal is not re-admitted, so disabling the user keeps the
// session (design/subscriber-management.md) while its next DISCOVER is
// refused.
func TestLocalUserAddressAndNoReadmissionOnRenewal(t *testing.T) {
	l := rig(t)
	user := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if l.fe.counted()["refused: authenticate"] != 1 || len(l.inj.frames) != 0 {
		t.Fatalf("a client with no local user was answered: %v", l.fe.counted())
	}
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeDiscover, mac: user})
	// The user's own mask and DNS servers over the pool's; the gateway
	// is the interface address inside the address's own subnet.
	r := l.inj.last(t)
	if r.typ != dhcpv4.TypeOffer || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 50)) || !bytes.Equal(r.opts[dhcpv4.OptSubnetMask], []byte{255, 255, 255, 128}) ||
		!bytes.Equal(r.opts[dhcpv4.OptDNS], []byte{8, 8, 8, 8}) || !bytes.Equal(r.opts[dhcpv4.OptServerID], serverIP) || !bytes.Equal(r.opts[dhcpv4.OptBroadcast], []byte{10, 1, 1, 127}) {
		t.Fatalf("static offer %+v", r)
	}
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeRequest, mac: user, requested: net.ParseIP("10.1.1.50"), serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck || len(l.store.entities) != 1 || l.store.entities[0].GetIpoeSession().GetAddressing().GetIpv4Address() != "10.1.1.50" {
		t.Fatalf("static ack: %d sessions", len(l.store.entities))
	}
	if err := commit(t, l.ds, `{"subscriber-management": {"aaa": {"users": {"user": [{"config": {"username": "02:00:00:00:00:09", "enabled": false}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.now = t0.Add(150 * time.Second)
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeRequest, mac: user, ciaddr: net.ParseIP("10.1.1.50")})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("a bound client's renewal was re-admitted and refused")
	}
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeDiscover, mac: user})
	if l.fe.counted()["refused: authenticate"] != 2 {
		t.Fatal("a disabled user's new discover was admitted")
	}
}

// DH4-21, DH4-26: the username a LOCAL policy builds from the relay
// agent's circuit id admits the line's user; without the option the
// format collapses and the admission is refused, never defaulted to
// the MAC.
func TestEvidenceBuildsTheUsername(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-line", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if l.fe.counted()["refused: authenticate"] != 1 {
		t.Fatalf("empty username admitted: %v", l.fe.counted())
	}
	l.punt(t, "ac-line", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, relay: []byte{1, 6, 'l', 'i', 'n', 'e', '-', '7'}})
	if l.inj.lastType(t) != dhcpv4.TypeOffer {
		t.Fatal("the line's user was not admitted by its circuit id")
	}
}

// DH4-27, RS-3: the next CP life replays the lease record and answers
// the client's renewal from it, with the address, the pool's
// parameters and the instants the first life wrote; a lease already
// past its release instant when the CP comes back ends its session on
// the first tick, and a client whose record is gone is NAKed.
func TestRenewalAfterRestartIsAnsweredFromTheLeaseRecord(t *testing.T) {
	first := rig(t)
	first.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	first.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	first.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: other})
	first.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: other, requested: net.ParseIP("10.1.1.11"), serverID: serverIP})
	before, _ := first.alloc.Lookup(key7)

	// The next life holds the first's desired state, as the server's
	// own replay gives it, so nothing is re-applied by the restore.
	second := rigOver(t, first.ds, first.j, first.redis, &fakeStore{entities: first.store.entities})
	after, held := second.alloc.Lookup(key7)
	if !held || !after.Bound || !after.Address.Equal(before.Address) || !after.ExpiresAt.Equal(before.ExpiresAt) || !after.ReleaseAt.Equal(before.ReleaseAt) {
		t.Fatalf("lease after restart %+v, before %+v", after, before)
	}
	second.now = t0.Add(150 * time.Second)
	second.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")})
	r := second.inj.last(t)
	if r.typ != dhcpv4.TypeAck || !r.yiaddr.Equal(net.IPv4(10, 1, 1, 10)) || !bytes.Equal(r.opts[dhcpv4.OptDNS], []byte{9, 9, 9, 9, 1, 1, 1, 1}) || u32(r.opts[dhcpv4.OptLeaseTime]) != 300 {
		t.Fatalf("renewal after restart %+v", r)
	}
	if n := len(second.store.entities); n != 3 || second.store.entities[n-1].GetIpoeSession().GetId() != "sess-ac-1-020000000007" {
		t.Fatalf("session re-asserted %d times", n)
	}
	// The other client's lease was not renewed: it ends at its own
	// expiry plus the grace, counted from the first life's clock.
	if n := second.p.Tick(t0.Add(330 * time.Second)); n != 1 || len(second.store.deletions) != 1 || second.store.deletions[0].GetEntityId() != "sess-ac-1-020000000008" {
		t.Fatalf("expiry after restart: %d ended, %+v", n, second.store.deletions)
	}
	second.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: other, ciaddr: net.ParseIP("10.1.1.11")})
	if second.inj.lastType(t) != dhcpv4.TypeNak {
		t.Fatal("a client whose lease ended was not naked")
	}
}

// rfc2131 4.3.2 under UNNUMBERED_PTP (DH4-8): there is no local subnet
// to test an INIT-REBOOT against, so an unknown client gets silence,
// never a wrong-network NAK, and a held client is verified by its
// binding alone.
func TestInitRebootUnderUnnumberedPtpHasNoLocalSubnetTest(t *testing.T) {
	l := rig(t)
	gw := net.ParseIP("10.255.0.1")
	replies := len(l.inj.frames)
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("192.168.5.5")})
	if len(l.inj.frames) != replies {
		t.Fatal("an unknown ptp client was naked for its network")
	}
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("100.64.0.1"), serverID: gw})
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("100.64.0.9")})
	if r := l.inj.last(t); r.typ != dhcpv4.TypeNak || !bytes.Equal(r.opts[dhcpv4.OptServerID], gw.To4()) {
		t.Fatalf("held ptp client with the wrong address: %+v", r)
	}
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("100.64.0.1")})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("held ptp client with its address not acked")
	}
}

// refusingBind is the allocator with its journal refusing the bound
// record.
type refusingBind struct{ pipeline.Allocator }

func (refusingBind) Bind(string, time.Time, time.Time, time.Time, time.Time) (pipeline.Binding, error) {
	return pipeline.Binding{}, errors.New("lease record: disk full")
}

// RS-2: a lease the journal cannot hold is never announced: the REQUEST
// is dropped with the reason, no session is installed, and the offer
// stands for the client's retry.
func TestARefusedLeaseRecordIsNotAcked(t *testing.T) {
	l := rig(t)
	p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), refusingBind{l.alloc}, l.fe)
	frame := func(c clientFrame) *cpriv1.UpFrame {
		return &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: c.build(t)}
	}
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}))
	replies := len(l.inj.frames)
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP}))
	if len(l.inj.frames) != replies || len(l.store.entities) != 0 || l.fe.counted()["dropped"] != 1 {
		t.Fatalf("a refused record was acked: %v", l.fe.counted())
	}
	if b, held := l.alloc.Lookup(key7); !held || b.Bound {
		t.Fatalf("offer after the refused bind: %+v %v", b, held)
	}
}

// RS-5, ADR 0016: with the shard's Redis away nothing runs under a
// key: the frame is refused and counted, no reply, no record, and the
// established session is untouched; Redis back, the next frame is
// served.
func TestRedisAwayRefusesTheFrame(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	replies := len(l.inj.frames)
	addr := l.redisSrv.Addr()
	l.redisSrv.Close()
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10"), serverID: serverIP})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, 8}})
	if len(l.inj.frames) != replies || l.fe.counted()["refused: lock"] != 2 || len(l.store.deletions) != 0 {
		t.Fatalf("redis away: %v, %d deletions", l.fe.counted(), len(l.store.deletions))
	}
	if _, held := l.alloc.Lookup(key7); !held {
		t.Fatal("the session's lease went without the lock")
	}
	back := miniredis.NewMiniRedis()
	if err := back.StartAddr(addr); err != nil {
		t.Skipf("redis address not reusable: %v", err)
	}
	defer back.Close()
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if len(l.store.deletions) != 1 {
		t.Fatal("the release was not served once redis was back")
	}
}

// DH4-24: an attempt admitted on a frame that ends with neither an
// offer nor a session (a NAK, a drop, a release to another server) is
// over: its admission record goes with it, while an offer keeps the
// attempt open until its REQUEST or its timeout.
func TestAttemptsWithoutAnOfferOrASessionAreAbandoned(t *testing.T) {
	l := rig(t)
	admissions := func() int {
		n := map[string]bool{}
		l.j.Replay(journalv1.Kind_KIND_ADMISSION, func(rec *journalv1.Record) error {
			if rec.GetDeleted() {
				delete(n, rec.GetKey())
			} else {
				n[rec.GetKey()] = true
			}
			return nil
		})
		return len(n)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if admissions() != 1 {
		t.Fatal("an offer did not keep its attempt open")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: otherSrv})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeNak || admissions() != 0 {
		t.Fatalf("a naked attempt kept its record: %d live", admissions())
	}
	for i := byte(1); i <= 3; i++ {
		l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, i}})
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if admissions() != 3 {
		t.Fatalf("a dropped discover kept its record: %d live", admissions())
	}
	if l.p.Tick(t0.Add(time.Minute)); admissions() != 0 {
		t.Fatalf("timed-out offers kept their records: %d live", admissions())
	}
}

// A lease whose pool the operator removed cannot be served: its
// messages are dropped with the reason and the lease still ends its
// session at its own instant.
func TestLeaseWhosePoolIsGoneIsDroppedUntilExpiry(t *testing.T) {
	l := rig(t)
	gw := net.ParseIP("10.255.0.1")
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("100.64.0.1"), serverID: gw})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("ptp client not bound")
	}
	if _, err := l.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		if err := tree.Delete(config.MustParsePath("/subscriber-management/subscriber-profiles/subscriber-profile[name=ptp]/config/ipv4-pool")); err != nil {
			return err
		}
		return tree.Delete(config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=ptp]"))
	}); err != nil {
		t.Fatal(err)
	}
	replies := len(l.inj.frames)
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: net.ParseIP("100.64.0.1")})
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeInform, mac: subMAC, ciaddr: net.ParseIP("100.64.0.1")})
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.inj.frames) != replies || l.fe.counted()["dropped"] != 3 {
		t.Fatalf("a lease without a pool was served: %v", l.fe.counted())
	}
	if n := l.p.Tick(t0.Add(600 * time.Second)); n != 1 {
		t.Fatalf("expiry ended %d sessions", n)
	}
}

// counts is the frontend's counters and drops in one map, the shape the
// assertions below read: a leaf by its schema name, a drop by its
// reason (the two never collide: leaves are hyphenated names).
func (f *Frontend) counted() map[string]uint64 {
	counts, drops, _ := f.snapshot()
	for k, n := range drops {
		counts[k] = n
	}
	return counts
}

// server is what the relay saw of one upstream server.
func (f *Frontend) server(addr string) relayServer {
	_, _, servers := f.snapshot()
	return servers[addr]
}
