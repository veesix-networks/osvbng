// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package nosaic is a SPIKE: a dataplane driver for a merchant switch
// chip behind NOSaic's datapath daemon (github.com/Salvaged-silicon/
// nosaic-switch). It never merges. It exists to answer one question:
// can the unchanged CP and agent bring an IPoE subscriber up with the
// chip forwarding, the daemon in its own process and the agent speaking
// to it over a socket (the boundary the chip SDK's licence needs).
//
// What it does: turns the daemon's punted frames into contract frames,
// frames the CP's injects, and turns an IpoeSession on a QinQ circuit
// into the daemon's one subscriber call. Everything else an entity can
// say (IPv6, policers, groups, counters) is held and not programmed,
// and nothing here is advertised beyond IPoE. Rule 10 is not met: there
// is no resilience behaviour at all.
//
// The wire format is the header comment of datapath/common/subscriber.c
// in the spike's NOSaic branch: an op byte, a 16-byte interface name,
// then the op's own fields.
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

const nameLen = 16

// Driver holds what the CP applied in the agent's conformance double
// and programs the two things the daemon can.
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

	// mu serialises requests to the daemon: one is answered before the
	// next is sent, since an answer names its op and nothing else.
	mu      sync.Mutex
	conn    net.Conn
	replies chan reply

	// held guards what this driver keeps of the applied entities: the
	// VLAN circuits by id, and the subscriber the daemon holds for a
	// session id, so an unchanged re-assert makes no call and a change
	// removes the old one (rule 12).
	held      sync.Mutex
	circuits  map[string]*upv1.VlanTransport
	installed map[string]subscriber
}

type reply struct {
	op   byte
	rv   int32
	text string
}

type subscriber struct {
	ifce         string
	outer, inner uint16
	ip           netip.Addr
	mac          net.HardwareAddr
}

func (s subscriber) equal(o subscriber) bool {
	return s.ifce == o.ifce && s.outer == o.outer && s.inner == o.inner &&
		s.ip == o.ip && s.mac.String() == o.mac.String()
}

// Open accepts:
//
//	socket=<path>            the daemon's subscriber socket
//	                         (/run/nosd-sub.sock)
//	ports=<role>:<ifce>[+..] the role names this UP's ports carry and the
//	                         daemon interface behind each
//	                         (access0:swp1)
func Open(log *slog.Logger, kv settings.Set, onEpoch func(identity string), _, _ func(), _ func(*upv1.SessionEvent)) (*Driver, error) {
	if err := kv.Check("socket", "ports"); err != nil {
		return nil, err
	}
	d := &Driver{
		Mock:      agent.NewMock(),
		log:       log,
		onEpoch:   onEpoch,
		socket:    kv.String("socket", "/run/nosd-sub.sock"),
		ports:     map[string]string{},
		byIfce:    map[string]string{},
		replies:   make(chan reply, 4),
		circuits:  map[string]*upv1.VlanTransport{},
		installed: map[string]subscriber{},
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
	})
	return d, nil
}

// Run owns one connection to the daemon: it asks for each port's punts,
// reports the epoch, and reads until the connection ends.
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
	// What this driver believed installed is forgotten, so each session
	// the agent re-applies on the new epoch is programmed again.
	d.held.Lock()
	d.installed = map[string]subscriber{}
	d.held.Unlock()
	defer func() {
		d.mu.Lock()
		d.conn = nil
		d.mu.Unlock()
	}()

	done := make(chan error, 1)
	go func() { done <- d.read(conn) }()

	for role, ifce := range d.ports {
		if err := d.call('P', ifce, nil); err != nil {
			return fmt.Errorf("nosaic dataplane: punts on %s (%s): %w", role, ifce, err)
		}
		d.log.Info("nosaic dataplane punting", "port", role)
	}
	if d.onEpoch != nil {
		d.onEpoch(fmt.Sprintf("nosaic:%d", time.Now().UnixNano()))
	}
	return <-done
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
		case 'p':
			if n < 1+nameLen+14 {
				continue
			}
			ifce := strings.TrimRight(string(buf[1:1+nameLen]), "\x00")
			frame := make([]byte, n-1-nameLen)
			copy(frame, buf[1+nameLen:n])
			up, err := d.toUpFrame(ifce, frame)
			if err != nil {
				d.log.Warn("nosaic dataplane dropped a punt", "err", err)
				continue
			}
			d.PuntFrame(up)
		}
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

// toUpFrame names the arrival by the port's role name and the tags the
// frame carried. A frame from an interface with no role is dropped
// (rule 5: never a guessed or empty identity).
func (d *Driver) toUpFrame(ifce string, frame []byte) (*cpriv1.UpFrame, error) {
	role, ok := d.byIfce[ifce]
	if !ok {
		return nil, fmt.Errorf("no port name for interface %q", ifce)
	}
	outer, inner, _ := vlanTags(frame)
	return &cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{
			AcId: d.circuitAt(role, outer, inner),
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port: role, OuterVlan: uint32(outer), InnerVlan: uint32(inner),
			}},
		},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  frame,
		RxNs:     uint64(time.Now().UnixNano()),
	}, nil
}

// circuitAt is the id of the applied circuit that holds these tags on
// this port, "" when none does and the CP classifies the arrival.
func (d *Driver) circuitAt(role string, outer, inner uint16) string {
	d.held.Lock()
	defer d.held.Unlock()
	for id, v := range d.circuits {
		if v.GetPort() != role || uint16(v.GetOuterVlan()) != outer {
			continue
		}
		if v.GetInnerVlanAny() || uint16(v.GetInnerVlan()) == inner {
			return id
		}
	}
	return ""
}
