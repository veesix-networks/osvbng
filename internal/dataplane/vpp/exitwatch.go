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
//
// Both descriptors are waited on by the Go runtime's own poller, as a
// socket is: opened non-blocking and wrapped in an os.File, whose
// Close is what ends a wait. A poll(2) loop of the driver's own was
// here before, with an eventfd to wake it and a retry for a signal
// that interrupted it (osvbng #1012).

// processGone returns a channel that is closed when the process with
// the pid ends, read from a pidfd (pidfd_open(2): readable when the
// process terminates, whether or not it has been reaped, for a child
// and for a process this one did not start alike, so an adopted VPP is
// watched as a launched one is). Closing stop ends the watch. A pid
// that is already gone closes the channel at once.
func processGone(pid int, stop <-chan struct{}) (<-chan struct{}, error) {
	gone := make(chan struct{})
	pidfd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if noProcess(pid, err) {
		close(gone)
		return gone, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	f := os.NewFile(uintptr(pidfd), "pidfd")
	conn, err := f.SyscallConn()
	if err != nil { // covskip: a file just made from an open descriptor has its connection
		f.Close()
		return nil, fmt.Errorf("pidfd %d: %w", pid, err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
		case <-done:
		}
		f.Close()
	}()
	go func() {
		defer close(done)
		ended := false
		// Read waits for the descriptor to be readable and asks again;
		// a pidfd is never read, so the question is a poll that does
		// not wait. An error is the file closed by stop.
		_ = conn.Read(func(fd uintptr) bool {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			n, _ := unix.Poll(fds, 0)
			ended = n > 0
			return ended
		})
		if ended {
			close(gone)
		}
	}()
	return gone, nil
}

// noProcess reports whether pidfd_open's refusal says the pid names no
// process. ESRCH is the pid free. EINVAL, for a pid that is one, is a
// process being reaped: its task is already unhashed, so no thread
// group is led by the pid, and the number is still allocated, so the
// pid was found (pidfd_open(2) gives EINVAL for "pid is not valid").
// The window is the reaper's few microseconds and is met in practice:
// 2,904 of 20,000 children asked about while another goroutine reaped
// them (osvbng #1055, which the 1.2.2 cycle found as a dataplane taken
// for a running one straight after it had been waited for). A live
// thread that leads no group answers EINVAL too; the pids asked about
// here are processes, a VPP's own from its control ping or a child's.
// A pid that is no pid at all is the caller's error and stays one.
func noProcess(pid int, err error) bool {
	return errors.Is(err, unix.ESRCH) || pid > 0 && errors.Is(err, unix.EINVAL)
}

// processEnded reports whether the process with the pid has ended, as
// processGone would say it, asked of the kernel now.
func processEnded(pid int) bool {
	pidfd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return noProcess(pid, err)
	}
	defer unix.Close(pidfd)
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	n, _ := unix.Poll(fds, 0)
	return n > 0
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
	f := os.NewFile(uintptr(ifd), "inotify")
	done := make(chan struct{})
	go func() {
		select {
		case <-stop:
		case <-done:
		}
		f.Close()
	}()
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			// The events say something was made in the directory;
			// which is asked of the directory itself, so a name the
			// buffer split is not misread. An error is the file
			// closed by stop.
			if _, err := f.Read(buf); err != nil {
				return
			}
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				close(appeared)
				return
			}
		}
	}()
	return appeared, nil
}
