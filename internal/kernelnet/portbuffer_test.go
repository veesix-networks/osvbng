// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// dcbPort stands in for a driver's DCB side: what a get answers and
// every buffer a set wrote.
type dcbPort struct {
	t      *testing.T
	buf    portBuffer
	pfc    uint8
	noBuf  bool
	getErr error
	setErr error
	status byte
	writes []portBuffer
}

func (p *dcbPort) install() {
	saved := dcbExchange
	p.t.Cleanup(func() { dcbExchange = saved })
	dcbExchange = func(msgType int, payload []byte) ([]byte, error) {
		if len(payload) < 4 || payload[0] != unix.AF_UNSPEC {
			p.t.Fatalf("request % x", payload)
		}
		attrs := nlAttrs(payload[4:])
		if name := string(bytes.TrimRight(attrs[dcbAttrIfname], "\x00")); name != "ens1f0np0" {
			p.t.Fatalf("interface %q", name)
		}
		reply := []byte{unix.AF_UNSPEC, payload[1], 0, 0}
		switch {
		case msgType == rtmGetDCB && payload[1] == dcbCmdIEEEGet:
			if p.getErr != nil {
				return nil, p.getErr
			}
			pfc := make([]byte, 136) // struct ieee_pfc
			pfc[0], pfc[1] = 8, p.pfc
			ieee := nlAttr(dcbAttrIEEEPFC, pfc)
			if !p.noBuf {
				ieee = append(ieee, nlAttr(dcbAttrDCBBuffer, encodeBuffer(p.buf))...)
			}
			return append(reply, nlAttr(dcbAttrIEEE|unix.NLA_F_NESTED, ieee)...), nil
		case msgType == rtmSetDCB && payload[1] == dcbCmdIEEESet:
			if p.setErr != nil {
				return nil, p.setErr
			}
			raw := nlAttrs(attrs[dcbAttrIEEE])[dcbAttrDCBBuffer]
			if len(raw) != dcbBufferLen {
				p.t.Fatalf("set carried a buffer of %d bytes", len(raw))
			}
			var b portBuffer
			copy(b.prio2buffer[:], raw)
			for i := range b.size {
				b.size[i] = binary.NativeEndian.Uint32(raw[dcbPriorities+4*i:])
			}
			b.total = binary.NativeEndian.Uint32(raw[dcbPriorities+4*dcbBuffers:])
			p.writes = append(p.writes, b)
			if p.status == 0 {
				p.buf = b
			}
			return append(reply, nlAttr(dcbAttrIEEE, []byte{p.status})...), nil
		}
		p.t.Fatalf("message type %d command %d", msgType, payload[1])
		return nil, nil
	}
}

func encodeBuffer(b portBuffer) []byte {
	raw := make([]byte, dcbBufferLen)
	copy(raw, b.prio2buffer[:])
	for i, s := range b.size {
		binary.NativeEndian.PutUint32(raw[dcbPriorities+4*i:], s)
	}
	binary.NativeEndian.PutUint32(raw[dcbPriorities+4*dcbBuffers:], b.total)
	return raw
}

// PFC-6 (ADR 0115's amendment, osvbng #842): the buffer a ConnectX
// card leaves a port with pause off, 20,352 of 262,016 bytes, is set
// to the whole; one that holds the whole is not written; and a port
// an operator has laid out is left as it is.
func TestKeepWholeReceiveBuffer(t *testing.T) {
	short := portBuffer{total: 262016}
	short.size[0] = 20352
	p := &dcbPort{t: t, buf: short}
	p.install()

	was, err := KeepWholeReceiveBuffer("ens1f0np0")
	if err != nil || was != 20352 || len(p.writes) != 1 || p.writes[0].size[0] != 262016 || p.writes[0].size[1] != 0 {
		t.Fatalf("a short buffer: was %d, %v, wrote %+v", was, err, p.writes)
	}
	if was, err := KeepWholeReceiveBuffer("ens1f0np0"); err != nil || was != 0 || len(p.writes) != 1 {
		t.Fatalf("whole already and written again: was %d, %v, %+v", was, err, p.writes)
	}

	// Every priority in a buffer other than the first: that one grows.
	p.buf = portBuffer{total: 262016}
	for i := range p.buf.prio2buffer {
		p.buf.prio2buffer[i] = 2
	}
	p.buf.size[2] = 20352
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); err != nil || len(p.writes) != 2 || p.writes[1].size[2] != 262016 || p.writes[1].prio2buffer[7] != 2 {
		t.Fatalf("the priorities' own buffer: %v, %+v", err, p.writes)
	}

	// An operator's layout is the operator's.
	left := func(name string, change func(*dcbPort)) {
		t.Helper()
		p.buf, p.pfc = short, 0
		change(p)
		before := len(p.writes)
		if was, err := KeepWholeReceiveBuffer("ens1f0np0"); err != nil || was != 0 || len(p.writes) != before {
			t.Fatalf("%s: was %d, %v, wrote %+v", name, was, err, p.writes[before:])
		}
	}
	left("priority flow control on a priority", func(p *dcbPort) { p.pfc = 0x08 })
	left("priorities over two buffers", func(p *dcbPort) { p.buf.prio2buffer[3] = 1 })
	left("a second buffer with a size", func(p *dcbPort) { p.buf.size[1] = 4096 })
	left("a buffer the port does not have", func(p *dcbPort) {
		for i := range p.buf.prio2buffer {
			p.buf.prio2buffer[i] = 9
		}
	})
	p.pfc = 0
}

// An interface without the setting is ErrNoPortBuffer, whichever way
// its driver says so; anything else names the interface.
func TestReceiveBufferThatCannotBeKept(t *testing.T) {
	short := portBuffer{total: 262016}
	short.size[0] = 20352
	p := &dcbPort{t: t, buf: short}
	p.install()

	// No DCB at all (a veth, an Intel port's kernel interface).
	p.getErr = unix.EOPNOTSUPP
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); !errors.Is(err, ErrNoPortBuffer) {
		t.Fatalf("no DCB: %v", err)
	}
	// DCB and no buffers of its own.
	p.getErr, p.noBuf = nil, true
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); !errors.Is(err, ErrNoPortBuffer) {
		t.Fatalf("no buffer attribute: %v", err)
	}
	p.noBuf = false
	// The read refused.
	p.getErr = unix.ENODEV
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); err == nil || !strings.Contains(err.Error(), "interface ens1f0np0: reading its receive buffer") {
		t.Fatalf("a failed read: %v", err)
	}
	p.getErr = nil
	// The set refused by the kernel, by its driver, and unsupported.
	p.setErr = unix.EPERM
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); err == nil || !strings.Contains(err.Error(), "interface ens1f0np0: setting its receive buffer") {
		t.Fatalf("a failed set: %v", err)
	}
	p.setErr = unix.EOPNOTSUPP
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); !errors.Is(err, ErrNoPortBuffer) {
		t.Fatalf("a set the driver does not have: %v", err)
	}
	p.setErr, p.status = nil, 0xea
	if _, err := KeepWholeReceiveBuffer("ens1f0np0"); err == nil || !strings.Contains(err.Error(), "the driver refused it") {
		t.Fatalf("a set the driver refused: %v", err)
	}
}

// The request as it goes to the kernel, and a reply too short to be
// one: the loopback has no DCB, so the kernel's own answer is read
// through the real exchange.
func TestDCBOnTheWire(t *testing.T) {
	if _, _, err := readPortBuffer("lo"); !errors.Is(err, ErrNoPortBuffer) {
		t.Fatalf("the loopback: %v", err)
	}
	req := dcbRequest(dcbCmdIEEEGet, "lo", nil)
	want := []byte{0, dcbCmdIEEEGet, 0, 0, 7, 0, dcbAttrIfname, 0, 'l', 'o', 0, 0}
	if !bytes.Equal(req, want) {
		t.Fatalf("request % x, want % x", req, want)
	}
	if got := nlAttrs([]byte{5, 0, 1, 0, 7, 0, 0, 0, 9, 0, 2, 0}); len(got) != 1 || !bytes.Equal(got[1], []byte{7}) {
		t.Fatalf("a truncated attribute: %v", got)
	}
	saved := dcbExchange
	defer func() { dcbExchange = saved }()
	dcbExchange = func(int, []byte) ([]byte, error) { return []byte{0}, nil }
	if _, _, err := readPortBuffer("lo"); err == nil || !strings.Contains(err.Error(), "a short reply") {
		t.Fatalf("a short reply: %v", err)
	}
}
