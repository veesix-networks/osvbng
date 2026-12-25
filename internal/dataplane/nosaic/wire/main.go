// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command wire stands in for NOSaic's daemon with a kernel interface
// where the chip would be: ARP and DHCP arriving on the interface are
// trapped to the application socket, a frame to send is written to the
// interface, and a sub-interface or neighbour add is printed. It lets a
// real DHCP client drive the real CP through the driver with no switch
// powered on. A proof of concept's test aid.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const nameLen = 16

func main() {
	sock := flag.String("socket", "/tmp/nosd-app.sock", "application socket to serve")
	ifce := flag.String("interface", "", "kernel interface standing in for the port")
	name := flag.String("name", "swp1", "the daemon interface name the driver uses")
	flag.Parse()

	nic, err := net.InterfaceByName(*ifce)
	if err != nil {
		log.Fatal(err)
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		log.Fatal(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: nic.Index}); err != nil {
		log.Fatal(err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_AUXDATA, 1); err != nil {
		log.Fatal(err)
	}

	os.Remove(*sock)
	ln, err := net.Listen("unixpacket", *sock)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("serving %s, %s as %s (%s)", *sock, *ifce, *name, nic.HardwareAddr)
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		log.Print("driver connected")
		stop := make(chan struct{})
		go punts(fd, conn, *name, stop)
		serve(fd, conn, nic.HardwareAddr)
		close(stop)
		log.Print("driver gone")
	}
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// punts hands ARP, and DHCP for the server port, to the driver, tags
// intact, as the chip's traps do.
func punts(fd int, conn net.Conn, name string, stop chan struct{}) {
	raw := make([]byte, 4096)
	oob := make([]byte, 128)
	for {
		rn, oobn, _, _, err := unix.Recvmsg(fd, raw, oob, 0)
		select {
		case <-stop:
			return
		default:
		}
		if err != nil || rn < 14 {
			continue
		}
		buf, n := untagged(raw[:rn], oob[:oobn])
		at := 12
		for i := 0; i < 2 && n >= at+6; i++ {
			if et := binary.BigEndian.Uint16(buf[at:]); et != 0x8100 && et != 0x88a8 {
				break
			}
			at += 4
		}
		switch et := binary.BigEndian.Uint16(buf[at:]); {
		case et == 0x0806 && n >= at+2+28:
		case et == 0x0800 && n >= at+2+28 && buf[at+2+9] == 17:
			udp := at + 2 + int(buf[at+2]&0x0f)*4
			if n < udp+4 || binary.BigEndian.Uint16(buf[udp+2:]) != 67 {
				continue
			}
		default:
			continue
		}
		m := make([]byte, 1+nameLen, 1+nameLen+n)
		m[0] = 'p'
		copy(m[1:], name)
		conn.Write(append(m, buf[:n]...))
		log.Printf("trapped %d bytes", n)
	}
}

// untagged puts back the outer VLAN tag the kernel's receive path took
// out of the frame before the packet socket saw it: it is in the
// socket's auxiliary data (packet(7), PACKET_AUXDATA), which is where
// tcpdump finds it too.
func untagged(frame, oob []byte) ([]byte, int) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return frame, len(frame)
	}
	for _, m := range msgs {
		if m.Header.Level != unix.SOL_PACKET || m.Header.Type != unix.PACKET_AUXDATA || len(m.Data) < 20 {
			continue
		}
		status := binary.NativeEndian.Uint32(m.Data[0:])
		if status&unix.TP_STATUS_VLAN_VALID == 0 {
			continue
		}
		tci := binary.NativeEndian.Uint16(m.Data[16:])
		tpid := uint16(0x8100)
		if status&unix.TP_STATUS_VLAN_TPID_VALID != 0 {
			tpid = binary.NativeEndian.Uint16(m.Data[18:])
		}
		out := make([]byte, 0, len(frame)+4)
		out = append(out, frame[:12]...)
		out = binary.BigEndian.AppendUint16(out, tpid)
		out = binary.BigEndian.AppendUint16(out, tci)
		out = append(out, frame[12:]...)
		return out, len(out)
	}
	return frame, len(frame)
}

func serve(fd int, conn net.Conn, mac net.HardwareAddr) {
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		if n < 1+nameLen {
			continue
		}
		op, rest := buf[0], buf[1+nameLen:n]
		ifce := strings.TrimRight(string(buf[1:1+nameLen]), "\x00")
		switch op {
		case 'I':
			if len(rest) >= 12 && string(rest[6:12]) == "\x00\x00\x00\x00\x00\x00" {
				copy(rest[6:12], mac)
			}
			if _, err := unix.Write(fd, rest); err != nil {
				log.Printf("inject: %v", err)
			}
			log.Printf("sent %d bytes on %s", len(rest), ifce)
			continue
		case 'Q':
			q := make([]byte, 1+nameLen, 1+nameLen+7)
			q[0] = 'q'
			copy(q[1:], ifce)
			conn.Write(append(append(q, mac...), 1))
			continue
		case 'S', 's':
			if len(rest) >= 4 {
				inner := fmt.Sprint(binary.BigEndian.Uint16(rest[2:]))
				if inner == "0" {
					inner = "any"
				}
				log.Printf("SUBIF %c %s outer %d inner %s", op, ifce, binary.BigEndian.Uint16(rest[0:]), inner)
			}
		case 'N':
			if len(rest) >= 14 {
				log.Printf("NEIGH N %s outer %d inner %d address %s mac %s", ifce,
					binary.BigEndian.Uint16(rest[0:]), binary.BigEndian.Uint16(rest[2:]),
					net.IP(rest[4:8]), net.HardwareAddr(rest[8:14]))
			}
		case 'n':
			if len(rest) >= 8 {
				log.Printf("NEIGH n %s address %s", ifce, net.IP(rest[4:8]))
			}
		default:
			log.Printf("request %c %s % x", op, ifce, rest)
		}
		conn.Write([]byte{'r', op, 0, 0, 0, 0})
	}
}
