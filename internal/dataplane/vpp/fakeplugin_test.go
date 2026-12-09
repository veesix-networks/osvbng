// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fakePlugin is the producer half of the bng_punt protocol, written
// against bng_punt_shared.h rather than against the driver. Two
// independent implementations of one spec is the point: if the driver
// and the plugin only agreed with each other through shared Go code,
// these tests would prove nothing about the C side.
type fakePlugin struct {
	t      *testing.T
	region []byte
	hdr    header

	shmPath    string
	socketPath string

	puntEventFD   int
	egressEventFD int

	listener net.Listener
	heads    []uint64 // producer-side head per punt ring
	// class is the bng_punt_class_t the next punts carry (shm version
	// 5); zero is continuing, what the plugin names an unread message.
	class uint8
}

func newFakePlugin(t *testing.T, nRings, ringSize, egressRingSize, slotSize uint32) *fakePlugin {
	t.Helper()

	dir := t.TempDir()
	f := &fakePlugin{
		t:          t,
		shmPath:    filepath.Join(dir, "punt"),
		socketPath: filepath.Join(dir, "punt.evt"),
		heads:      make([]uint64, nRings),
	}

	ringStride := uint32(ringHeaderSize) + ringSize*puntDescSize
	hdr := header{
		Magic:            shmMagic,
		Version:          shmVersion,
		NPuntRings:       nRings,
		PuntRingSize:     ringSize,
		PuntRingStride:   ringStride,
		PuntRingOffset:   headerSize,
		EgressRingOffset: headerSize + nRings*ringStride,
		EgressRingSize:   egressRingSize,
		SlotSize:         slotSize,
	}
	hdr.PuntDataOffset = hdr.EgressRingOffset + ringHeaderSize +
		egressRingSize*egressDescSize
	hdr.EgressDataOffset = hdr.PuntDataOffset + nRings*ringSize*slotSize
	size := int(hdr.EgressDataOffset + egressRingSize*slotSize)
	f.hdr = hdr

	file, err := os.OpenFile(f.shmPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(int64(size)); err != nil {
		t.Fatal(err)
	}

	region, err := unix.Mmap(int(file.Fd()), 0, size,
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(region) })
	f.region = region
	f.writeHeader()

	f.puntEventFD = mustEventfd(t)
	f.egressEventFD = mustEventfd(t)

	lis, err := net.Listen("unix", f.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	f.listener = lis
	t.Cleanup(func() { lis.Close() })

	// One attach per connection, exactly as the plugin does it.
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			uc := conn.(*net.UnixConn)
			rights := unix.UnixRights(f.puntEventFD, f.egressEventFD)
			_, _, _ = uc.WriteMsgUnix([]byte{'V'}, rights, nil)
			conn.Close()
		}
	}()

	return f
}

func mustEventfd(t *testing.T) int {
	t.Helper()
	fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func (f *fakePlugin) writeHeader() {
	le := binary.LittleEndian
	le.PutUint64(f.region[0:], f.hdr.Magic)
	le.PutUint32(f.region[8:], f.hdr.Version)
	le.PutUint32(f.region[12:], f.hdr.Flags)
	le.PutUint32(f.region[16:], f.hdr.NPuntRings)
	le.PutUint32(f.region[20:], f.hdr.PuntRingSize)
	le.PutUint32(f.region[24:], f.hdr.PuntRingStride)
	le.PutUint32(f.region[28:], f.hdr.PuntRingOffset)
	le.PutUint32(f.region[32:], f.hdr.EgressRingOffset)
	le.PutUint32(f.region[36:], f.hdr.EgressRingSize)
	le.PutUint32(f.region[40:], f.hdr.PuntDataOffset)
	le.PutUint32(f.region[44:], f.hdr.EgressDataOffset)
	le.PutUint32(f.region[48:], f.hdr.SlotSize)
}

func (f *fakePlugin) puntRing(idx uint32) ring {
	return ringAt(f.region, f.hdr.PuntRingOffset+idx*f.hdr.PuntRingStride,
		f.hdr.PuntRingSize, puntDescSize)
}

func (f *fakePlugin) egressRing() ring {
	return ringAt(f.region, f.hdr.EgressRingOffset, f.hdr.EgressRingSize,
		egressDescSize)
}

// punt does what bng_punt_to_shm does: copy the frame into this ring's
// slot, fill the descriptor, publish the head, and signal only when the
// interrupt flag flips.
func (f *fakePlugin) punt(ringIdx uint32, swIfIndex uint32, protocol uint8, frame []byte, timestamp uint64) {
	f.t.Helper()
	f.puntAs(ringIdx, swIfIndex, protocol, puntKindInterface, 0, frame, timestamp)
}

// puntAs is punt with shm version 3's kind and handle: an arrival
// inside a tunnel names bng_l2tp's object by the index its add gave.
func (f *fakePlugin) puntAs(ringIdx uint32, swIfIndex uint32, protocol, kind uint8, handle uint32, frame []byte, timestamp uint64) {
	f.t.Helper()

	r := f.puntRing(ringIdx)
	head := f.heads[ringIdx]
	if head-r.loadTail() >= r.size {
		f.t.Fatal("fake plugin: punt ring full")
	}
	slot := head & (r.size - 1)

	dataOffset := uint64(f.hdr.PuntDataOffset) +
		(uint64(ringIdx)*uint64(f.hdr.PuntRingSize)+slot)*uint64(f.hdr.SlotSize)
	copy(f.region[dataOffset:dataOffset+uint64(len(frame))], frame)

	desc := r.desc(head)
	le := binary.LittleEndian
	le.PutUint32(desc[0:], uint32(dataOffset))
	le.PutUint32(desc[4:], swIfIndex)
	le.PutUint16(desc[8:], uint16(len(frame)))
	desc[10] = protocol
	desc[11] = kind
	le.PutUint32(desc[12:], handle)
	le.PutUint64(desc[16:], timestamp)
	desc[24] = f.class
	clear(desc[25:puntDescSize])

	head++
	f.heads[ringIdx] = head
	r.storeHead(head)

	if r.takeInterrupt() {
		var buf [8]byte
		buf[0] = 1
		if _, err := unix.Write(f.puntEventFD, buf[:]); err != nil {
			f.t.Fatalf("fake plugin: signal punt eventfd: %v", err)
		}
	}
}

// readEgress consumes everything the driver has queued for transmit.
func (f *fakePlugin) readEgress() []egressFrame {
	r := f.egressRing()
	head := r.loadHead()
	tail := r.loadTail()

	var out []egressFrame
	for ; tail != head; tail++ {
		desc := r.desc(tail)
		le := binary.LittleEndian
		offset := le.Uint32(desc[0:])
		swIfIndex := le.Uint32(desc[4:])
		length := le.Uint16(desc[8:])
		flags := le.Uint16(desc[10:])

		payload := make([]byte, length)
		copy(payload, f.region[offset:uint32(offset)+uint32(length)])
		out = append(out, egressFrame{SwIfIndex: swIfIndex, Flags: flags, Payload: payload})
	}
	r.storeTail(tail)
	r.clearInterrupt()
	return out
}

// egressSignals drains the egress eventfd and reports the count.
func (f *fakePlugin) egressSignals() uint64 {
	var buf [8]byte
	n, err := unix.Read(f.egressEventFD, buf[:])
	if err != nil || n != 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(buf[:])
}

type egressFrame struct {
	SwIfIndex uint32 // or the table id of a routed inject
	Flags     uint16
	Payload   []byte
}

// corruptVersion rewrites the protocol version so attach must refuse.
func (f *fakePlugin) corruptVersion(v uint32) {
	binary.LittleEndian.PutUint32(f.region[8:], v)
}

func (f *fakePlugin) config() Config {
	return Config{ShmPath: f.shmPath, SocketPath: f.socketPath, PuntQueue: 8}
}

// Guard against silent drift between the Go view of the layout and the
// C structs: sizes are asserted in bng_punt_shared.h with
// _Static_assert, and asserted here against the same numbers.
func TestLayoutConstantsMatchTheHeader(t *testing.T) {
	if headerSize != 64 || ringHeaderSize != 64 {
		t.Fatal("header and ring header are one cache line each")
	}
	if puntDescSize != 32 || egressDescSize != 12 {
		t.Fatal("descriptor sizes changed without a protocol version bump")
	}
	var u64 uint64
	if unsafe.Alignof(u64) > 8 {
		t.Fatal("atomics in the region assume 8 byte alignment")
	}
	if atomic.LoadUint64(&u64) != 0 {
		t.Fatal("unreachable")
	}
}
