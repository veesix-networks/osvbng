// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cpri is the control packet redirect channel (ADR 0006 roles,
// ADR 0010 mechanics): a stream separate from the SCi, moving punted
// control frames up and injected frames down. Frame SELECTION is SCi
// desired state; this channel only moves what was selected. Skeleton
// identity rides gRPC metadata until enrollment mTLS lands.
package cpri

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

const logicalUpMetadataKey = "osvbng-logical-up"

// sendQueue is how many frames toward one UP wait for its stream:
// bng_punt's default egress ring, so the CP holds as many as the
// dataplane takes in one go, as the UP's punt queue mirrors the punt
// ring (the VPP driver's defaultPuntQueue). It was 256, and a ramp of
// 5,000 subscribers a second inside a VXLAN terminator shed 466 to
// 2,771 frames a wave of 50,000 there (tests/55-scale-mlx5): a CHAP
// Success and the two NCP requests behind it lost together, and the
// subscriber left to its 10 s retry. The 32 punt workers produce in
// bursts one sender drains; the queue is what stands between them.
const sendQueue = 4096

// PuntHandler is the CP-side consumer: the admission pipeline's trigger
// stage eventually, a logger today.
type PuntHandler func(logicalUP string, frame *cpriv1.UpFrame)

// PuntAttrs renders a punted frame's identity as log attributes: the
// circuit, the protocol, the size, and the arrival the way it came
// (VLAN, VXLAN or pseudowire), so a punt line reads the same whatever
// transport delivered it.
func PuntAttrs(logicalUP string, frame *cpriv1.UpFrame) []any {
	attrs := []any{"logical_up", logicalUP,
		"ac", frame.GetCircuit().GetAcId(),
		"protocol", frame.GetProtocol(),
		"bytes", len(frame.GetPayload())}
	switch arrival := frame.GetCircuit().GetArrival().(type) {
	case *cpriv1.CircuitRef_Vlan:
		attrs = append(attrs, "port", arrival.Vlan.GetPort(),
			"outer_vlan", arrival.Vlan.GetOuterVlan(),
			"inner_vlan", arrival.Vlan.GetInnerVlan())
	case *cpriv1.CircuitRef_Vxlan:
		attrs = append(attrs, "vni", arrival.Vxlan.GetVni())
	case *cpriv1.CircuitRef_Pseudowire:
		attrs = append(attrs, "pw_neighbor", arrival.Pseudowire.GetNeighbor(),
			"pw_id", arrival.Pseudowire.GetPwId())
	}
	return attrs
}

type serverConn struct {
	out    *dropQueue[*cpriv1.CpFrame]
	cancel context.CancelFunc
}

type Server struct {
	cpriv1.UnimplementedControlPacketRedirectServiceServer

	log     *slog.Logger
	handler PuntHandler

	mu    sync.Mutex
	conns map[string]*serverConn

	// dropped counts the frames every stream's send queue shed, over
	// the server's life.
	dropped atomic.Uint64
}

// Dropped is how many frames toward a UP were shed because its
// stream's send queue was full (ADR 0010): each is a control frame a
// subscriber never received and its protocol had to retransmit.
func (s *Server) Dropped() uint64 { return s.dropped.Load() }

func NewServer(log *slog.Logger, handler PuntHandler) *Server {
	return &Server{log: log, handler: handler, conns: make(map[string]*serverConn)}
}

func (s *Server) Register(g *grpc.Server) {
	cpriv1.RegisterControlPacketRedirectServiceServer(g, s)
}

// Inject queues a frame toward the named logical UP; drop-oldest under
// pressure per ADR 0010.
func (s *Server) Inject(logicalUP string, frame *cpriv1.CpFrame) error {
	s.mu.Lock()
	conn, ok := s.conns[logicalUP]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("no cpri stream for %s", logicalUP)
	}
	conn.out.push(frame)
	return nil
}

func (s *Server) Stream(stream grpc.BidiStreamingServer[cpriv1.UpFrame, cpriv1.CpFrame]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	vals := md.Get(logicalUpMetadataKey)
	if len(vals) == 0 || vals[0] == "" {
		return fmt.Errorf("missing %s metadata", logicalUpMetadataKey)
	}
	logicalUP := vals[0]

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	conn := &serverConn{out: newDropQueue[*cpriv1.CpFrame](sendQueue, &s.dropped), cancel: cancel}

	s.mu.Lock()
	if prev, ok := s.conns[logicalUP]; ok {
		prev.cancel()
	}
	s.conns[logicalUP] = conn
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if cur, ok := s.conns[logicalUP]; ok && cur == conn {
			delete(s.conns, logicalUP)
		}
		s.mu.Unlock()
	}()

	s.log.Info("cpri stream up", "logical_up", logicalUP)

	recvErr := make(chan error, 1)
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			s.handler(logicalUP, frame)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			return err
		case frame := <-conn.out.out():
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
	}
}
