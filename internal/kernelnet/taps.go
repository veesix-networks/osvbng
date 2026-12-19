// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The kernel devices that mirror a dataplane's interfaces outlive the
// dataplane (ADR 0120): linux-cp makes each tap persistent, so a VPP
// that ends leaves the device, its addresses and the routes through it
// to the routing stack, and the next VPP opens it again by name. This
// file is what the driver needs of the kernel for that: a queue held on
// a tap so its carrier stays while no VPP is attached, the address a
// device already has, and the devices themselves, to remove the ones no
// interface stands behind any more.

// ifreq is the kernel's struct ifreq as TUNSETIFF and TUNSETQUEUE read
// it: the name and the flags (if_tun.h, tuntap.rst).
type ifreq struct {
	name  [unix.IFNAMSIZ]byte
	flags uint16
	_     [22]byte
}

// HoldTap opens one queue of the named tap and detaches it, and returns
// it for the caller to keep. A tap reports carrier while a queue is
// attached to it or held detached by an open file (the kernel's
// tun_chr_open, tun_attach and tun_detach: the queue count that drives
// netif_carrier), so the device stays up to the routing stack through
// a dataplane restart, and a detached queue is given no packet. Closing
// the file lets it go. The flags are the ones VPP's tap driver opens
// its own queues with; the kernel refuses a queue that differs.
func (k *Handle) HoldTap(name string) (io.Closer, error) {
	var f *os.File
	err := k.inNamespace(func() error {
		fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open /dev/net/tun: %w", err)
		}
		req := ifreq{flags: unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR | unix.IFF_MULTI_QUEUE}
		copy(req.name[:unix.IFNAMSIZ-1], name)
		if err := ioctl(fd, unix.TUNSETIFF, &req); err != nil {
			unix.Close(fd)
			return fmt.Errorf("tap %s: attach a queue: %w", name, err)
		}
		detach := ifreq{flags: unix.IFF_DETACH_QUEUE}
		if err := ioctl(fd, unix.TUNSETQUEUE, &detach); err != nil {
			unix.Close(fd)
			return fmt.Errorf("tap %s: detach the queue: %w", name, err)
		}
		f = os.NewFile(uintptr(fd), "tap:"+name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

func ioctl(fd int, req uint, arg *ifreq) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(unsafe.Pointer(arg))); errno != 0 {
		return errno
	}
	return nil
}

// LinkMAC is the named device's hardware address, and whether the
// device exists at all.
func (k *Handle) LinkMAC(name string) (net.HardwareAddr, bool, error) {
	l, err := k.h.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("link %s: %w", name, err)
	}
	return l.Attrs().HardwareAddr, true, nil
}

// ConfiguredAddresses lists the addresses someone put on the interface,
// as prefixes in their canonical form: the permanent ones, less the
// link-local address the kernel makes for itself. An address the
// kernel learned from a router advertisement is not permanent and is
// not listed. A device that outlived the dataplane holds the addresses
// of the life before, and this is what the mirror compares with what
// the interface is configured with now (DeleteAddress).
func (k *Handle) ConfiguredAddresses(ifname string) ([]string, error) {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("interface %s: %w", ifname, err)
	}
	addrs, err := dump(func() ([]netlink.Addr, error) { return k.h.AddrList(link, netlink.FAMILY_ALL) })
	if err != nil {
		return nil, fmt.Errorf("interface %s: addresses: %w", ifname, err)
	}
	var out []string
	for _, a := range addrs {
		if a.IPNet == nil || a.Flags&unix.IFA_F_PERMANENT == 0 || a.IP.IsLinkLocalUnicast() {
			continue
		}
		if p, err := netip.ParsePrefix(a.IPNet.String()); err == nil {
			out = append(out, p.String())
		}
	}
	return out, nil
}

// DeleteAddress takes an address off an interface; one that is not
// there is done.
func (k *Handle) DeleteAddress(ifname, cidr string) error {
	link, err := k.h.LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("interface %s: %w", ifname, err)
	}
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return fmt.Errorf("address %q: %w", cidr, err)
	}
	if err := k.h.AddrDel(link, addr); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
		return fmt.Errorf("interface %s: remove address %s: %w", ifname, cidr, err)
	}
	return nil
}

// MirrorDevices lists the devices in the namespace that are of the
// kinds linux-cp makes for a pair: a tap, and a VLAN device on one.
func (k *Handle) MirrorDevices() ([]string, error) {
	links, err := dump(k.h.LinkList)
	if err != nil {
		return nil, fmt.Errorf("link list: %w", err)
	}
	var out []string
	for _, l := range links {
		switch l.(type) {
		case *netlink.Tuntap, *netlink.Vlan:
			out = append(out, l.Attrs().Name)
		}
	}
	return out, nil
}

// DeleteLink removes the named device; one that is absent is done.
func (k *Handle) DeleteLink(name string) error {
	l, err := k.h.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("link %s: %w", name, err)
	}
	if err := k.h.LinkDel(l); err != nil {
		return fmt.Errorf("delete link %s: %w", name, err)
	}
	return nil
}
