// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nosaic

import (
	"net"
	"strings"
	"sync"
)

// Fake stands in for NOSaic's daemon on the subscriber socket: it
// answers every request with success, records what it was asked, and
// lets a test punt a frame. It speaks the same wire format as
// appio.c, so the driver is proven against the protocol before a
// chip is involved.
type Fake struct {
	ln net.Listener

	mu       sync.Mutex
	conn     net.Conn
	Requests []Request
	// Seen is signalled once for every request recorded.
	Seen chan Request
}

// FakeMAC is the MAC the fake gives for every port.
var FakeMAC = []byte{0x02, 0xaa, 0, 0, 0, 0x01}

// Request is one message the driver sent: its op, the interface it
// names and what followed the name.
type Request struct {
	Op   byte
	Ifce string
	Rest []byte
}

// NewFake listens on path until Close.
func NewFake(path string) (*Fake, error) {
	ln, err := net.Listen("unixpacket", path)
	if err != nil {
		return nil, err
	}
	f := &Fake{ln: ln, Seen: make(chan Request, 64)}
	go f.accept()
	return f, nil
}

func (f *Fake) Close() { f.ln.Close() }

func (f *Fake) accept() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conn = conn
		f.mu.Unlock()
		f.serve(conn)
	}
}

func (f *Fake) serve(conn net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		if n < 1+nameLen {
			continue
		}
		r := Request{Op: buf[0], Ifce: strings.TrimRight(string(buf[1:1+nameLen]), "\x00"),
			Rest: append([]byte(nil), buf[1+nameLen:n]...)}
		f.mu.Lock()
		f.Requests = append(f.Requests, r)
		f.mu.Unlock()
		switch r.Op {
		case 'I':
		case 'Q':
			conn.Write(append(message('q', r.Ifce, FakeMAC), 1))
		default:
			conn.Write([]byte{'r', r.Op, 0, 0, 0, 0})
		}
		f.Seen <- r
	}
}

// Punt sends a frame to the driver as arriving on ifce.
func (f *Fake) Punt(ifce string, frame []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.conn.Write(message('p', ifce, frame))
	return err
}
