// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The lab's shape: two user planes, a group over access2 with up1
// active, a loopback lending 10.1.1.1/24, pools with and without DNS,
// a local user with a password and one without, and one circuit per
// profile variant the tests need. access0 carries the jumbo profile's
// 1500 plus the PPPoE 8 (verifyMaxPayload).
const labDocument = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 1508}}, {"config": {"name": "access2"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access2"}}]}}
  ]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
    {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
    {"config": {"id": "ci-lo2", "type": "LOOPBACK"}}
  ]}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}, {"config": {"name": "timed", "session-timeout": 100}}]},
    "pd-pools": {"pd-pool": [
      {"config": {"name": "slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}},
      {"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}},
      {"config": {"name": "tiny", "prefix": "2001:db8:5::/63", "delegated-length": 64}}
    ]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.12", "dns-server": ["9.9.9.9", "1.1.1.1"]}},
      {"config": {"name": "onedns", "prefix": "10.1.2.0/24", "range-start": "10.1.2.10", "range-end": "10.1.2.12", "dns-server": ["9.9.9.9"]}},
      {"config": {"name": "nodns", "prefix": "10.1.3.0/24", "range-start": "10.1.3.10", "range-end": "10.1.3.12"}}
    ]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "any", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "users", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}},
        {"config": {"name": "line", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}
      ]},
      "users": {"user": [
        {"config": {"username": "alice", "password": "secret", "ipv6-dns-server": ["2001:db8::99"]}},
        {"config": {"username": "line-7"}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "timed", "aaa-policy": "any", "service-profile": "timed", "ipv4-pool": ["homes"]}},
      {"config": {"name": "locals", "aaa-policy": "users", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "lines", "aaa-policy": "line", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "onedns", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["onedns"]}},
      {"config": {"name": "nodns", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["nodns"]}},
      {"config": {"name": "poolless", "aaa-policy": "any", "service-profile": "basic"}},
      {"config": {"name": "dual6", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["slaac"], "pd-pool": ["pd"]}},
      {"config": {"name": "v6only", "aaa-policy": "any", "service-profile": "basic", "slaac-pool": ["slaac"], "pd-pool": ["pd"]}},
      {"config": {"name": "v6noslaac", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["homes"], "pd-pool": ["pd"]}},
      {"config": {"name": "v6tiny", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["onedns"], "slaac-pool": ["tiny"]}},
      {"config": {"name": "dual6na", "aaa-policy": "any", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes6"], "slaac-pool": ["slaac"], "pd-pool": ["pd"]}}
    ]},
    "pppoe": {"profiles": {"profile": [
      {"config": {"name": "std", "ac-name": "vbng-lab"}},
      {"config": {"name": "listed", "ac-name": "vbng-lab", "service-name-policy": "ACCEPT_LISTED", "service-names": ["internet", "voip"]}},
      {"config": {"name": "pap", "ac-name": "vbng-lab", "authentication": "PAP_ONLY"}},
      {"config": {"name": "chap", "ac-name": "vbng-lab", "authentication": "CHAP_ONLY"}},
      {"config": {"name": "none", "ac-name": "vbng-lab", "authentication": "NONE"}},
      {"config": {"name": "jumbo", "ac-name": "vbng-lab", "max-payload": 1500, "authentication": "NONE"}},
      {"config": {"name": "noecho", "ac-name": "vbng-lab", "echo-interval": 0, "authentication": "NONE"}},
      {"config": {"name": "fast", "ac-name": "vbng-lab", "restart-timer": 1, "max-configure": 2, "max-terminate": 2, "max-failure": 2, "authentication": "NONE"}},
      {"config": {"name": "v6", "ac-name": "vbng-lab", "authentication": "NONE"},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6, "dns-server": ["2001:db8::53"], "dns-search": ["lab.example"]}}},
      {"config": {"name": "v6fast", "ac-name": "vbng-lab", "max-failure": 2, "authentication": "NONE"},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6}}},
      {"config": {"name": "v6lt", "ac-name": "vbng-lab", "authentication": "NONE"},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6, "router-lifetime": 1800}}},
      {"config": {"name": "pap6", "ac-name": "vbng-lab", "authentication": "PAP_ONLY"},
       "ipv6": {"config": {"enabled": true, "server-duid": "lab", "ra-interval": 6, "dns-server": ["2001:db8::53"]}}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-1", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}},
      {"config": {"id": "ac-timed", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "timed", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 101}}]}}},
      {"config": {"id": "ac-listed", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "listed"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 102}}]}}},
      {"config": {"id": "ac-pap", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "locals", "pppoe-profile": "pap"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 103}}]}}},
      {"config": {"id": "ac-chap", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "locals", "pppoe-profile": "chap"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 104}}]}}},
      {"config": {"id": "ac-line", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "lines", "pppoe-profile": "pap"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 105}}]}}},
      {"config": {"id": "ac-linechap", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "lines", "pppoe-profile": "chap"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 106}}]}}},
      {"config": {"id": "ac-none", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 107}}]}}},
      {"config": {"id": "ac-jumbo", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "jumbo"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 108}}]}}},
      {"config": {"id": "ac-noecho", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "noecho"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 109}}]}}},
      {"config": {"id": "ac-fast", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "fast"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 110}}]}}},
      {"config": {"id": "ac-onedns", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "onedns", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 111}}]}}},
      {"config": {"id": "ac-nodns", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "nodns", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 112}}]}}},
      {"config": {"id": "ac-nopool", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "poolless", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 113}}]}}},
      {"config": {"id": "ac-noprofile", "punt-protocol": ["PPPOE_DISCOVERY"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 114}}]}}},
      {"config": {"id": "ac-nosub", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "pppoe-profile": "none"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 115}}]}}},
      {"config": {"id": "ac-nolo", "punt-protocol": ["PPPOE_DISCOVERY"], "subscriber-profile": "homes", "pppoe-profile": "std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 116}}]}}},
      {"config": {"id": "ac-noaddr", "punt-protocol": ["PPPOE_DISCOVERY"], "unnumbered-interface": "ci-lo2", "subscriber-profile": "homes", "pppoe-profile": "std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 117}}]}}},
      {"config": {"id": "ac-g", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}},
      {"config": {"id": "ac-v6", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "dual6", "pppoe-profile": "v6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 201}}]}}},
      {"config": {"id": "ac-v6only", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "v6only", "pppoe-profile": "v6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 202}}]}}},
      {"config": {"id": "ac-v6noslaac", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "v6noslaac", "pppoe-profile": "v6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 203}}]}}},
      {"config": {"id": "ac-v6ug", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "dual6", "pppoe-profile": "v6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 118}}]}}},
      {"config": {"id": "ac-v6fast", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "dual6", "pppoe-profile": "v6fast"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 204}}]}}},
      {"config": {"id": "ac-v6na", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "dual6na", "pppoe-profile": "v6lt"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 205}}]}}},
      {"config": {"id": "ac-v6tiny", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "v6tiny", "pppoe-profile": "v6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 206}}]}}},
      {"config": {"id": "ac-v6pap", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "locals", "pppoe-profile": "pap6"},
       "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 207}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}},
      {"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}
  }
}`

// fakeStore records what is applied and answers HasEntity from it;
// every UP is associated and advertises the echo offload unless the
// test says otherwise.
type fakeStore struct {
	entities  []*upv1.Entity
	deletions []*upv1.Deletion
	noOffload map[string]bool
	noIPv6    map[string]bool
	away      map[string]bool
	err       error
}

func (f *fakeStore) Apply(entities []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.entities = append(f.entities, entities...)
	f.deletions = append(f.deletions, deletions...)
	return 1, nil
}

func (f *fakeStore) Associated(string) bool { return true }

func (f *fakeStore) UpStatus(string) *upv1.StatusReport { return nil }

func (f *fakeStore) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }

func (f *fakeStore) SrgOrders() uint64 { return 0 }

func (f *fakeStore) Capabilities(up string) (*upv1.Capabilities, bool) {
	if f.away[up] {
		return nil, false
	}
	return &upv1.Capabilities{LcpEchoOffload: !f.noOffload[up], Ipv6: !f.noIPv6[up], NdOffload: !f.noIPv6[up], AnyInnerVlan: true}, true
}

func (f *fakeStore) QueryStats(string, []string) error { return nil }

// HasEntity: the last word on the id, an apply or a deletion.
func (f *fakeStore) HasEntity(_, id string) bool {
	has := false
	for _, e := range f.entities {
		if e.GetPppoeSession().GetId() == id || e.GetIpoeSession().GetId() == id {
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

// last is the newest PppoeSession applied.
func (f *fakeStore) last(t *testing.T) *upv1.PppoeSession {
	t.Helper()
	for i := len(f.entities) - 1; i >= 0; i-- {
		if s := f.entities[i].GetPppoeSession(); s != nil {
			return s
		}
	}
	t.Fatal("no pppoe session applied")
	return nil
}

// injected is one CpFrame with the UP it went to.
type injected struct {
	up    string
	frame *cpriv1.CpFrame
}

type fakeInjector struct {
	frames []injected
	err    error
}

func (f *fakeInjector) Inject(up string, frame *cpriv1.CpFrame) error {
	if f.err != nil {
		return f.err
	}
	f.frames = append(f.frames, injected{up, frame})
	return nil
}

// take returns the frames injected since the last take, decoded.
func (f *fakeInjector) take(t *testing.T) []*reply {
	t.Helper()
	var out []*reply
	for _, in := range f.frames {
		out = append(out, decodeReply(t, in))
	}
	f.frames = nil
	return out
}

// one returns the single frame injected since the last take.
func (f *fakeInjector) one(t *testing.T) *reply {
	t.Helper()
	rs := f.take(t)
	if len(rs) != 1 {
		t.Fatalf("%d frames injected, want 1", len(rs))
	}
	return rs[0]
}

// none asserts nothing was injected since the last take.
func (f *fakeInjector) none(t *testing.T) {
	t.Helper()
	if rs := f.take(t); len(rs) != 0 {
		t.Fatalf("%d frames injected, want none: %+v", len(rs), rs[0])
	}
}

// reply is an injected payload taken apart: the PPPoE frame (the
// payload starts at the PPPoE header, the UP frames it) and, for a
// session frame, its PPP protocol and control packet.
type reply struct {
	up       string
	mac      string
	protocol cpriv1.Protocol
	acID     string
	fr       *Frame
	ppp      uint16
	pkt      packet
	opts     []option
	raw      []byte // the PPP information field as sent
}

var acMAC = net.HardwareAddr{2, 0, 0, 0, 0, 0xac}

func decodeReply(t *testing.T, in injected) *reply {
	t.Helper()
	et := uint16(etherDiscovery)
	if in.frame.GetProtocol() == cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		et = etherSession
	}
	mac, _ := net.ParseMAC(in.frame.GetClientMac())
	fr, err := Parse(ether(mac, acMAC, et, in.frame.GetPayload()))
	if err != nil {
		t.Fatalf("injected frame: %v", err)
	}
	r := &reply{up: in.up, mac: in.frame.GetClientMac(), protocol: in.frame.GetProtocol(), acID: in.frame.GetCircuit().GetAcId(), fr: fr}
	if !fr.Discovery {
		// rfc1661 sec 2: two octets, the low one odd and the high one
		// even.
		if len(fr.Payload) < 2 || fr.Payload[0]&1 != 0 || fr.Payload[1]&1 != 1 {
			t.Fatalf("injected session frame with a bad protocol field: %x", fr.Payload)
		}
		r.ppp, r.raw = u16(fr.Payload), fr.Payload[2:]
		if r.ppp == protoIP6 {
			// An in-band DHCPv6 datagram, not a control packet.
			return r
		}
		var ok bool
		r.pkt, ok = parseControl(r.raw)
		if !ok || len(r.raw) > defaultMRU {
			t.Fatalf("injected control packet malformed: %x", fr.Payload)
		}
		r.opts = parseOptions(r.pkt.data)
	}
	return r
}

// describe renders injected frames for a failure message: the
// discovery code or the PPP protocol and control code of each.
func describe(rs []*reply) string {
	var out []string
	for _, r := range rs {
		if r.fr.Discovery {
			out = append(out, fmt.Sprintf("disc%#02x(sid=%d)", r.fr.Code, r.fr.SessionID))
			continue
		}
		out = append(out, fmt.Sprintf("%#04x/%d(sid=%d,id=%d)", r.ppp, r.pkt.code, r.fr.SessionID, r.pkt.id))
	}
	return strings.Join(out, " ")
}

// option returns the reply's option of a type.
func (r *reply) option(typ uint8) ([]byte, bool) {
	for _, o := range r.opts {
		if o.typ == typ {
			return o.data, true
		}
	}
	return nil, false
}

// ether builds a client frame as it is punted: Ethernet with one tag,
// straight off the wire.
func ether(dst, src net.HardwareAddr, et uint16, payload []byte) []byte {
	frame := append([]byte{}, dst...)
	frame = append(frame, src...)
	frame = append(frame, 0x81, 0x00, 0x00, 100)
	frame = append(frame, byte(et>>8), byte(et))
	return append(frame, payload...)
}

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
	now      time.Time
	// inner is the inner tag the next frames arrive with, 0 for none.
	inner uint32
	// The handoff's two ends as a test stages them (handoff_test.go):
	// the tunnel sets an Accept carries and the provider they go to.
	auth     *tunnelAuth
	provider *handoffProvider
}

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

func rig(t *testing.T) *lab {
	t.Helper()
	comp := startComponent(t)
	ds := comp.Datastore()
	if err := commit(t, ds, labDocument); err != nil {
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

// rigOver is one CP life over a datastore, a journal, a Redis and the
// desired state the server holds: the real allocator, aaa service and
// lock client, both frontends on the pipeline, the restores run as
// main runs them.
func rigOver(t *testing.T, ds *config.Datastore, j *journal.Journal, redisAddr string, store *fakeStore) *lab {
	t.Helper()
	return rigOverJournal(t, ds, j, j, redisAddr, store)
}

// rigOverJournal is rigOver with the journal the core and the allocator
// write through given apart from the one the test reads back: a test
// stages a refusal of one record kind through a wrapper (flakyJournal)
// while the replay still reads the real file.
func rigOverJournal(t *testing.T, ds *config.Datastore, raw *journal.Journal, j pipeline.Journal, redisAddr string, store *fakeStore) *lab {
	t.Helper()
	l := &lab{inj: &fakeInjector{}, store: store, ds: ds, j: raw, redis: redisAddr, now: t0, alloc: ipam.New(slog.Default(), ds, j)}
	if _, err := l.alloc.Restore(); err != nil {
		t.Fatal(err)
	}
	l.locker = lock.New(redisAddr, "shard-test")
	l.locker.Acquire = 100 * time.Millisecond
	t.Cleanup(func() { l.locker.Close() })
	ipoeFe := ipoe.New(slog.Default(), ds, redisAddr, "shard-test")
	t.Cleanup(func() { ipoeFe.Close() })
	l.auth = &tunnelAuth{Authenticator: aaa.New(slog.Default(), ds)}
	l.p = pipeline.New(slog.Default(), l.store, l.inj, ds, j, l.locker, l.auth, l.alloc, ipoeFe)
	l.fe = New(slog.Default(), ds, l.p)
	l.fe.now = func() time.Time { return l.now }
	// As main wires it: the PPP relay's records in the lock's Redis.
	tx := dhcpv6.NewTransactions(redisAddr, "shard-test")
	t.Cleanup(func() { tx.Close() })
	l.fe.SetTransactions(tx)
	l.p.Register(l.fe)
	l.provider = &handoffProvider{}
	l.p.RegisterHandoff(l.provider)
	if _, _, err := l.p.Restore(); err != nil {
		t.Fatal(err)
	}
	return l
}

// punt delivers one client frame of a protocol on a circuit from up1.
func (l *lab) punt(acID string, proto cpriv1.Protocol, src net.HardwareAddr, payload []byte) {
	l.puntFrom("up1", acID, proto, src, payload)
}

func (l *lab) puntFrom(up, acID string, proto cpriv1.Protocol, src net.HardwareAddr, payload []byte) {
	et, dst := uint16(etherDiscovery), net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if proto == cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		et, dst = etherSession, acMAC
	}
	l.p.HandlePunt(up, &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: l.inner}}},
		Protocol: proto,
		Payload:  ether(dst, src, et, payload),
	})
}

// session is the frontend's session for a key, nil when none.
func (l *lab) session(key string) *pppSession {
	l.fe.mu.Lock()
	defer l.fe.mu.Unlock()
	return l.fe.sessions[key]
}

// context is the journal's live session-context record of a key.
func (l *lab) context(t *testing.T, key string) (*journalv1.SessionContext, bool) {
	t.Helper()
	live := map[string]*journalv1.Record{}
	if err := l.j.Replay(journalv1.Kind_KIND_SESSION_CONTEXT, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(live, rec.GetKey())
		} else {
			live[rec.GetKey()] = rec
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec, ok := live[pipeline.SessionID(key)]
	return rec.GetSessionContext(), ok
}

// client is a scripted PPPoE host: it walks discovery and PPP against
// the frontend one frame at a time, so a test can stop at any step
// and look.
type client struct {
	t    *testing.T
	l    *lab
	acID string
	mac  net.HardwareAddr
	key  string

	cookie   []byte
	id       uint16
	magic    uint32
	nextID   uint8
	hostUniq []byte
	tags     []Tag // extra PADI and PADR tags
}

func newClient(t *testing.T, l *lab, acID string, last byte) *client {
	mac := net.HardwareAddr{2, 0, 0, 0, 0, last}
	return &client{t: t, l: l, acID: acID, mac: mac, key: acID + "/" + mac.String(), magic: 0x1000 + uint32(last), hostUniq: []byte{0, 0, 0, 0, 0, 0, 0, last}}
}

func (c *client) padi() []*reply {
	tags := append([]Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}}, c.tags...)
	c.l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADI, 0, tags))
	return c.l.inj.take(c.t)
}

func (c *client) padr() []*reply {
	tags := append([]Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}, {Type: tagACCookie, Value: c.cookie}}, c.tags...)
	c.l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADR, 0, tags))
	return c.l.inj.take(c.t)
}

func (c *client) padt() {
	c.l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADT, c.id, nil))
}

// ppp sends one PPP control packet of the session and returns what
// the AC injected in answer.
func (c *client) ppp(protocol uint16, p packet) []*reply {
	return c.pppRaw(protocol, p.encode())
}

// pppRaw sends one PPP packet with an information field as given (an
// IPv6 datagram in-band) and returns what the AC injected in answer.
func (c *client) pppRaw(protocol uint16, info []byte) []*reply {
	c.l.punt(c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, protocol, info))
	return c.l.inj.take(c.t)
}

func (c *client) ident() uint8 {
	c.nextID++
	return c.nextID
}

// open runs discovery and LCP to Opened: the PADS comes alone (ADR
// 0146), the client's own Configure-Request (MRU 1492, its magic) draws
// the AC's request and then its Configure-Ack, and the AC's request is
// acked as sent. Returned are the AC's Configure-Ack and any packet
// that followed the opening.
func (c *client) open() []*reply {
	c.t.Helper()
	rs := c.padi()
	if len(rs) != 1 || rs[0].fr.Code != codePADO {
		c.t.Fatalf("padi answered with %+v", rs)
	}
	c.cookie, _ = rs[0].fr.Tag(tagACCookie)
	req := c.start()
	return append([]*reply{req[1]}, c.ppp(protoLCP, packet{code: codeConfAck, id: req[0].pkt.id, data: req[0].pkt.data})...)
}

// start sends the PADR and the client's first Configure-Request, and
// returns the AC's own request and its Configure-Ack, in that order.
func (c *client) start() []*reply {
	c.t.Helper()
	rs := c.padr()
	if len(rs) != 1 || rs[0].fr.Code != codePADS {
		c.t.Fatalf("padr answered with %d frames", len(rs))
	}
	c.id = rs[0].fr.SessionID
	opts := []option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}}
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)})
	if len(rs) != 2 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeConfReq || rs[1].pkt.code != codeConfAck {
		c.t.Fatalf("the first configure-request answered with %d frames", len(rs))
	}
	return rs
}

// chapResponse answers a Challenge for a user (rfc1994 4.1: MD5 over
// the Identifier, the secret and the Challenge Value).
func (c *client) chapResponse(challenge *reply, user, secret string) []*reply {
	c.t.Helper()
	n := int(challenge.pkt.data[0])
	h := md5.New()
	h.Write([]byte{challenge.pkt.id})
	h.Write([]byte(secret))
	h.Write(challenge.pkt.data[1 : 1+n])
	data := append([]byte{16}, h.Sum(nil)...)
	data = append(data, user...)
	return c.ppp(protoCHAP, packet{code: chapResponse, id: challenge.pkt.id, data: data})
}

func (c *client) papRequest(user, password string) []*reply {
	data := append([]byte{byte(len(user))}, user...)
	data = append(data, byte(len(password)))
	data = append(data, password...)
	return c.ppp(protoPAP, packet{code: papRequest, id: c.ident(), data: data})
}

// ipcp runs the Network-Layer phase to Opened from the AC's first
// IPCP Configure-Request (ours): it is acked, the client asks for an
// address and both DNS servers with 0.0.0.0, takes the Nak's values
// and sends them back; returns the AC's final replies and the Nak.
func (c *client) ipcp(acReq *reply) (nak *reply, final []*reply) {
	c.t.Helper()
	if acReq.ppp != protoIPCP || acReq.pkt.code != codeConfReq {
		c.t.Fatalf("not the ac's ipcp request: %+v", acReq)
	}
	if out := c.ppp(protoIPCP, packet{code: codeConfAck, id: acReq.pkt.id, data: acReq.pkt.data}); len(out) != 0 {
		c.t.Fatalf("ipcp ack answered with %+v", out[0])
	}
	zero := []byte{0, 0, 0, 0}
	opts := []option{{typ: ipcpAddress, data: zero}, {typ: ipcpPrimaryDNS, data: zero}, {typ: ipcpSecondDNS, data: zero}}
	rs := c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)})
	if len(rs) != 1 || rs[0].pkt.code != codeConfNak {
		c.t.Fatalf("ipcp request answered with %d frames, first %+v", len(rs), rs)
	}
	nak = rs[0]
	final = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: nak.pkt.data})
	return nak, final
}

func u32be(b []byte) uint32 { return binary.BigEndian.Uint32(b) }

// The lab exchange end to end through the configured modules under
// CHAP (rfc2516 5.1 to 5.4; rfc1661 sec 4, 5; rfc1994 4.1, 4.2;
// rfc1332 3.3; rfc1877 1.1, 1.3): the PADO carries the AC-Name, the
// echoed Service-Name, a cookie and the Host-Uniq; the PADS carries a
// session id in 1 to 0xfffe and LCP opens with MRU 1492, CHAP-MD5 and
// a magic; the Challenge names the AC and the Response for the local
// user's secret draws Success; IPCP Naks 0.0.0.0 with the pool's
// address and both DNS servers and acks the second request, the
// entity installed before that ack leaves with the session id, the
// peer's MRU, the offload and both magics (ADR 0032 points 1 and 6,
// PP-1, PP-10, PP-80, PP-87, PP-88).
func TestFullExchangeChapInstallsThePppoeSession(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 7)
	rs := c.padi()
	if len(rs) != 1 || rs[0].fr.Code != codePADO || rs[0].fr.SessionID != 0 || rs[0].mac != c.mac.String() || rs[0].protocol != cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY {
		t.Fatalf("pado %+v", rs)
	}
	pado := rs[0].fr
	if name, _ := pado.Tag(tagACName); string(name) != "vbng-lab" {
		t.Fatalf("ac-name %q", name)
	}
	if sn, ok := pado.Tag(tagServiceName); !ok || len(sn) != 0 {
		t.Fatalf("service name %v %v", sn, ok)
	}
	if hu, _ := pado.Tag(tagHostUniq); string(hu) != string(c.hostUniq) {
		t.Fatalf("host-uniq %x", hu)
	}
	// Sixteen octets of the HMAC, the bucket's four and the group's name.
	c.cookie, _ = pado.Tag(tagACCookie)
	if len(c.cookie) != 20+len("srg-0") {
		t.Fatalf("cookie %x", c.cookie)
	}
	// The PADS leaves alone: our Configure-Request waits for the host's
	// first frame (ADR 0146).
	rs = c.padr()
	if len(rs) != 1 || rs[0].fr.Code != codePADS {
		t.Fatalf("padr answered with %d frames", len(rs))
	}
	c.id = rs[0].fr.SessionID
	if c.id == 0 || c.id == sessionIDReserved {
		t.Fatalf("session id %d", c.id)
	}
	if hu, _ := rs[0].fr.Tag(tagHostUniq); string(hu) != string(c.hostUniq) {
		t.Fatal("pads without the host-uniq")
	}
	// The client's request draws ours ahead of its Configure-Ack.
	opts := []option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}}
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)})
	if len(rs) != 2 || rs[1].pkt.code != codeConfAck {
		t.Fatalf("client request answered with %d frames", len(rs))
	}
	req := rs[0]
	if req.fr.SessionID != c.id || req.ppp != protoLCP || req.pkt.code != codeConfReq {
		t.Fatalf("lcp request %+v", req)
	}
	if mru, _ := req.option(optMRU); u16(mru) != pppoeMRU {
		t.Fatalf("mru option %x", mru)
	}
	if a, _ := req.option(optAuth); len(a) != 3 || u16(a) != protoCHAP || a[2] != chapMD5 {
		t.Fatalf("auth option %x", a)
	}
	if m, ok := req.option(optMagic); !ok || u32be(m) == 0 {
		t.Fatalf("magic option %x", m)
	}
	if len(l.store.entities) != 0 {
		t.Fatal("entity before the session")
	}
	// The client acks ours and the Challenge follows, naming the AC.
	rs = c.ppp(protoLCP, packet{code: codeConfAck, id: req.pkt.id, data: req.pkt.data})
	if len(rs) != 1 || rs[0].ppp != protoCHAP || rs[0].pkt.code != chapChallenge {
		t.Fatalf("the ack of our request answered with %d frames", len(rs))
	}
	challenge := rs[0]
	if n := int(challenge.pkt.data[0]); n != challengeLen || string(challenge.pkt.data[1+n:]) != "vbng-lab" {
		t.Fatalf("challenge %x", challenge.pkt.data)
	}
	rs = c.chapResponse(challenge, "alice", "secret")
	if len(rs) != 2 || rs[0].ppp != protoCHAP || rs[0].pkt.code != chapSuccess || rs[0].pkt.id != challenge.pkt.id || rs[1].ppp != protoIPCP {
		t.Fatalf("response answered with %d frames", len(rs))
	}
	if addr, _ := rs[1].option(ipcpAddress); !net.IP(addr).Equal(net.IPv4(10, 1, 1, 1)) {
		t.Fatalf("our ipcp address %v", addr)
	}
	nak, final := c.ipcp(rs[1])
	if a, _ := nak.option(ipcpAddress); !net.IP(a).Equal(net.IPv4(10, 1, 1, 10)) {
		t.Fatalf("nak address %v", a)
	}
	if d1, _ := nak.option(ipcpPrimaryDNS); !net.IP(d1).Equal(net.IPv4(9, 9, 9, 9)) {
		t.Fatalf("primary dns %v", d1)
	}
	if d2, _ := nak.option(ipcpSecondDNS); !net.IP(d2).Equal(net.IPv4(1, 1, 1, 1)) {
		t.Fatalf("secondary dns %v", d2)
	}
	if len(final) != 1 || final[0].pkt.code != codeConfAck {
		t.Fatalf("final %+v", final)
	}
	sess := l.store.last(t)
	if sess.GetId() != "sess-ac-chap-020000000007" || sess.GetAcId() != "ac-chap" || sess.GetPppoeSessionId() != uint32(c.id) ||
		sess.GetClientMac() != c.mac.String() || sess.GetPppMtu() != pppoeMRU || sess.GetAddressing().GetIpv4Address() != "10.1.1.10" {
		t.Fatalf("entity %+v", sess)
	}
	off := sess.GetLcpEchoOffload()
	if !off.GetEnabled() || off.GetIntervalSeconds() != 30 || off.GetMaxMissed() != 3 || off.GetTxMagic() == 0 || off.GetRxMagic() != c.magic {
		t.Fatalf("offload %+v", off)
	}
	s := l.session(c.key)
	if s == nil || !s.installed || !s.link.InNetwork() || off.GetTxMagic() != s.link.State().LocalMagic {
		t.Fatalf("session %+v", s)
	}
	b, ok := l.alloc.Lookup(c.key)
	if !ok || !b.Bound || !b.ReleaseAt.IsZero() || !b.ExpiresAt.IsZero() {
		t.Fatalf("binding %+v", b)
	}
	sc, ok := l.context(t, c.key)
	pe := sc.GetPppoe()
	if !ok || sc.GetAccessProtocol() != "PPPOE" || sc.GetUsername() != "alice" || pe.GetSessionId() != uint32(c.id) || pe.GetAuthenticationProtocol() != "CHAP" ||
		pe.GetAuthenticationOutcome() != "ACCEPTED" || pe.GetPeerMagic() != c.magic || pe.GetLocalMru() != pppoeMRU || pe.GetPeerMru() != pppoeMRU || !pe.GetIpcpOpened() || pe.GetHostUniq() != "0000000000000007" {
		t.Fatalf("context %+v", sc)
	}
	// ADR 0128: the session keeps the PADR's tags as they arrived, its
	// Host-Uniq (rfc2516 Appendix A, 0x0103) among them.
	if tags := pe.GetDiscoveryTags(); !bytes.Contains(tags, []byte{0x01, 0x03, 0x00, 0x08, 0, 0, 0, 0, 0, 0, 0, 7}) {
		t.Fatalf("kept tags %x", tags)
	}
	if n := l.fe.counted(); n["pado-sent"] != 1 || n["pads-sent"] != 1 || n["sessions-installed"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// counted is the frontend's counters and drops in one map, the shape
// the assertions read: a leaf by its schema name, a drop by its reason
// (the two never collide: leaves are hyphenated names).
func (f *Frontend) counted() map[string]uint64 {
	counts, drops := f.snapshot()
	for k, n := range drops {
		counts[k] = n
	}
	return counts
}
