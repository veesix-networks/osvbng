// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package nosaic is a proof of concept: a dataplane driver for a merchant
// switch chip behind NOSaic's datapath daemon (github.com/Salvaged-silicon/
// nosaic-switch), IPoE over IPv4 only. It answers one question: can the
// unchanged CP bring a subscriber up with a switch chip forwarding, the
// chip's SDK in the daemon's process and the agent speaking to it over a
// socket (the boundary the SDK's licence needs).
//
// The daemon knows nothing of a BNG. What it offers a hosted application
// is generic (its docs/appio.md): a class of traffic trapped with the
// arrival port and every tag, frames sent as built, a routed sub-interface
// on a port and an outer VLAN with one inner tag or any, and a neighbour
// reached with two tags at a MAC already known. This driver is where
// those become a subscriber:
//
//	AttachmentCircuit  one sub-interface, any inner tag where the
//	                   circuit says so; made once, when the circuit is
//	IpoeSession        one neighbour: the address, the MAC the DHCP
//	                   exchange saw, and the inner tag it arrived with
//	DHCPv4             trapped, and carried to the CP as a punt
//	ARP                trapped, and answered here (arp.go): the CP never
//	                   sees it, and a subscriber keeps its gateway while
//	                   the CP is unreachable
//
// What it is not: it programs no IPv6, no policer, no counters and no
// resilience group, and advertises nothing beyond IPoE, so the CP refuses
// what it cannot do. Rule 10 is not met.
package nosaic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/agent"
	"github.com/veesix-networks/osvbng/internal/settings"
)

const (
	nameLen = 16

	classARP  = 1
	classDHCP = 2
)

// Driver holds what the CP applied in the agent's conformance double and
// programs what the daemon can.
type Driver struct {
	*agent.Mock

	log     *slog.Logger
	onEpoch func(identity string)
	socket  string
	// ports maps the operator's role name (DataplanePort.name,
	// "access0") to the daemon's interface ("swp1"). The interface name
	// is node-local and never leaves this package (rule 5).
	ports  map[string]string
	byIfce map[string]string
	// What a trap may send to this process, in packets a second. The
	// chip enforces it: past the rate the copy is not made.
	arpRate, dhcpRate int

	// mu serialises requests to the daemon: one is answered before the
	// next is sent, since an answer names its op and nothing else.
	mu      sync.Mutex
	conn    net.Conn
	replies chan reply
	macs    chan [6]byte

	// held guards what this driver keeps of the applied entities.
	held     sync.Mutex
	circuits map[string]*circuit
	sessions map[string]neighbour
	coreIfs  map[string][]netip.Addr
	srgs     map[string]*upv1.Srg
	portMAC  map[string]net.HardwareAddr // by role name
}

type reply struct {
	op   byte
	rv   int32
	text string
}

// circuit is an AttachmentCircuit as this driver programs it.
type circuit struct {
	port         string // role name
	outer, inner uint16
	innerAny     bool
	// gateway is the core interface whose addresses this circuit's
	// subscribers use as their gateway.
	gateway string
}

// neighbour is a session as the daemon holds it.
type neighbour struct {
	ifce         string
	outer, inner uint16
	ip           netip.Addr
	mac          net.HardwareAddr
}

func (n neighbour) equal(o neighbour) bool {
	return n.ifce == o.ifce && n.outer == o.outer && n.inner == o.inner &&
		n.ip == o.ip && n.mac.String() == o.mac.String()
}

// Open accepts:
//
//	socket=<path>            the daemon's application socket
//	                         (/run/nosd-app.sock)
//	ports=<role>:<ifce>[+..] the role names this UP's ports carry and the
//	                         daemon interface behind each (access0:swp1)
//	arp-rate=<pps>           ARP trapped from each port, at most (200)
//	dhcp-rate=<pps>          DHCPv4 trapped from each port, at most (500)
func Open(log *slog.Logger, kv settings.Set, onEpoch func(identity string), _, _ func(), _ func(*upv1.SessionEvent)) (*Driver, error) {
	if err := kv.Check("socket", "ports", "arp-rate", "dhcp-rate"); err != nil {
		return nil, err
	}
	arp, err := kv.Int("arp-rate", 200)
	if err != nil {
		return nil, err
	}
	dhcp, err := kv.Int("dhcp-rate", 500)
	if err != nil {
		return nil, err
	}
	if arp < 1 || arp > 65535 || dhcp < 1 || dhcp > 65535 {
		return nil, errors.New("nosaic dataplane: a trap rate is 1 to 65535 packets a second")
	}
	d := &Driver{
		Mock:     agent.NewMock(),
		log:      log,
		onEpoch:  onEpoch,
		socket:   kv.String("socket", "/run/nosd-app.sock"),
		ports:    map[string]string{},
		byIfce:   map[string]string{},
		arpRate:  arp,
		dhcpRate: dhcp,
		replies:  make(chan reply, 4),
		macs:     make(chan [6]byte, 1),
		circuits: map[string]*circuit{},
		sessions: map[string]neighbour{},
		coreIfs:  map[string][]netip.Addr{},
		srgs:     map[string]*upv1.Srg{},
		portMAC:  map[string]net.HardwareAddr{},
	}
	for _, pair := range strings.Split(kv.String("ports", ""), "+") {
		if pair == "" {
			continue
		}
		role, ifce, ok := strings.Cut(pair, ":")
		if !ok || role == "" || ifce == "" || len(ifce) >= nameLen {
			return nil, fmt.Errorf("nosaic dataplane: port %q is not role:interface", pair)
		}
		d.ports[role] = ifce
		d.byIfce[ifce] = role
	}
	if len(d.ports) == 0 {
		return nil, errors.New("nosaic dataplane: no ports: name at least one as ports=access0:swp1")
	}
	d.SetCapabilities(&upv1.Capabilities{
		Dataplane:          "nosaic",
		AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE},
		// One sub-interface admits every inner tag behind an outer
		// one, and each session's neighbour carries its own.
		AnyInnerVlan: true,
	})
	return d, nil
}

// Run owns one connection to the daemon. It learns each port's MAC,
// asks for its traps, opens a resync and reports the epoch; the agent
// then re-applies what it mirrors, and SweepMirrorDevices closes the
// resync, at which the daemon removes what was not applied again.
func (d *Driver) Run(ctx context.Context) error {
	conn, err := net.Dial("unixpacket", d.socket)
	if err != nil {
		return fmt.Errorf("nosaic dataplane: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()

	d.mu.Lock()
	d.conn = conn
	d.mu.Unlock()
	// What this driver believed programmed is forgotten, so each entity
	// the agent re-applies on the new epoch is sent again. The daemon
	// takes an add of what it holds as success and changes nothing.
	d.held.Lock()
	d.sessions = map[string]neighbour{}
	d.held.Unlock()
	defer func() {
		d.mu.Lock()
		d.conn = nil
		d.mu.Unlock()
	}()

	done := make(chan error, 1)
	go func() { done <- d.read(conn) }()

	for role, ifce := range d.ports {
		mac, err := d.query(ifce)
		if err != nil {
			return fmt.Errorf("nosaic dataplane: port %s (%s): %w", role, ifce, err)
		}
		d.held.Lock()
		d.portMAC[role] = mac
		d.held.Unlock()
		for class, rate := range map[byte]int{classARP: d.arpRate, classDHCP: d.dhcpRate} {
			if err := d.call('T', ifce, []byte{class, byte(rate >> 8), byte(rate)}); err != nil {
				return fmt.Errorf("nosaic dataplane: trap on %s (%s): %w", role, ifce, err)
			}
		}
		d.log.Info("nosaic dataplane port ready", "port", role, "arp_pps", d.arpRate, "dhcp_pps", d.dhcpRate)
	}
	if err := d.call('G', "", nil); err != nil {
		return fmt.Errorf("nosaic dataplane: opening a resync: %w", err)
	}
	if d.onEpoch != nil {
		d.onEpoch(fmt.Sprintf("nosaic:%d", time.Now().UnixNano()))
	}
	return <-done
}

// SweepMirrorDevices is the agent saying every mirrored entity is back
// (agent.Dataplane): the resync Run opened is closed, and the daemon
// removes the sub-interfaces and neighbours that were not applied again,
// which are those of circuits and sessions that ended while this agent
// was away.
func (d *Driver) SweepMirrorDevices() {
	if err := d.call('g', "", nil); err != nil {
		d.log.Warn("nosaic dataplane could not close the resync", "err", err)
	}
	d.Mock.SweepMirrorDevices()
}

func (d *Driver) read(conn net.Conn) error {
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return err
		}
		if n < 1 {
			continue
		}
		switch buf[0] {
		case 'r':
			if n < 6 {
				continue
			}
			d.replies <- reply{op: buf[1], rv: int32(binary.LittleEndian.Uint32(buf[2:6])), text: string(buf[6:n])}
		case 'q':
			if n < 1+nameLen+6 {
				continue
			}
			var mac [6]byte
			copy(mac[:], buf[1+nameLen:])
			d.macs <- mac
		case 'p':
			if n < 1+nameLen+14 {
				continue
			}
			ifce := strings.TrimRight(string(buf[1:1+nameLen]), "\x00")
			frame := make([]byte, n-1-nameLen)
			copy(frame, buf[1+nameLen:n])
			d.trapped(ifce, frame)
		}
	}
}

// trapped is one frame the chip copied to this process: ARP is answered
// here, DHCP goes to the CP.
func (d *Driver) trapped(ifce string, frame []byte) {
	role, ok := d.byIfce[ifce]
	if !ok {
		// Rule 5: never a guessed or empty identity.
		d.log.Warn("nosaic dataplane dropped a frame from an interface with no port name", "interface", ifce)
		return
	}
	outer, inner, at := vlanTags(frame)
	if len(frame) < at+2 {
		return
	}
	switch binary.BigEndian.Uint16(frame[at:]) {
	case 0x0806:
		if reply := d.arpReply(role, outer, inner, frame, at+2); reply != nil {
			d.send(ifce, reply)
		}
	case 0x0800:
		d.PuntFrame(&cpriv1.UpFrame{
			Circuit: &cpriv1.CircuitRef{
				AcId: d.circuitAt(role, outer, inner),
				Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
					Port: role, OuterVlan: uint32(outer), InnerVlan: uint32(inner),
				}},
			},
			Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
			Payload:  frame,
			RxNs:     uint64(time.Now().UnixNano()),
		})
	}
}

// call sends one request and waits for the daemon's answer to it.
func (d *Driver) call(op byte, ifce string, rest []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return errors.New("not attached to the daemon")
	}
	if _, err := d.conn.Write(message(op, ifce, rest)); err != nil {
		return err
	}
	select {
	case r := <-d.replies:
		if r.rv != 0 {
			return fmt.Errorf("daemon refused %c: %d %s", op, r.rv, r.text)
		}
		return nil
	case <-time.After(5 * time.Second):
		return fmt.Errorf("daemon did not answer %c", op)
	}
}

// query asks for a port's MAC.
func (d *Driver) query(ifce string) (net.HardwareAddr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.conn.Write(message('Q', ifce, nil)); err != nil {
		return nil, err
	}
	select {
	case mac := <-d.macs:
		return net.HardwareAddr(mac[:]), nil
	case r := <-d.replies:
		return nil, fmt.Errorf("daemon refused the port: %d %s", r.rv, r.text)
	case <-time.After(5 * time.Second):
		return nil, errors.New("daemon did not answer for the port")
	}
}

// send has the daemon transmit a frame out of a port as built. It is
// not answered.
func (d *Driver) send(ifce string, frame []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return errors.New("nosaic dataplane: not attached to the daemon")
	}
	_, err := d.conn.Write(message('I', ifce, frame))
	return err
}

func message(op byte, ifce string, rest []byte) []byte {
	m := make([]byte, 1+nameLen, 1+nameLen+len(rest))
	m[0] = op
	copy(m[1:], ifce)
	return append(m, rest...)
}

// vlanTags is the frame's outer and inner VLAN id and where its
// EtherType sits, zero ids for an untagged frame.
func vlanTags(frame []byte) (outer, inner uint16, etherAt int) {
	etherAt = 12
	for i := 0; i < 2 && len(frame) >= etherAt+6; i++ {
		et := binary.BigEndian.Uint16(frame[etherAt:])
		if et != 0x8100 && et != 0x88a8 {
			break
		}
		vid := binary.BigEndian.Uint16(frame[etherAt+2:]) & 0x0fff
		if i == 0 {
			outer = vid
		} else {
			inner = vid
		}
		etherAt += 4
	}
	return outer, inner, etherAt
}

// circuitAt is the id of the applied circuit that holds these tags on
// this port, "" when none does and the CP classifies the arrival. A
// circuit with one inner tag is preferred to one with any.
func (d *Driver) circuitAt(role string, outer, inner uint16) string {
	d.held.Lock()
	defer d.held.Unlock()
	any := ""
	for id, c := range d.circuits {
		if c.port != role || c.outer != outer {
			continue
		}
		if !c.innerAny && c.inner == inner {
			return id
		}
		if c.innerAny {
			any = id
		}
	}
	return any
}
