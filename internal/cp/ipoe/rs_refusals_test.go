// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// applyDown is the rig's store, its members and what they advertise,
// taking nothing.
type applyDown struct{ *fakeStore }

func (applyDown) Apply([]*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, errors.New("journal down")
}

// rfc4861 4.1 and 6.1.1: what the punt hands over is read as a Router
// Solicitation only when it is one. Each frame here is the well formed
// one of rsBytes with one thing wrong.
func TestAFrameThatIsNoRouterSolicitationIsNamed(t *testing.T) {
	good := rsBytes(subMAC, rsLL, 255)
	if _, err := parseRS(good); err != nil {
		t.Fatal(err)
	}
	// Two tags: the EtherType is at 20, the IPv6 header at 22, the
	// ICMPv6 message at 62.
	notIPv6 := append([]byte(nil), good...)
	binary.BigEndian.PutUint16(notIPv6[20:], 0x0800)
	notICMP := append([]byte(nil), good...)
	notICMP[22+6] = 17
	advertisement := append([]byte(nil), good...)
	advertisement[62] = 134
	withCode := append([]byte(nil), good...)
	withCode[63] = 1
	for name, c := range map[string]struct {
		frame []byte
		want  string
	}{
		"shorter than an Ethernet header": {good[:13], "frame of 13 octets"},
		"another EtherType":               {notIPv6, "not an IPv6 frame"},
		"ends inside its tags":            {good[:19], "not an IPv6 frame"},
		"ends inside the IPv6 header":     {good[:22+30], "IPv6 packet of 30 octets"},
		"not ICMPv6":                      {notICMP, "not a router solicitation"},
		"a router advertisement":          {advertisement, "not a router solicitation"},
		"a code that is not 0":            {withCode, "not a router solicitation"},
	} {
		if _, err := parseRS(c.frame); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// ADR 0105 point 3 with rule 8a: a Router Solicitation starts a session
// only on a circuit that can serve it, and each refusal is counted
// under its reason: a circuit nobody configured, a profile that serves
// no IPv6, an unnumbered interface with no IPv6 address, a member that
// did not advertise IPv6, a subscriber the provider refuses, and a
// store that does not take the session.
func TestARouterSolicitationIsRefusedByNameWhereItCannotBeServed(t *testing.T) {
	l := slaacRig(t)
	for ac, reason := range map[string]string{
		"ac-unknown": "refused: circuit is not configured",
		"ac-v4":      "refused: profile serves no ipv6",
		"ac-nolo6":   "refused: unnumbered interface ci-lo4 has no ipv6-address",
	} {
		l.puntRS(ac, subMAC, rsLL)
		if l.fe.counted()[reason] != 1 {
			t.Errorf("%s: %q not counted: %v", ac, reason, l.fe.counted())
		}
	}

	l = slaacRig(t)
	l.store.noIpv6 = true
	l.puntRS("ac-1", subMAC, rsLL)
	if sessionUp(l, key7) || l.fe.counted()["refused: ipv6 or nd offload not advertised"] != 1 {
		t.Fatalf("a session on a member without ipv6: %v", l.fe.counted())
	}

	l = slaacRig(t)
	refused := pipeline.New(slog.Default(), l.store, l.inj, l.ds, l.j, l.locker, refusingAuth{}, l.alloc, l.fe)
	refused.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_ND_RS, Payload: rsBytes(subMAC, rsLL, 255)})
	if l.fe.counted()["refused: authenticate"] != 1 {
		t.Fatalf("a refused subscriber: %v", l.fe.counted())
	}
	if _, held := l.alloc.Lookup(key7); held {
		t.Fatal("a refused subscriber holds a prefix")
	}

	// The prefix is bound and the session is not: the host's next
	// solicitation is admitted again and finds the prefix held.
	l = slaacRig(t)
	down := pipeline.New(slog.Default(), applyDown{l.store}, l.inj, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), l.alloc, l.fe)
	down.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_ND_RS, Payload: rsBytes(subMAC, rsLL, 255)})
	if l.fe.counted()["install-failures"] != 1 || l.fe.counted()["rs-sessions-started"] != 0 {
		t.Fatalf("a store that is down: %v", l.fe.counted())
	}
	if b, held := l.alloc.Lookup(key7); !held || b.SLAAC == nil {
		t.Fatalf("the prefix was not kept for the next solicitation: %+v, %v", b, held)
	}
}

// ADR 0128: a session keeps the request it was bound on, the first
// pipeline.RequestCap octets of it, and a longer one is counted as
// cut: a DHCPv4 REQUEST served here, one relayed, and a DHCPv6
// message. The session is bound all the same.
func TestARequestLongerThanASessionKeepsIsCutAndCounted(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	offered := l.inj.last(t).yiaddr
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: offered, serverID: serverIP, vendor: 1100})
	if !sessionUp(l, key7) || l.fe.counted()["request-truncated"] != 1 {
		t.Fatalf("served: session up %v, counted %v", sessionUp(l, key7), l.fe.counted())
	}

	l = relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.100"), serverID: kea1, vendor: 1100})
	if len(l.forwards(t, 0)) == 0 || l.fe.counted()["request-truncated"] != 1 {
		t.Fatalf("relayed: forwarded %d, counted %v", len(l.forwards(t, 0)), l.fe.counted())
	}

	l = rigDoc(t, dualDocument)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pad: 1100})
	if !sessionUp(l, key7) || l.fe.counted()["request-truncated"] != 1 {
		t.Fatalf("dhcpv6: session up %v, counted %v", sessionUp(l, key7), l.fe.counted())
	}
}
