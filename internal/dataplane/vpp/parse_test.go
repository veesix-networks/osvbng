// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

func TestParsePortsSpec(t *testing.T) {
	if ports, err := parsePorts("  "); err != nil || len(ports) != 0 {
		t.Fatalf("empty: %v %v", ports, err)
	}
	ports, err := parsePorts("1:access0; 2:access1")
	if err != nil || ports[1] != "access0" || ports[2] != "access1" {
		t.Fatalf("pairs: %v %v", ports, err)
	}
	for _, bad := range []string{"1", "x:access0", "3:"} {
		if _, err := parsePorts(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestVlanTagsReadFromTheFrameItself(t *testing.T) {
	frame := func(tags ...uint16) []byte {
		f := make([]byte, 12)
		for _, tag := range tags {
			f = binary.BigEndian.AppendUint16(f, 0x8100)
			f = binary.BigEndian.AppendUint16(f, tag)
		}
		return binary.BigEndian.AppendUint16(f, 0x0800)
	}
	if o, i := vlanTags(frame()); o != 0 || i != 0 {
		t.Fatalf("untagged: %d %d", o, i)
	}
	if o, i := vlanTags(frame(100)); o != 100 || i != 0 {
		t.Fatalf("single: %d %d", o, i)
	}
	if o, i := vlanTags(frame(100, 7)); o != 100 || i != 7 {
		t.Fatalf("double: %d %d", o, i)
	}
	// A frame cut off after the first tag has only that tag.
	if o, i := vlanTags(frame(100)[:16]); o != 100 || i != 0 {
		t.Fatalf("truncated after outer: %d %d", o, i)
	}
	if o, i := vlanTags(make([]byte, 10)); o != 0 || i != 0 {
		t.Fatalf("short: %d %d", o, i)
	}
}

func TestBuildEthernetRefusalsAndIPv6(t *testing.T) {
	src := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	ip := cpriv1.Protocol_PROTOCOL_UNSPECIFIED
	if _, err := buildEthernet(ip, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, make([]byte, 10)); err == nil || !strings.Contains(err.Error(), "too short") {
		t.Fatalf("short payload: %v", err)
	}
	if _, err := buildEthernet(ip, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, make([]byte, 40)); err == nil || !strings.Contains(err.Error(), "not IPv4 or IPv6") {
		t.Fatalf("version nibble zero: %v", err)
	}
	v6 := make([]byte, 40)
	v6[0] = 0x60
	f, err := buildEthernet(ip, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, v6)
	if err != nil || binary.BigEndian.Uint16(f[12:14]) != 0x86dd {
		t.Fatalf("ipv6 frame: %v %x", err, f[:14])
	}
}

// A PPPoE payload starts at the PPPoE header, so the IP rule does not
// apply: the ethertype comes from CpFrame.protocol (rfc2516 section 4,
// 0x8863 for discovery and 0x8864 for the session), the destination
// is the client, and six octets is the least a PPPoE payload can be.
func TestBuildEthernetFramesPppoeByProtocol(t *testing.T) {
	src := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	pado := []byte{0x11, 0x07, 0x00, 0x00, 0x00, 0x04, 0x01, 0x01, 0x00, 0x00}
	f, err := buildEthernet(cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, "02:00:00:00:00:02", src, tpidDot1q, 100, 7, pado)
	if err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint16(f[20:22]) != 0x8863 || !bytes.Equal(f[22:], pado) || f[0] != 0x02 || f[5] != 0x02 {
		t.Fatalf("discovery frame % x", f)
	}
	lcp := []byte{0x11, 0x00, 0x00, 0x2a, 0x00, 0x06, 0xc0, 0x21, 0x01, 0x01, 0x00, 0x04}
	f, err = buildEthernet(cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, lcp)
	if err != nil || binary.BigEndian.Uint16(f[12:14]) != 0x8864 || !bytes.Equal(f[14:], lcp) {
		t.Fatalf("session frame: %v % x", err, f)
	}
	if _, err := buildEthernet(cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, lcp[:5]); err == nil || !strings.Contains(err.Error(), "pppoe payload too short") {
		t.Fatalf("short pppoe payload: %v", err)
	}
}

func TestParseHeaderRefusals(t *testing.T) {
	if _, err := parseHeader(make([]byte, headerSize-1)); err == nil || !strings.Contains(err.Error(), "too small") {
		t.Fatalf("short region: %v", err)
	}
	region := make([]byte, headerSize)
	if _, err := parseHeader(region); err == nil || !strings.Contains(err.Error(), "bad magic") {
		t.Fatalf("zero magic: %v", err)
	}
	binary.LittleEndian.PutUint64(region[0:], shmMagic)
	binary.LittleEndian.PutUint32(region[8:], shmVersion+1)
	if _, err := parseHeader(region); err == nil || !strings.Contains(err.Error(), "built apart") {
		t.Fatalf("other version: %v", err)
	}
}

func TestCapabilitiesSupportsAndApiStrings(t *testing.T) {
	c := Capabilities{SupportedProtocols: 1 << 1}
	if !c.Supports(1) || c.Supports(0) || c.Supports(200) {
		t.Fatal("protocol bitmap")
	}
	if trimAPIString("abc\x00\x00") != "abc" {
		t.Fatal("padding kept")
	}
}

// A punt descriptor of shm version 3 carries what an arrival inside a
// tunnel belongs to: a kind and bng_l2tp's handle of the object, in
// the two fields version 2 reserved (bng_punt_shared.h), and of version
// 5 the message's class in the octet after the timestamp (ADR 0099).
func TestPuntDescriptorCarriesTheKindAndTheHandle(t *testing.T) {
	b := make([]byte, puntDescSize)
	le := binary.LittleEndian
	le.PutUint32(b[0:], 4096)
	le.PutUint32(b[4:], 7)
	le.PutUint16(b[8:], 60)
	b[10] = protoL2TP
	b[11] = puntKindL2tpTunnel
	le.PutUint32(b[12:], 42)
	le.PutUint64(b[16:], 9)
	b[24] = puntClassEnding
	d := parsePuntDesc(b)
	want := puntDesc{DataOffset: 4096, SwIfIndex: 7, DataLength: 60, Protocol: protoL2TP,
		Kind: puntKindL2tpTunnel, Handle: 42, Timestamp: 9, Class: puntClassEnding}
	if d != want {
		t.Fatalf("descriptor = %+v, want %+v", d, want)
	}
}

// An arrival that names a tunnel, a session or a circuit is resolved
// by l2tpUpFrame (l2tp_test.go); the Ethernet path refuses one rather
// than read its payload as a frame and send an empty identity (rule
// 5).
func TestAnArrivalInsideATunnelIsDroppedWhileTheDriverHoldsNoHandle(t *testing.T) {
	for _, d := range []puntDesc{
		{Protocol: protoL2TP, Kind: puntKindL2tpTunnel, Handle: 3},
		{Protocol: protoPPP, Kind: puntKindL2tpSession, Handle: 4},
		{Protocol: protoL2TP, Kind: puntKindL2tpCircuit, Handle: 5},
	} {
		up, err := toUpFrame(d, []byte{0xc8, 0x02}, newCircuitRegistry())
		if err == nil || up != nil || !strings.Contains(err.Error(), "does not hold") {
			t.Fatalf("kind %d: frame %v, err %v", d.Kind, up, err)
		}
	}
}
