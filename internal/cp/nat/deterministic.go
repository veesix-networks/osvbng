// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The deterministic mode of rfc7422 section 2 as the CP's allocator
// runs it (ADR 0062 point 2; design/cgnat.md, the third section): a
// subscriber's block is a function of the pool's configuration and its
// inside address, the inverse answers a disclosure request from
// configuration alone, and the UP sees the same NatMapping as under
// PBA. The variables are the operator's (I, O, D, M, A and R as the
// port range's complement); C, S and the dynamic range are derived
// here, once per generation, and shown in state so an operator can
// compute a block by hand. det44's forward and reverse arithmetic
// (det44.h) is the same and is cited, not linked: its sessions are
// claimed by CAS on a flat vector with a main-thread walker, which
// fails the hot-path bar, so nothing of det44 runs on the UP.

// detPrefix is one inside prefix of the enumeration: every address of
// the prefix, the network and broadcast addresses included, so the
// enumeration is a function of the configuration alone.
type detPrefix struct {
	instance string
	prefix   netip.Prefix
	// offset is the index of the prefix's first address in the
	// enumeration; size its address count.
	offset, size uint64
}

// detShape is what the verifier derives from a deterministic pool and
// the allocator and the reverse function read.
type detShape struct {
	prefixes []detPrefix
	// N_I, N_O: the enumeration's length and the usable outside
	// addresses (rfc7422 2: I and O).
	insideAddresses, outsideAddresses uint64
	// C: the compression ratio, ceil(N_I / N_O); D the dynamic factor;
	// S the ports per subscriber, floor(P / (C + D)) rounded down to
	// whole blocks; M the maximum ports per subscriber (S when unset).
	C, D, S, M uint64
	// dynamicStart is the first port of every address's dynamic range
	// (port-range-start + C * S), one past the range end when D is 0.
	dynamicStart int
	// firstDynamicBlock is the PBA block index the dynamic range starts
	// at (C * S / block-size); overflowBlocks the blocks one subscriber
	// may draw from it, floor((M - S) / block-size).
	firstDynamicBlock, overflowBlocks int
	algorithm                         string
}

// detVariables is the deterministic container as decoded, with the
// pool's leaves the derivation needs.
type detVariables struct {
	name                string
	dynamicFactor       uint32
	maxPorts            *uint32
	algorithm           string
	blockSize           int
	portRangeStart      int
	portRangeEnd        int
	insidePrefixes      []detPrefix // instance and prefix set, the rest derived
	usableOutsideAddrs  int
	utilisationAlarmSet bool
}

// deriveDet is rfc7422 2 steps 1 and 2 for the sequential algorithm:
// the enumeration in (instance, prefix) order, C, S and the dynamic
// range, and the contradictions refused at commit (design/cgnat.md,
// the third section's "What the verifier refuses": S of 0, D and M in
// contradiction, no inside prefix, the alarm leaf with no dynamic
// range). The messages name the pool so a refusal reads on its own.
func deriveDet(v detVariables) (*detShape, error) {
	if len(v.insidePrefixes) == 0 {
		return nil, fmt.Errorf("pool %s: mode DETERMINISTIC needs an inside prefix, the enumeration the block is computed from (rfc7422 2)", v.name)
	}
	if v.algorithm != "" && v.algorithm != "SEQUENTIAL" {
		return nil, fmt.Errorf("pool %s: algorithm %s is not built; SEQUENTIAL is (ADR 0062 point 2)", v.name, v.algorithm)
	}
	s := &detShape{D: uint64(v.dynamicFactor), algorithm: "SEQUENTIAL", outsideAddresses: uint64(v.usableOutsideAddrs)}
	// The enumeration's order is the one an operator reads in the
	// record and the tree: instances by their shown name (the default
	// instance as "default", not the "" the pool carries it as), then
	// prefixes by address.
	prefixes := slices.Clone(v.insidePrefixes)
	slices.SortFunc(prefixes, func(a, b detPrefix) int {
		if c := strings.Compare(orDefaultName(a.instance), orDefaultName(b.instance)); c != 0 {
			return c
		}
		return a.prefix.Masked().Addr().Compare(b.prefix.Masked().Addr())
	})
	var offset uint64
	for _, p := range prefixes {
		p.prefix = p.prefix.Masked()
		p.size = uint64(1) << (32 - p.prefix.Bits())
		p.offset = offset
		offset += p.size
		s.prefixes = append(s.prefixes, p)
	}
	s.insideAddresses = offset
	if s.outsideAddresses == 0 { // covskip: the outside prefix rules refuse an empty address set first
		return nil, fmt.Errorf("pool %s: no usable outside address", v.name)
	}
	s.C = (s.insideAddresses + s.outsideAddresses - 1) / s.outsideAddresses
	ports := uint64(v.portRangeEnd - v.portRangeStart + 1)
	blockSize := uint64(v.blockSize)
	s.S = ports / (s.C + s.D) / blockSize * blockSize
	if s.S == 0 {
		return nil, fmt.Errorf("pool %s: mode DETERMINISTIC: %d inside addresses over %d outside addresses is a compression ratio of %d, which with dynamic-factor %d leaves %d ports per subscriber, fewer than one block of %d (rfc7422 2 step 2; ADR 0062 point 2)",
			v.name, s.insideAddresses, s.outsideAddresses, s.C, s.D, ports/(s.C+s.D), v.blockSize)
	}
	s.dynamicStart = v.portRangeStart + int(s.C*s.S)
	s.firstDynamicBlock = int(s.C * s.S / blockSize)
	s.M = s.S
	if v.maxPorts != nil {
		s.M = uint64(*v.maxPorts)
	}
	switch {
	case s.M < s.S:
		return nil, fmt.Errorf("pool %s: max-ports %d is below the %d ports of the deterministic range (rfc7422 2 step 4: M bounds the range and its overflow)", v.name, s.M, s.S)
	case s.D > 0 && s.M == s.S:
		if v.maxPorts == nil {
			return nil, fmt.Errorf("pool %s: dynamic-factor %d leaves a dynamic range no subscriber may draw from: max-ports is unset (rfc7422 2 step 4)", v.name, s.D)
		}
		return nil, fmt.Errorf("pool %s: dynamic-factor %d leaves a dynamic range no subscriber may draw from: max-ports %d equals the deterministic range (rfc7422 2 step 4)", v.name, s.D, s.M)
	case s.D == 0 && s.M > s.S:
		return nil, fmt.Errorf("pool %s: max-ports %d promises ports above the deterministic range of %d with dynamic-factor 0, which leaves no dynamic range to draw them from (rfc7422 2 step 2 note)", v.name, s.M, s.S)
	}
	s.overflowBlocks = int((s.M - s.S) / blockSize)
	if v.utilisationAlarmSet && s.D == 0 {
		return nil, fmt.Errorf("pool %s: utilisation-alarm-percent measures the dynamic range's blocks, and dynamic-factor 0 leaves none (rfc7422 2.2)", v.name)
	}
	return s, nil
}

// index is the enumeration's index of an inside address in its
// instance (rfc7422 2: the subscriber's position in I), or false when
// the pool lists no prefix holding it there.
func (s *detShape) index(instance string, inside netip.Addr) (uint64, bool) {
	for _, p := range s.prefixes {
		if p.instance == instance && p.prefix.Contains(inside) {
			return p.offset + addrOffset(p.prefix.Addr(), inside), true
		}
	}
	return 0, false
}

// address is the enumeration's address at index n, or false past the
// end.
func (s *detShape) address(n uint64) (string, netip.Addr, bool) {
	for _, p := range s.prefixes {
		if n >= p.offset && n < p.offset+p.size {
			return p.instance, addrAt(p.prefix.Addr(), n-p.offset), true
		}
	}
	return "", netip.Addr{}, false
}

// forward is rfc7422 2 step 2 for A = SEQUENTIAL (algorithm 0): inside
// address n of the enumeration is outside address n div C and slot n
// mod C, the ports [start + slot * S, start + (slot + 1) * S - 1].
// Returns the outside address index and the port range.
func (s *detShape) forward(n uint64, portRangeStart int) (addrIndex uint64, start, end int) {
	k, j := n/s.C, n%s.C
	start = portRangeStart + int(j*s.S)
	return k, start, start + int(s.S) - 1
}

// reverseSlot is the inverse of forward for one outside address at
// index k and a port inside the port range: the enumeration index of
// the subscriber whose deterministic range holds the port, or false
// when the port lies in the dynamic range (rfc7422 2 step 4) or the
// slot is beyond the enumeration (the last address's spare slots).
func (s *detShape) reverseSlot(k uint64, port, portRangeStart int) (n uint64, dynamic, ok bool) {
	j := uint64(port-portRangeStart) / s.S
	if j >= s.C {
		return 0, true, false
	}
	n = k*s.C + j
	if n >= s.insideAddresses {
		return 0, false, false
	}
	return n, false, true
}

func addrOffset(base, a netip.Addr) uint64 {
	b, x := base.As4(), a.As4()
	return uint64(uint32(x[0])<<24|uint32(x[1])<<16|uint32(x[2])<<8|uint32(x[3])) -
		uint64(uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]))
}

func addrAt(base netip.Addr, off uint64) netip.Addr {
	b := base.As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]) + uint32(off)
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// record is rfc7422 section 3's configuration record for one pool: the
// timestamp is the log line's; I with its mask per instance, O with
// its mask and the excluded addresses, D, M, A and R (every port
// outside the port range), and the derived C, S and dynamic range so
// an operator reads the whole mapping from one line. Logged by the
// reconciler at the commit that changes it and once a day (record.go).
// configurationEvent is the record as the IPFIX options template
// carries it (design/cgnat.md, the fourth section's template 260): I
// per instance with its mask, O with the excluded addresses, D, M, A
// (0 for SEQUENTIAL as rfc7422 3's example numbers it) and R as port
// ranges.
func (p *Pool) configurationEvent() *journalv1.NatEventRecord {
	s := p.Det
	var inside []string
	for _, pf := range s.prefixes {
		inside = append(inside, orDefaultName(pf.instance)+":"+pf.prefix.String())
	}
	outside := strings.Join(p.Entity.GetOutsidePrefixes(), ",")
	if len(p.Excluded) > 0 {
		outside += " excluded " + strings.Join(p.Excluded, ",")
	}
	reserved := fmt.Sprintf("0-%d", p.PortRangeStart-1)
	if end := int(p.Entity.GetPortRangeEnd()); end < 65535 {
		reserved += fmt.Sprintf(",%d-65535", end+1)
	}
	algorithm := uint32(0) // SEQUENTIAL, the one algorithm offered (ADR 0062 point 2)
	return &journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_CONFIGURATION, Pool: p.Name, PoolId: p.Entity.GetNatInstanceId(),
		Configuration: &journalv1.NatEventRecord_Configuration{InsidePrefixes: strings.Join(inside, ","), OutsidePrefixes: outside,
			DynamicFactor: uint32(s.D), MaxPorts: uint32(s.M), Algorithm: algorithm, ReservedPorts: reserved}}
}

func (p *Pool) record() string {
	s := p.Det
	if s == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pool=%s mode=DETERMINISTIC", p.Name)
	b.WriteString(" inside=")
	for i, pf := range s.prefixes {
		if i > 0 {
			b.WriteByte(',')
		}
		inst := pf.instance
		if inst == "" {
			inst = "default"
		}
		fmt.Fprintf(&b, "%s:%s", inst, pf.prefix)
	}
	b.WriteString(" outside=")
	for i, pfx := range p.Entity.GetOutsidePrefixes() {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pfx)
	}
	if ex := p.Excluded; len(ex) > 0 {
		b.WriteString(" excluded=")
		b.WriteString(strings.Join(ex, ","))
	}
	reserved := fmt.Sprintf("0-%d", p.PortRangeStart-1)
	if end := int(p.Entity.GetPortRangeEnd()); end < 65535 {
		reserved += fmt.Sprintf(",%d-65535", end+1)
	}
	dynamic := "none"
	if s.D > 0 {
		dynamic = fmt.Sprintf("%d-%d", s.dynamicStart, p.Entity.GetPortRangeEnd())
	}
	fmt.Fprintf(&b, " D=%d M=%d A=%s R=%s C=%d S=%d inside-addresses=%d outside-addresses=%d dynamic-range=%s block-size=%d",
		s.D, s.M, s.algorithm, reserved, s.C, s.S, s.insideAddresses, s.outsideAddresses, dynamic, p.BlockSize)
	return b.String()
}
