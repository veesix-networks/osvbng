// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"github.com/veesix-networks/osvbng/internal/sdnotify"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// ServeVotes serves v on listen until stop is called. A CP serves its
// own vote from its start, following or leading (ADR 0090 point 1);
// the stream is plaintext as the shipping is, until the SCi's TLS item.
func ServeVotes(log *slog.Logger, listen string, v *Voter) (stop func(), addr string, err error) {
	lis, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, "", fmt.Errorf("vote listen: %w", err)
	}
	g := grpc.NewServer()
	v.Register(g)
	go func() {
		if err := g.Serve(lis); err != nil { // covskip: Serve returns an error only on a listener closed under it, which Stop does
			log.Error("vote listener", "err", err)
		}
	}()
	return g.Stop, lis.Addr().String(), nil
}

// RunWitness is `osvbng-cp -lease-witness` (ADR 0090 point 5, CPP-9):
// the third vote and nothing else, its one durable state the terms
// file under dataDir, until ctx ends.
func RunWitness(ctx context.Context, log *slog.Logger, listen, dataDir string, leaseDuration time.Duration) error {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("witness data: %w", err)
	}
	v, err := NewVoter(log, filepath.Join(dataDir, TermsFile), leaseDuration)
	if err != nil {
		return err
	}
	stop, addr, err := ServeVotes(log, listen, v)
	if err != nil {
		return err
	}
	log.Info("osvbng-cp witness", "listen", addr, "lease_duration", leaseDuration)
	// A witness under the packages' unit is ready when it votes (ADR
	// 0108); the unit waits for this.
	if err := sdnotify.Ready("witness"); err != nil {
		log.Warn("telling the service manager", "err", err)
	}
	<-ctx.Done()
	stop()
	log.Info("osvbng-cp witness stopping")
	return nil
}

// DialVoters connects to the two other voters named by -lease-voters
// (host:port, comma separated: the peer CP and the witness). The
// connections are lazy; a voter away is a refused vote at each round.
// self is this CP's own vote as the others would name it
// (<replica-name>:<vote port>): a list that names it, or one voter
// twice, would count one grant twice and let one vote make a majority.
func DialVoters(list, self string) ([]leasev1.LeaseVoteServiceClient, error) {
	var out []leasev1.LeaseVoteServiceClient
	seen := map[string]bool{}
	for _, a := range strings.Split(list, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(a); err != nil {
			return nil, fmt.Errorf("lease voter %q: %w", a, err)
		}
		if seen[a] || a == self {
			return nil, fmt.Errorf("lease voter %q is named twice or is this CP's own vote: the voters are three distinct processes (ADR 0090 point 1)", a)
		}
		seen[a] = true
		conn, err := grpc.NewClient(a, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil { // covskip: NewClient fails only on a target it cannot parse, which SplitHostPort refused
			return nil, fmt.Errorf("lease voter %q: %w", a, err)
		}
		out = append(out, leasev1.NewLeaseVoteServiceClient(conn))
	}
	if len(out) != 2 {
		return nil, fmt.Errorf("-lease-voters names %d voters: a pair has two besides this CP, the peer and the witness (ADR 0090 point 1)", len(out))
	}
	return out, nil
}
