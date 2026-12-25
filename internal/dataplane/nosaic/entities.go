// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nosaic

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ApplyEntity holds every entity in the conformance double and programs
// the two it can: a VLAN circuit becomes a sub-interface, a session on
// one becomes a neighbour. An entity it cannot program is refused by
// name, never held as though it forwarded. Each is one call to the
// daemon, and none when nothing changed (rule 12).
func (d *Driver) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	switch typeName {
	case "attachment_circuit":
		if err := d.applyCircuit(id, e.GetAttachmentCircuit()); err != nil {
			return err
		}
	case "ipoe_session":
		if err := d.applySession(id, e.GetIpoeSession()); err != nil {
			return err
		}
	case "core_interface":
		// Its addresses are what a circuit's subscribers ARP for.
		var addrs []netip.Addr
		for _, s := range e.GetCoreInterface().GetIpv4Addresses() {
			if p, err := netip.ParsePrefix(s); err == nil {
				addrs = append(addrs, p.Addr())
			}
		}
		d.held.Lock()
		d.coreIfs[id] = addrs
		d.held.Unlock()
	case "srg":
		d.held.Lock()
		d.srgs[id] = e.GetSrg()
		d.held.Unlock()
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *Driver) DeleteEntity(typeName, id string) error {
	switch typeName {
	case "attachment_circuit":
		d.held.Lock()
		c := d.circuits[id]
		d.held.Unlock()
		if c != nil {
			if err := d.call('s', d.ports[c.port], tags(c.outer, c.ingressInner())); err != nil {
				return fmt.Errorf("nosaic dataplane: attachment_circuit %s: %w", id, err)
			}
			d.held.Lock()
			delete(d.circuits, id)
			d.held.Unlock()
		}
	case "ipoe_session":
		d.held.Lock()
		have, ok := d.sessions[id]
		d.held.Unlock()
		if ok {
			if err := d.call('n', have.ifce, have.wire()[:8]); err != nil {
				return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
			}
			d.held.Lock()
			delete(d.sessions, id)
			d.held.Unlock()
		}
	case "core_interface":
		d.held.Lock()
		delete(d.coreIfs, id)
		d.held.Unlock()
	case "srg":
		d.held.Lock()
		delete(d.srgs, id)
		d.held.Unlock()
	}
	return d.Mock.DeleteEntity(typeName, id)
}

// ingressInner is the inner tag the circuit's sub-interface admits: 0,
// the daemon's "any", for a circuit that takes any inner tag.
func (c *circuit) ingressInner() uint16 {
	if c.innerAny {
		return 0
	}
	return c.inner
}

func tags(outer, inner uint16) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint16(b[0:], outer)
	binary.BigEndian.PutUint16(b[2:], inner)
	return b
}

// applyCircuit makes the circuit's sub-interface. A circuit of a
// transport this driver does not carry is held and not programmed; its
// sessions are refused when they arrive.
func (d *Driver) applyCircuit(id string, ac *upv1.AttachmentCircuit) error {
	v := vlanOf(ac)
	if v == nil {
		return nil
	}
	ifce, ok := d.ports[v.GetPort()]
	if !ok {
		return fmt.Errorf("nosaic dataplane: attachment_circuit %s: no port named %q on this UP", id, v.GetPort())
	}
	c := &circuit{port: v.GetPort(), outer: uint16(v.GetOuterVlan()), inner: uint16(v.GetInnerVlan()),
		innerAny: v.GetInnerVlanAny(), gateway: ac.GetUnnumberedCoreInterfaceId()}
	if c.outer == 0 || (!c.innerAny && c.inner == 0) {
		return fmt.Errorf("nosaic dataplane: attachment_circuit %s: only a circuit with an outer VLAN and an inner one, or any inner, is programmed", id)
	}
	d.held.Lock()
	have := d.circuits[id]
	d.held.Unlock()
	if have != nil && *have == *c {
		return nil
	}
	if have != nil && (have.port != c.port || have.outer != c.outer || have.ingressInner() != c.ingressInner()) {
		if err := d.call('s', d.ports[have.port], tags(have.outer, have.ingressInner())); err != nil {
			return fmt.Errorf("nosaic dataplane: attachment_circuit %s: %w", id, err)
		}
	}
	if err := d.call('S', ifce, tags(c.outer, c.ingressInner())); err != nil {
		return fmt.Errorf("nosaic dataplane: attachment_circuit %s: %w", id, err)
	}
	d.held.Lock()
	d.circuits[id] = c
	d.held.Unlock()
	return nil
}

// applySession makes or moves the session's neighbour. An add that
// names an address the daemon already holds is its new shape in that one
// call, so a session whose MAC or tag changed is never unrouted between
// a delete and an add.
func (d *Driver) applySession(id string, s *upv1.IpoeSession) error {
	want, err := d.neighbourOf(id, s)
	if err != nil {
		return err
	}
	d.held.Lock()
	have, ok := d.sessions[id]
	d.held.Unlock()
	if ok && have.equal(want) {
		return nil
	}
	if ok && have.ip != want.ip {
		if err := d.call('n', have.ifce, have.wire()[:8]); err != nil {
			return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
		}
	}
	if err := d.call('N', want.ifce, want.wire()); err != nil {
		return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
	}
	d.held.Lock()
	d.sessions[id] = want
	d.held.Unlock()
	d.log.Info("nosaic dataplane programmed a subscriber", "session", id,
		"outer_vlan", want.outer, "inner_vlan", want.inner, "address", want.ip)
	return nil
}

// vlanOf is a circuit's port and tags whichever way the contract says
// them: a VlanTransport, or a Handover on a port with up to two tags.
// Nil for a transport this driver does not carry.
func vlanOf(ac *upv1.AttachmentCircuit) *upv1.VlanTransport {
	if v := ac.GetVlan(); v != nil {
		return v
	}
	h := ac.GetHandover()
	if h.GetPort() == "" || len(h.GetStack()) > 2 {
		return nil
	}
	v := &upv1.VlanTransport{Port: h.GetPort()}
	for i, tag := range h.GetStack() {
		if i == 0 {
			v.OuterVlan = tag.GetVid()
		} else {
			v.InnerVlan, v.InnerVlanAny = tag.GetVid(), tag.GetAny()
		}
	}
	return v
}

// arrivalOf is the port and tags a frame's arrival names, in either of
// the two shapes a port's arrival takes (cpri.proto CircuitRef).
func arrivalOf(ref *cpriv1.CircuitRef) (role string, outer, inner uint16, ok bool) {
	if v := ref.GetVlan(); v != nil {
		return v.GetPort(), uint16(v.GetOuterVlan()), uint16(v.GetInnerVlan()), true
	}
	h := ref.GetHandover()
	if h.GetPort() == "" {
		return "", 0, 0, false
	}
	tags := h.GetTags()
	if len(tags) > 0 {
		outer = uint16(tags[0].GetVid())
	}
	if len(tags) > 1 {
		inner = uint16(tags[1].GetVid())
	}
	return h.GetPort(), outer, inner, true
}

// neighbourOf is what the daemon is asked to hold for a session. On a
// circuit that takes any inner tag, the tag is the session's: the one its
// DHCP exchange arrived with, which the CP learned and sent back.
func (d *Driver) neighbourOf(id string, s *upv1.IpoeSession) (neighbour, error) {
	refuse := func(why string) (neighbour, error) {
		return neighbour{}, fmt.Errorf("nosaic dataplane: ipoe_session %s: %s", id, why)
	}
	d.held.Lock()
	c := d.circuits[s.GetAcId()]
	d.held.Unlock()
	if c == nil {
		return refuse(fmt.Sprintf("attachment_circuit %q is not a VLAN circuit programmed here", s.GetAcId()))
	}
	inner := c.inner
	if c.innerAny {
		inner = uint16(s.GetInnerVlan())
	}
	if inner == 0 {
		return refuse("no inner VLAN: the circuit takes any and the session names none")
	}
	ip, err := netip.ParseAddr(s.GetAddressing().GetIpv4Address())
	if err != nil || !ip.Is4() {
		return refuse(fmt.Sprintf("no IPv4 address to program (%q)", s.GetAddressing().GetIpv4Address()))
	}
	mac, err := net.ParseMAC(s.GetClientMac())
	if err != nil || len(mac) != 6 {
		return refuse(fmt.Sprintf("client_mac %q", s.GetClientMac()))
	}
	return neighbour{ifce: d.ports[c.port], outer: c.outer, inner: inner, ip: ip, mac: mac}, nil
}

// wire is the neighbour as the daemon's add carries it; the first eight
// bytes are its remove.
func (n neighbour) wire() []byte {
	b := tags(n.outer, n.inner)
	ip := n.ip.As4()
	b = append(b, ip[:]...)
	return append(b, n.mac...)
}

// Inject frames a CP payload for its circuit and hands it to the daemon
// to send as built. The source MAC is left zero: the daemon writes the
// port's own.
func (d *Driver) Inject(frame *cpriv1.CpFrame) error {
	ref := frame.GetCircuit()
	if ref == nil {
		return errors.New("nosaic dataplane: only a circuit inject is carried")
	}
	role, outer, inner, arrived := arrivalOf(ref)
	if !arrived {
		d.held.Lock()
		c := d.circuits[ref.GetAcId()]
		d.held.Unlock()
		if c == nil {
			return fmt.Errorf("nosaic dataplane: unknown circuit %q", ref.GetAcId())
		}
		if c.innerAny {
			return fmt.Errorf("nosaic dataplane: circuit %q takes any inner VLAN and the frame names no arrival", ref.GetAcId())
		}
		role, outer, inner = c.port, c.outer, c.inner
	}
	ifce, ok := d.ports[role]
	if !ok {
		return fmt.Errorf("nosaic dataplane: no port named %q on this UP", role)
	}
	eth, err := buildEthernet(frame.GetClientMac(), outer, inner, frame.GetPayload())
	if err != nil {
		return fmt.Errorf("nosaic dataplane: %w", err)
	}
	return d.send(ifce, eth)
}

// buildEthernet puts an IPv4 payload behind an Ethernet header and the
// circuit's tags. The destination is the client's MAC, or broadcast
// when the IP destination is (the CpFrame rule, cpri.proto).
func buildEthernet(clientMAC string, outer, inner uint16, payload []byte) ([]byte, error) {
	if len(payload) < 20 || payload[0]>>4 != 4 {
		return nil, errors.New("inject payload is not IPv4")
	}
	dst := net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if !(payload[16] == 0xff && payload[17] == 0xff && payload[18] == 0xff && payload[19] == 0xff) {
		mac, err := net.ParseMAC(clientMAC)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("inject client_mac %q", clientMAC)
		}
		dst = mac
	}
	eth := make([]byte, 0, 22+len(payload))
	eth = append(eth, dst...)
	eth = append(eth, 0, 0, 0, 0, 0, 0)
	for _, vid := range []uint16{outer, inner} {
		if vid != 0 {
			eth = append(eth, 0x81, 0x00, byte(vid>>8), byte(vid))
		}
	}
	eth = append(eth, 0x08, 0x00)
	return append(eth, payload...), nil
}
