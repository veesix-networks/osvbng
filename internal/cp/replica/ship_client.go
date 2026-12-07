// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	shipv1 "github.com/veesix-networks/osvbng/gen/ship/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// ShipKeepalive pings the leader on an idle shipping stream. Without
// it a follower waiting on a connection whose packets were dropped (a
// link between a pair's boxes cut and healed, tests/50) never sends,
// never learns the leader ended the stream, and is fed nothing until
// the kernel gives the connection up, many minutes later. With it a
// dead connection is found within Time plus Timeout and redialled;
// 10 s is the shortest Time gRPC's client honours.
var ShipKeepalive = keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second, PermitWithoutStream: true}

// ShipServerKeepalive lets the followers' pings through: gRPC's
// default refuses a ping more often than every five minutes and ends
// the connection.
func ShipServerKeepalive() grpc.ServerOption {
	return grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: ShipKeepalive.Time, PermitWithoutStream: true})
}

// Client is the follower's side (ADR 0055 point 3; design/cp-takeover.md
// "The follower"): it dials the Lease's holder by name on the ship
// port with an Open, writes what arrives into its own journal, records
// at their generation, metadata synchronously in its place, a
// compaction instruction as a compaction, a snapshot as a restore, and
// acknowledges a batch once it is durable (CPT-8). When the stream
// ends, for any reason, it reads the holder again and dials after the
// retry period. The follower's view of the world is its disk: nothing
// here is applied into memory (CPT-14 is the one restore at takeover).
type Client struct {
	log *slog.Logger
	j   *journal.Journal
	// name is this replica's; a holder of the same name is not dialled.
	name string
	// port is the ship port every replica listens on.
	port string
	// holder reads the Lease's holder as the candidate last observed it.
	holder func() string
	retry  time.Duration
}

func NewClient(log *slog.Logger, j *journal.Journal, name, port string, holder func() string, retry time.Duration) *Client {
	return &Client{log: log, j: j, name: name, port: port, holder: holder, retry: retry}
}

// Run follows until ctx ends. While it runs the journal compacts on
// the leader's instruction alone (CPT-11): its own threshold is off
// and restored when the follower stops following, for the takeover.
func (c *Client) Run(ctx context.Context) {
	threshold := c.j.SetCompactAfter(0)
	defer c.j.SetCompactAfter(threshold)
	for {
		if h := c.holder(); h != "" && h != c.name {
			if err := c.follow(ctx, h); err != nil && ctx.Err() == nil {
				c.log.Warn("shipping stream ended", "holder", h, "err", err)
			}
		}
		select {
		case <-time.After(c.retry):
		case <-ctx.Done():
			return
		}
	}
}

// open is what the journal holds: its state epoch, last generation
// and the term its tail was written under.
func (c *Client) open() (*shipv1.Open, error) {
	if err := c.j.Sync(); err != nil { // covskip: pebble treats a WAL sync failure as fatal and never returns it
		return nil, err
	}
	o := &shipv1.Open{Replica: c.name, LastGeneration: c.j.Last()}
	if raw, ok, err := c.j.GetMeta(journal.StateEpochMetaKey); err != nil { // covskip: pebble panics rather than erroring on a closed journal
		return nil, err
	} else if ok && len(raw) == 8 {
		o.StateEpoch = binary.BigEndian.Uint64(raw)
	}
	terms, err := Terms(c.j)
	if err != nil {
		return nil, err
	}
	o.Term = lastTerm(terms)
	return o, nil
}

// follow runs one stream against the holder.
func (c *Client) follow(ctx context.Context, holder string) error {
	open, err := c.open()
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(net.JoinHostPort(holder, c.port), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(ShipKeepalive))
	if err != nil { // covskip: a host and port joined is a target NewClient accepts
		return err
	}
	defer conn.Close()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := shipv1.NewJournalShipServiceClient(conn).Ship(sctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Open{Open: open}}); err != nil { // covskip: a stream just opened takes its first send; a leader away fails the open above
		return err
	}
	c.log.Info("shipping from", "holder", holder, "last_generation", open.GetLastGeneration(), "state_epoch", open.GetStateEpoch(), "term", open.GetTerm())
	r := &restore{log: c.log, j: c.j}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return errors.Join(err, r.abandon())
		}
		switch body := msg.GetBody().(type) {
		case *shipv1.LeaderMessage_Snapshot:
			if err := r.apply(body.Snapshot); err != nil { // covskip: apply fails only on a pebble write failure, which pebble treats as fatal
				return errors.Join(err, r.abandon())
			}
			// The whole snapshot is durable: the floor is acknowledged
			// as a batch would be, and the watermark moves from what
			// Open claimed to what the store now holds.
			if body.Snapshot.GetDone() {
				if err := stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Ack{Ack: &shipv1.Ack{Generation: c.j.Last()}}}); err != nil { // covskip: as for the batch's acknowledgement below
					return err
				}
			}
		case *shipv1.LeaderMessage_Records:
			recs := body.Records.GetRecords()
			for _, rec := range recs {
				if err := c.j.WriteAt(rec); err != nil {
					return err
				}
			}
			if len(recs) == 0 {
				continue
			}
			// Durable, then acknowledged (CPT-8).
			if err := c.j.Sync(); err != nil { // covskip: as in open
				return err
			}
			if err := stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Ack{Ack: &shipv1.Ack{Generation: recs[len(recs)-1].GetGeneration()}}}); err != nil { // covskip: a send fails only on a stream that is gone, which the next receive reports; which sees it first is timing
				return err
			}
		case *shipv1.LeaderMessage_Meta:
			if err := c.meta(body.Meta); err != nil {
				return err
			}
		case *shipv1.LeaderMessage_End:
			c.log.Info("shipping ended by the leader", "holder", holder, "reason", body.End.GetReason())
			return nil
		}
	}
}

// meta writes one metadata in its place: the records before it are
// committed first, so the store never holds a metadata ahead of the
// log it followed; the compaction floor is the instruction to fold
// through the same generation (CPT-11).
func (c *Client) meta(m *shipv1.Meta) error {
	if m.GetName() == journal.CompactedMetaKey {
		if len(m.GetValue()) != 8 {
			return fmt.Errorf("compacted_through of %d bytes", len(m.GetValue()))
		}
		return c.j.CompactThrough(binary.BigEndian.Uint64(m.GetValue()))
	}
	if err := c.j.Sync(); err != nil { // covskip: as in open
		return err
	}
	return c.j.SetMeta(m.GetName(), m.GetValue())
}
