// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A dataplane's death and a launched dataplane's readiness are events
// the kernel has, and the driver takes them from it (osvbng CLAUDE.md
// rule 15; context research/dataplane-restart-without-interface-loss.md,
// DRI-3 and DRI-11). Before this the attachment learned of a dead VPP
// from a probe of its API socket on a three second deadline, 1.3 to
// 2.7 s after the kill on tests/25 and tests/12, and a launch looked
// for the API socket's file every 200 ms.

// processGone returns a channel that is closed when the process with
// the pid ends, read from a pidfd (pidfd_open(2): readable when the
// process terminates, whether or not it has been reaped, for a child
// and for a process this one did not start alike, so an adopted VPP is
// watched as a launched one is). Closing stop ends the watch. A pid
// that is already gone closes the channel at once.
func processGone(pid int, stop <-chan struct{}) (<-chan struct{}, error) {
	gone := make(chan struct{})
	pidfd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		close(gone)
		return gone, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil { // covskip: the kernel refuses an eventfd only for want of descriptors or memory
		unix.Close(pidfd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
			one := []byte{1, 0, 0, 0, 0, 0, 0, 0}
			_, _ = unix.Write(wake, one)
		case <-done:
		}
	}()
	go func() {
		defer unix.Close(pidfd)
		defer unix.Close(wake)
		defer close(done)
		fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}, {Fd: int32(wake), Events: unix.POLLIN}}
		for {
			_, err := unix.Poll(fds, -1)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err == nil && fds[0].Revents != 0 {
				close(gone)
			}
			return
		}
	}()
	return gone, nil
}

// fileAppears returns a channel that is closed when a file of the name
// exists in the directory, from an inotify watch on the directory
// (inotify(7): IN_CREATE for a socket bound there, IN_MOVED_TO for one
// renamed into place). The watch is set before the file is looked for,
// so one that appears between the two is not missed. Closing stop ends
// the watch.
func fileAppears(path string, stop <-chan struct{}) (<-chan struct{}, error) {
	appeared := make(chan struct{})
	dir, name := filepath.Dir(path), filepath.Base(path)
	ifd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil { // covskip: the kernel refuses an inotify instance only for want of descriptors, instances or memory
		return nil, fmt.Errorf("inotify: %w", err)
	}
	if _, err := unix.InotifyAddWatch(ifd, dir, unix.IN_CREATE|unix.IN_MOVED_TO); err != nil {
		unix.Close(ifd)
		return nil, fmt.Errorf("inotify watch %s: %w", dir, err)
	}
	if _, err := os.Stat(path); err == nil {
		unix.Close(ifd)
		close(appeared)
		return appeared, nil
	}
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil { // covskip: the kernel refuses an eventfd only for want of descriptors or memory
		unix.Close(ifd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
			one := []byte{1, 0, 0, 0, 0, 0, 0, 0}
			_, _ = unix.Write(wake, one)
		case <-done:
		}
	}()
	go func() {
		defer unix.Close(ifd)
		defer unix.Close(wake)
		defer close(done)
		fds := []unix.PollFd{{Fd: int32(ifd), Events: unix.POLLIN}, {Fd: int32(wake), Events: unix.POLLIN}}
		buf := make([]byte, 4096)
		for {
			_, err := unix.Poll(fds, -1)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || fds[1].Revents != 0 {
				return
			}
			// The events say something was made in the directory;
			// which is asked of the directory itself, so a name the
			// buffer split is not misread.
			_, _ = unix.Read(ifd, buf)
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				close(appeared)
				return
			}
		}
	}()
	return appeared, nil
}
