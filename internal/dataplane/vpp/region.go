// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package vpp is the UP's VPP driver. It owns the node-internal punt
// leg end to end: attach to the bng_punt shared memory region, drain
// the per-thread punt rings, and turn descriptors into CPRi frames. The
// layout it decodes is defined by
// up/vpp/plugins/bng_punt/bng_punt_shared.h; nothing above this package
// knows a punt ring exists (see context/design/up-contract.md, driver
// punt boundary).
package vpp

import (
	"encoding/binary"
	"fmt"
	"sync/atomic"
	"unsafe"
)

// Mirrors bng_punt_shared.h. These constants are the version-locked
// half of the protocol: a mismatch means the plugin and this driver
// were built apart, and attach fails rather than misreading frames.
const (
	shmMagic uint64 = 0x56424E4750554E54 // "VBNGPUNT"
	// Version 3 (vbng #558, bng_punt 1.2): a descriptor's two reserved
	// fields are a kind and a handle, the PPP protocol exists, and an
	// egress descriptor may address a tunnel or a session. The layout
	// is version 2's. Version 4: a tunnel's control message carries
	// its sender in front of the L2TP header as a circuit's does
	// (bng_punt_l2tp_peer_t), which is how the peer's port is learned
	// (L2TP-184); a version 3 plugin sends none, and reading its
	// message as if it did would take the header for an address.
	// Version 5 (ADR 0099): a descriptor is 32 octets and carries the
	// message's class in the octet after the timestamp.
	shmVersion uint32 = 5

	// egressFlagRoute (BNG_PUNT_EGRESS_F_ROUTE, shm version 2): the
	// slot holds an IPv4 packet and the descriptor's sw_if_index is an
	// IPv4 table id the plugin routes it in (ADR 0039 point 2, the
	// network_instance target; design/dhcpv4-relay-and-proxy.md, "The
	// inject").
	egressFlagRoute uint16 = 1 << 0

	headerSize     = 64
	ringHeaderSize = 64
	puntDescSize   = 32
	egressDescSize = 12

	ringHeadOffset      = 0
	ringTailOffset      = 8
	ringInterruptOffset = 16
)

// Punt protocol numbering, dense and plugin-local. The mapping to the
// CPRi contract enum lives in frame.go and is the only place the two
// numbering schemes meet.
const (
	protoDHCPv4 uint8 = iota
	protoDHCPv6
	protoPPPoEDiscovery
	protoPPPoESession
	protoL2TP
	protoL2GWTrigger
	protoPPP
	// A copy of a Router Solicitation, a session's start (bng_punt 1.3,
	// ADR 0105).
	protoNDRS
	protoCount
)

// What a punt descriptor's handle names (bng_punt_kind_t, shm version
// 3). An arrival on an interface names nothing, the frame carries its
// own tags; an arrival inside a tunnel carries the index bng_l2tp gave
// the tunnel, the session or the circuit at its add, which this driver
// maps back to the entity id it applied (design/l2tp.md, "The
// driver"). The handle is node-local and never leaves the driver
// (rule 5).
const (
	puntKindInterface uint8 = iota
	puntKindL2tpTunnel
	puntKindL2tpSession
	puntKindL2tpCircuit
)

// What a punted message is to its exchange (bng_punt_class_t, shm
// version 5): the plugin's node reads it from the message type and its
// policer drops by it; frame.go maps it to the contract's PuntClass for
// the CP's queues (ADR 0099). Continuing is the plugin's zero, what it
// names a message it cannot read.
const (
	puntClassContinuing uint8 = iota
	puntClassNew
	puntClassEnding
)

// header is the decoded region header. Every other offset comes from
// here, so the driver never assumes geometry the plugin did not report.
type header struct {
	Magic            uint64
	Version          uint32
	Flags            uint32
	NPuntRings       uint32
	PuntRingSize     uint32
	PuntRingStride   uint32
	PuntRingOffset   uint32
	EgressRingOffset uint32
	EgressRingSize   uint32
	PuntDataOffset   uint32
	EgressDataOffset uint32
	SlotSize         uint32
}

func parseHeader(region []byte) (header, error) {
	var h header
	if len(region) < headerSize {
		return h, fmt.Errorf("region too small: %d bytes", len(region))
	}
	le := binary.LittleEndian
	h.Magic = le.Uint64(region[0:])
	h.Version = le.Uint32(region[8:])
	h.Flags = le.Uint32(region[12:])
	h.NPuntRings = le.Uint32(region[16:])
	h.PuntRingSize = le.Uint32(region[20:])
	h.PuntRingStride = le.Uint32(region[24:])
	h.PuntRingOffset = le.Uint32(region[28:])
	h.EgressRingOffset = le.Uint32(region[32:])
	h.EgressRingSize = le.Uint32(region[36:])
	h.PuntDataOffset = le.Uint32(region[40:])
	h.EgressDataOffset = le.Uint32(region[44:])
	h.SlotSize = le.Uint32(region[48:])

	if h.Magic != shmMagic {
		return h, fmt.Errorf("bad magic %#x, not a bng_punt region", h.Magic)
	}
	if h.Version != shmVersion {
		return h, fmt.Errorf("shm protocol version %d, driver speaks %d: "+
			"plugin and agent were built apart", h.Version, shmVersion)
	}
	if !isPow2(h.PuntRingSize) || !isPow2(h.EgressRingSize) {
		return h, fmt.Errorf("ring sizes must be powers of 2, got punt %d egress %d",
			h.PuntRingSize, h.EgressRingSize)
	}
	if h.NPuntRings == 0 {
		return h, fmt.Errorf("no punt rings in region")
	}
	if h.SlotSize == 0 {
		return h, fmt.Errorf("zero slot size")
	}

	// Everything the driver will index must be inside the mapping. A
	// truncated region has to fail here, not on the first frame.
	end := uint64(h.EgressDataOffset) + uint64(h.EgressRingSize)*uint64(h.SlotSize)
	if end > uint64(len(region)) {
		return h, fmt.Errorf("region is %d bytes, layout needs %d", len(region), end)
	}
	if uint64(h.PuntRingOffset)+uint64(h.NPuntRings)*uint64(h.PuntRingStride) >
		uint64(len(region)) {
		return h, fmt.Errorf("punt rings do not fit the region")
	}
	return h, nil
}

func isPow2(v uint32) bool { return v != 0 && v&(v-1) == 0 }

// puntDesc is one punt descriptor, copied out of the ring.
type puntDesc struct {
	DataOffset uint32
	SwIfIndex  uint32
	DataLength uint16
	Protocol   uint8
	Kind       uint8
	Handle     uint32
	Timestamp  uint64
	Class      uint8
}

func parsePuntDesc(b []byte) puntDesc {
	le := binary.LittleEndian
	return puntDesc{
		DataOffset: le.Uint32(b[0:]),
		SwIfIndex:  le.Uint32(b[4:]),
		DataLength: le.Uint16(b[8:]),
		Protocol:   b[10],
		Kind:       b[11],
		Handle:     le.Uint32(b[12:]),
		Timestamp:  le.Uint64(b[16:]),
		Class:      b[24],
	}
}

func putEgressDesc(b []byte, dataOffset, swIfIndex uint32, dataLength, flags uint16) {
	le := binary.LittleEndian
	le.PutUint32(b[0:], dataOffset)
	le.PutUint32(b[4:], swIfIndex)
	le.PutUint16(b[8:], dataLength)
	le.PutUint16(b[10:], flags)
}

// ring is one side of one SPSC ring. head, tail and the interrupt flag
// live in the shared region, so they are touched with atomics against
// mapped memory rather than copied out.
type ring struct {
	head      *uint64
	tail      *uint64
	interrupt *uint32
	descs     []byte
	size      uint64
	descSize  int
}

func ringAt(region []byte, offset, size uint32, descSize int) ring {
	base := region[offset:]
	descBytes := int(size) * descSize
	return ring{
		head:      (*uint64)(unsafe.Pointer(&base[ringHeadOffset])),
		tail:      (*uint64)(unsafe.Pointer(&base[ringTailOffset])),
		interrupt: (*uint32)(unsafe.Pointer(&base[ringInterruptOffset])),
		descs:     base[ringHeaderSize : ringHeaderSize+descBytes],
		size:      uint64(size),
		descSize:  descSize,
	}
}

func (r *ring) desc(seq uint64) []byte {
	slot := int(seq & (r.size - 1))
	return r.descs[slot*r.descSize : (slot+1)*r.descSize]
}

// Acquire on head pairs with the producer's release store: once the
// head is visible, the descriptor and the frame behind it are too.
func (r *ring) loadHead() uint64   { return atomic.LoadUint64(r.head) }
func (r *ring) loadTail() uint64   { return atomic.LoadUint64(r.tail) }
func (r *ring) storeTail(v uint64) { atomic.StoreUint64(r.tail, v) }
func (r *ring) storeHead(v uint64) { atomic.StoreUint64(r.head, v) }

// clearInterrupt lets the producer signal again. Clearing after
// draining, never before, is what makes a frame that arrives mid-drain
// produce another wakeup instead of being missed.
func (r *ring) clearInterrupt() { atomic.StoreUint32(r.interrupt, 0) }

// takeInterrupt reports whether this side owes the peer an eventfd
// write, flipping the flag 0 -> 1 exactly once per pending batch.
func (r *ring) takeInterrupt() bool {
	return atomic.CompareAndSwapUint32(r.interrupt, 0, 1)
}
