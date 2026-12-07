// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cpri

import (
	"context"
	"log/slog"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// InjectSink receives CP-injected frames on the UP; the VPP transmit
// path eventually, a recorder/logger today.
type InjectSink interface {
	Inject(frame *cpriv1.CpFrame) error
}

// Client is the agent side of the CPRi. Punted frames are read from
// the dataplane's punt channel, which is the UP's one punt queue: the
// driver sheds the oldest when it is full and counts it, so the client
// holds no queue of its own (ADR 0010, amendment of 2026-10-30; a
// second queue in series shed RELEASEs in vbng #301 and was counted
// nowhere). Injected frames flow to the sink.
type Client struct {
	// sample carries the storm-shaped errors, one line per message per
	// interval (design/cp-performance-and-logging.md logging rule 4).
	sample    *logging.Sampler
	logicalUP string
	sink      InjectSink
	punts     <-chan *cpriv1.UpFrame
}

func NewClient(log *slog.Logger, logicalUP string, punts <-chan *cpriv1.UpFrame, sink InjectSink) *Client {
	return &Client{
		sample:    logging.NewSampler(log),
		logicalUP: logicalUP,
		sink:      sink,
		punts:     punts,
	}
}

// Run performs one stream lifetime; the caller owns retry/backoff.
func (c *Client) Run(ctx context.Context, conn *grpc.ClientConn) error {
	ctx = metadata.AppendToOutgoingContext(ctx, logicalUpMetadataKey, c.logicalUP)
	stream, err := cpriv1.NewControlPacketRedirectServiceClient(conn).Stream(ctx)
	if err != nil {
		return err
	}
	return c.serve(ctx, stream)
}

// serve pumps one open stream: injects from the CP to the sink, punts
// from the driver's queue to the CP. Separate from Run so a test can script the
// CP side and fail a send, which a real stream only does by timing
// (ADR 0027).
func (c *Client) serve(ctx context.Context, stream grpc.BidiStreamingClient[cpriv1.UpFrame, cpriv1.CpFrame]) error {
	recvErr := make(chan error, 1)
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			if err := c.sink.Inject(frame); err != nil {
				c.sample.Error("inject failed", "err", err)
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			return err
		case frame := <-c.punts:
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
	}
}
