// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// The receive buffer of a port whose flow control is off (ADR 0115's
// amendment, context/research/port-flow-control.md, PFC-6). A
// ConnectX port holds what it has received and not yet handed to the
// host in a buffer of its own, 262,016 bytes on a ConnectX-5. The
// card sizes it by the pause setting: all of it while the port sends
// pause frames, 20,352 bytes the moment they are turned off, which
// is about five microseconds of 30 Gb/s. The card waits on the host
// for PCIe credits a few per cent of the time under load, and with
// the small buffer each longer wait is frames discarded at the port
// (rx_discards_phy), on a box whose workers and queues had room:
// measured 2026-12-20 as the soak of tests/66-load-mlx5 losing a few
// hundred frames once or twice in half an hour, and as millions lost
// in minutes at 38 Gb/s against none with the buffer whole (osvbng
// #842). So a port taken with flow control off is given the whole
// buffer back, over DCB netlink on its kernel interface, which is
// where a ConnectX port's buffer is set even while DPDK holds it.

// ErrNoPortBuffer is an interface whose driver has no receive buffer
// to read or set (anything but mlx5 today): there is nothing to keep.
var ErrNoPortBuffer = errors.New("the interface has no port buffer setting")

// rtnetlink's DCB family (linux/rtnetlink.h, linux/dcbnl.h).
const (
	rtmGetDCB = 78
	rtmSetDCB = 79

	dcbCmdIEEESet = 20
	dcbCmdIEEEGet = 21

	dcbAttrIfname = 1
	dcbAttrIEEE   = 13

	dcbAttrIEEEPFC   = 2
	dcbAttrDCBBuffer = 10

	dcbBuffers    = 8
	dcbPriorities = 8
	// struct dcbnl_buffer: prio2buffer[8], buffer_size[8], total_size.
	dcbBufferLen = dcbPriorities + 4*dcbBuffers + 4
)

// portBuffer is struct dcbnl_buffer: the buffer each priority's
// frames are held in, each buffer's size in bytes, and the size of
// the port's whole receive buffer.
type portBuffer struct {
	prio2buffer [dcbPriorities]uint8
	size        [dcbBuffers]uint32
	total       uint32
}

// dcbExchange sends one DCB request and returns its one reply, less
// the netlink header, in the caller's network namespace; a variable
// so a test proves the steps without a NIC.
var dcbExchange = func(msgType int, payload []byte) ([]byte, error) {
	req := nl.NewNetlinkRequest(msgType, 0)
	req.AddRawData(payload)
	msgs, err := req.Execute(unix.NETLINK_ROUTE, 0)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 { // covskip: the kernel answers every DCB request it does not refuse with one message
		return nil, errors.New("no reply")
	}
	return msgs[0], nil
}

// nlAttr is one netlink attribute, padded to four bytes.
func nlAttr(typ uint16, data []byte) []byte {
	b := make([]byte, 4, 4+len(data)+3)
	binary.NativeEndian.PutUint16(b[0:], uint16(4+len(data)))
	binary.NativeEndian.PutUint16(b[2:], typ)
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// nlAttrs splits a run of netlink attributes by type, the nested and
// byte order flags masked off. A truncated attribute ends the run.
func nlAttrs(b []byte) map[uint16][]byte {
	out := map[uint16][]byte{}
	for len(b) >= 4 {
		n := int(binary.NativeEndian.Uint16(b[0:]))
		if n < 4 || n > len(b) {
			break
		}
		out[binary.NativeEndian.Uint16(b[2:])&nl.NLA_TYPE_MASK] = b[4:n]
		b = b[min(len(b), (n+3)&^3):]
	}
	return out
}

// dcbRequest is struct dcbmsg, the interface's name and what follows.
func dcbRequest(cmd uint8, ifname string, rest []byte) []byte {
	b := []byte{unix.AF_UNSPEC, cmd, 0, 0}
	b = append(b, nlAttr(dcbAttrIfname, append([]byte(ifname), 0))...)
	return append(b, rest...)
}

// dcbIEEE is the reply's IEEE attribute. A driver with no DCB at all
// refuses the request with EOPNOTSUPP.
func dcbIEEE(msgType int, payload []byte) ([]byte, error) {
	reply, err := dcbExchange(msgType, payload)
	if err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			return nil, ErrNoPortBuffer
		}
		return nil, err
	}
	if len(reply) < 4 {
		return nil, errors.New("a short reply")
	}
	return nlAttrs(reply[4:])[dcbAttrIEEE], nil
}

// readPortBuffer is the interface's receive buffers and the
// priorities it has priority flow control on, one bit each.
func readPortBuffer(ifname string) (portBuffer, uint8, error) {
	var buf portBuffer
	ieee, err := dcbIEEE(rtmGetDCB, dcbRequest(dcbCmdIEEEGet, ifname, nil))
	if err != nil {
		if errors.Is(err, ErrNoPortBuffer) {
			return buf, 0, err
		}
		return buf, 0, fmt.Errorf("interface %s: reading its receive buffer: %w", ifname, err)
	}
	attrs := nlAttrs(ieee)
	raw := attrs[dcbAttrDCBBuffer]
	if len(raw) < dcbBufferLen {
		// A driver with DCB and no buffers of its own to size.
		return buf, 0, ErrNoPortBuffer
	}
	copy(buf.prio2buffer[:], raw)
	for i := range buf.size {
		buf.size[i] = binary.NativeEndian.Uint32(raw[dcbPriorities+4*i:])
	}
	buf.total = binary.NativeEndian.Uint32(raw[dcbPriorities+4*dcbBuffers:])
	var pfc uint8
	if p := attrs[dcbAttrIEEEPFC]; len(p) >= 2 {
		pfc = p[1] // struct ieee_pfc: pfc_cap, pfc_en
	}
	return buf, pfc, nil
}

// writePortBuffer sets the interface's receive buffers. The kernel
// answers a set with its status in the IEEE attribute, one byte.
func writePortBuffer(ifname string, buf portBuffer) error {
	raw := make([]byte, dcbBufferLen)
	copy(raw, buf.prio2buffer[:])
	for i, s := range buf.size {
		binary.NativeEndian.PutUint32(raw[dcbPriorities+4*i:], s)
	}
	binary.NativeEndian.PutUint32(raw[dcbPriorities+4*dcbBuffers:], buf.total)
	nested := nlAttr(dcbAttrIEEE|unix.NLA_F_NESTED, nlAttr(dcbAttrDCBBuffer, raw))
	status, err := dcbIEEE(rtmSetDCB, dcbRequest(dcbCmdIEEESet, ifname, nested))
	if err != nil {
		if errors.Is(err, ErrNoPortBuffer) {
			return err
		}
		return fmt.Errorf("interface %s: setting its receive buffer: %w", ifname, err)
	}
	if len(status) < 1 || status[0] != 0 {
		return fmt.Errorf("interface %s: setting its receive buffer: the driver refused it", ifname)
	}
	return nil
}

// KeepWholeReceiveBuffer gives the buffer every priority's frames are
// held in the whole of the port's receive buffer, and says what it
// was when it had less. A port an operator has laid out is left as it
// is: priority flow control on any priority, priorities spread over
// more than one buffer, or a second buffer with a size. One that
// holds the whole already is not written (rule 12). ErrNoPortBuffer
// is an interface without the setting; anything else names the
// interface.
func KeepWholeReceiveBuffer(ifname string) (was uint32, err error) {
	buf, pfc, err := readPortBuffer(ifname)
	if err != nil {
		return 0, err
	}
	if pfc != 0 {
		return 0, nil
	}
	own := buf.prio2buffer[0]
	for _, b := range buf.prio2buffer {
		if b != own {
			return 0, nil
		}
	}
	if int(own) >= len(buf.size) {
		return 0, nil
	}
	for i, s := range buf.size {
		if uint8(i) != own && s != 0 {
			return 0, nil
		}
	}
	if buf.size[own] >= buf.total {
		return 0, nil
	}
	was = buf.size[own]
	buf.size[own] = buf.total
	if err := writePortBuffer(ifname, buf); err != nil {
		return 0, err
	}
	return was, nil
}
