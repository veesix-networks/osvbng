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
// the one it can: an IpoeSession with an IPv4 address on a VLAN circuit
// of a port this UP names. A session it cannot program is refused by
// name, never held as though it forwarded.
func (d *Driver) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	switch typeName {
	case "attachment_circuit":
		if v := vlanOf(e.GetAttachmentCircuit()); v != nil {
			if _, ok := d.ports[v.GetPort()]; !ok {
				return fmt.Errorf("nosaic dataplane: attachment_circuit %s: no port named %q on this UP", id, v.GetPort())
			}
			d.held.Lock()
			d.circuits[id] = v
			d.held.Unlock()
		}
	case "ipoe_session":
		want, err := d.subscriberOf(id, e.GetIpoeSession())
		if err != nil {
			return err
		}
		d.held.Lock()
		have, ok := d.installed[id]
		d.held.Unlock()
		if ok && have.equal(want) {
			break
		}
		if ok {
			if err := d.call('D', have.ifce, have.wire()); err != nil {
				return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
			}
		}
		if err := d.call('A', want.ifce, want.wire()); err != nil {
			return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
		}
		d.held.Lock()
		d.installed[id] = want
		d.held.Unlock()
		d.log.Info("nosaic dataplane installed a subscriber", "session", id,
			"outer_vlan", want.outer, "inner_vlan", want.inner, "address", want.ip)
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *Driver) DeleteEntity(typeName, id string) error {
	switch typeName {
	case "attachment_circuit":
		d.held.Lock()
		delete(d.circuits, id)
		d.held.Unlock()
	case "ipoe_session":
		d.held.Lock()
		have, ok := d.installed[id]
		d.held.Unlock()
		if ok {
			if err := d.call('D', have.ifce, have.wire()); err != nil {
				return fmt.Errorf("nosaic dataplane: ipoe_session %s: %w", id, err)
			}
			d.held.Lock()
			delete(d.installed, id)
			d.held.Unlock()
		}
	}
	return d.Mock.DeleteEntity(typeName, id)
}

// vlanOf is a circuit's port and tags whichever way the contract says
// them: a VlanTransport, or a Handover on a port with up to two tags.
// Nil for a transport this spike does not carry.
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

// subscriberOf is what the daemon is asked to install for a session.
func (d *Driver) subscriberOf(id string, s *upv1.IpoeSession) (subscriber, error) {
	refuse := func(why string) (subscriber, error) {
		return subscriber{}, fmt.Errorf("nosaic dataplane: ipoe_session %s: %s", id, why)
	}
	d.held.Lock()
	v := d.circuits[s.GetAcId()]
	d.held.Unlock()
	if v == nil {
		return refuse(fmt.Sprintf("attachment_circuit %q is not a VLAN circuit applied here", s.GetAcId()))
	}
	inner := uint16(v.GetInnerVlan())
	if v.GetInnerVlanAny() {
		inner = uint16(s.GetInnerVlan())
	}
	if v.GetOuterVlan() == 0 || inner == 0 {
		return refuse("only a circuit with an outer and an inner VLAN is programmed by this spike")
	}
	ip, err := netip.ParseAddr(s.GetAddressing().GetIpv4Address())
	if err != nil || !ip.Is4() {
		return refuse(fmt.Sprintf("no IPv4 address to install (%q)", s.GetAddressing().GetIpv4Address()))
	}
	mac, err := net.ParseMAC(s.GetClientMac())
	if err != nil || len(mac) != 6 {
		return refuse(fmt.Sprintf("client_mac %q", s.GetClientMac()))
	}
	return subscriber{ifce: d.ports[v.GetPort()], outer: uint16(v.GetOuterVlan()), inner: inner, ip: ip, mac: mac}, nil
}

// wire is the subscriber as the daemon's add and delete carry it.
func (s subscriber) wire() []byte {
	b := make([]byte, 4, 14)
	binary.BigEndian.PutUint16(b[0:], s.outer)
	binary.BigEndian.PutUint16(b[2:], s.inner)
	ip := s.ip.As4()
	b = append(b, ip[:]...)
	return append(b, s.mac...)
}

// Inject frames a CP payload for its circuit and hands it to the daemon
// to send as given. The source MAC is left zero: the daemon writes the
// port's own, which this driver never learns.
func (d *Driver) Inject(frame *cpriv1.CpFrame) error {
	ref := frame.GetCircuit()
	if ref == nil {
		return errors.New("nosaic dataplane: only a circuit inject is carried by this spike")
	}
	role, outer, inner, arrived := arrivalOf(ref)
	if !arrived {
		d.held.Lock()
		v := d.circuits[ref.GetAcId()]
		d.held.Unlock()
		if v == nil {
			return fmt.Errorf("nosaic dataplane: unknown circuit %q", ref.GetAcId())
		}
		role, outer, inner = v.GetPort(), uint16(v.GetOuterVlan()), uint16(v.GetInnerVlan())
	}
	ifce, ok := d.ports[role]
	if !ok {
		return fmt.Errorf("nosaic dataplane: no port named %q on this UP", role)
	}
	eth, err := buildEthernet(frame.GetClientMac(), outer, inner, frame.GetPayload())
	if err != nil {
		return fmt.Errorf("nosaic dataplane: %w", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return errors.New("nosaic dataplane: not attached to the daemon")
	}
	_, err = d.conn.Write(message('I', ifce, eth))
	return err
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
