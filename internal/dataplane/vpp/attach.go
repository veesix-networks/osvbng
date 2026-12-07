// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// attachment is a live mapping of the plugin's region plus the two
// wakeup fds that go with it.
type attachment struct {
	region []byte
	header header

	puntRings  []ring
	egressRing ring

	// VPP creates both eventfds and passes them over the socket, so a
	// restarted VPP hands out new ones and this attachment simply dies
	// rather than sharing a region with a dead peer.
	puntEvent   *os.File
	egressEvent *os.File

	shmFile *os.File
}

// attach performs the handshake bng_punt's docs describe: connect to
// the event socket, take the two eventfds it sends over SCM_RIGHTS, map
// the region and check that it is one we understand.
func attach(shmPath, socketPath string) (*attachment, error) {
	puntFD, egressFD, err := recvEventFDs(socketPath)
	if err != nil {
		return nil, err
	}

	a := &attachment{
		puntEvent:   os.NewFile(uintptr(puntFD), "bng_punt-punt-eventfd"),
		egressEvent: os.NewFile(uintptr(egressFD), "bng_punt-egress-eventfd"),
	}

	f, err := os.OpenFile(shmPath, os.O_RDWR, 0)
	if err != nil {
		a.Close()
		return nil, fmt.Errorf("open %s: %w", shmPath, err)
	}
	a.shmFile = f

	fi, err := f.Stat()
	if err != nil { // covskip: a file that just opened answers fstat
		a.Close()
		return nil, fmt.Errorf("stat %s: %w", shmPath, err)
	}

	region, err := unix.Mmap(int(f.Fd()), 0, int(fi.Size()),
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		a.Close()
		return nil, fmt.Errorf("mmap %s: %w", shmPath, err)
	}
	a.region = region

	h, err := parseHeader(region)
	if err != nil {
		a.Close()
		return nil, err
	}
	a.header = h

	for i := uint32(0); i < h.NPuntRings; i++ {
		a.puntRings = append(a.puntRings,
			ringAt(region, h.PuntRingOffset+i*h.PuntRingStride, h.PuntRingSize,
				puntDescSize))
	}
	a.egressRing = ringAt(region, h.EgressRingOffset, h.EgressRingSize,
		egressDescSize)

	return a, nil
}

func (a *attachment) Close() error {
	if a.region != nil {
		unix.Munmap(a.region)
		a.region = nil
	}
	for _, f := range []*os.File{a.puntEvent, a.egressEvent, a.shmFile} {
		if f != nil {
			f.Close()
		}
	}
	return nil
}

// identity names the VPP life this attachment belongs to: the mapped
// region's device and inode, which a restarted bng_punt replaces when
// it unlinks and recreates the file. It is the dataplane epoch key of
// ADR 0022 and is node-local by nature; it reaches the agent's mirror
// and nothing beyond it (rule 5).
func (a *attachment) identity() string {
	fi, err := a.shmFile.Stat()
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("shm:%d:%d", st.Dev, st.Ino)
	}
	return fmt.Sprintf("shm:%s:%d", fi.Name(), fi.ModTime().UnixNano()) // covskip: linux always hands out Stat_t
}

// regionAlive reports whether the mapped region is still the file at
// path: a restarted bng_punt unlinks and recreates it, so a changed
// identity means this attachment belongs to a previous VPP life.
func (a *attachment) regionAlive(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	mapped, err := a.shmFile.Stat()
	if err != nil {
		return false
	}
	return os.SameFile(fi, mapped)
}

// puntSlot returns the frame bytes for one descriptor, bounds-checked
// against the region: a descriptor is data from another process, so it
// is never trusted to point somewhere sane.
func (a *attachment) frameBytes(d puntDesc) ([]byte, error) {
	start := uint64(d.DataOffset)
	end := start + uint64(d.DataLength)
	if uint64(d.DataLength) > uint64(a.header.SlotSize) ||
		end > uint64(len(a.region)) {
		return nil, fmt.Errorf("descriptor points outside the region: "+
			"offset %d length %d", d.DataOffset, d.DataLength)
	}
	return a.region[start:end], nil
}

// recvEventFDs connects to the plugin's socket and reads the two file
// descriptors it sends.
func recvEventFDs(socketPath string) (puntFD, egressFD int, err error) {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return -1, -1, fmt.Errorf("dial %s: %w", socketPath, err)
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok { // covskip: a "unix" dial returns a UnixConn by contract
		return -1, -1, fmt.Errorf("%s is not a unix socket", socketPath)
	}

	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(2*4))
	_, oobn, _, _, err := unixConn.ReadMsgUnix(buf, oob)
	if err != nil {
		return -1, -1, fmt.Errorf("read eventfds: %w", err)
	}

	scms, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil { // covskip: the kernel writes well-formed control messages; a peer cannot send a malformed one
		return -1, -1, fmt.Errorf("parse control message: %w", err)
	}
	if len(scms) != 1 {
		return -1, -1, fmt.Errorf("expected 1 control message, got %d", len(scms))
	}
	fds, err := unix.ParseUnixRights(&scms[0])
	if err != nil { // covskip: only SCM_RIGHTS arrives on a socket that never asked for credentials
		return -1, -1, fmt.Errorf("parse fds: %w", err)
	}
	if len(fds) != 2 {
		// Anything else means the plugin is speaking a protocol this
		// driver does not know; leaking the fds would be worse.
		for _, fd := range fds {
			unix.Close(fd)
		}
		return -1, -1, fmt.Errorf("expected 2 eventfds, got %d", len(fds))
	}

	// The fds arrive with the sender's O_NONBLOCK, which is what lets
	// os.File hand them to the Go runtime poller instead of spinning.
	for _, fd := range fds {
		unix.CloseOnExec(fd)
	}
	return fds[0], fds[1], nil
}

// waitEvent blocks until the peer signals, returning the coalesced
// count. The fd is non-blocking, so this parks in the runtime poller.
func waitEvent(f *os.File) (uint64, error) {
	var buf [8]byte
	if _, err := f.Read(buf[:]); err != nil {
		return 0, err
	}
	return uint64(buf[0]) | uint64(buf[1])<<8 | uint64(buf[2])<<16 |
		uint64(buf[3])<<24 | uint64(buf[4])<<32 | uint64(buf[5])<<40 |
		uint64(buf[6])<<48 | uint64(buf[7])<<56, nil
}

func signalEvent(f *os.File) error {
	var buf [8]byte
	buf[0] = 1
	_, err := f.Write(buf[:])
	return err
}
