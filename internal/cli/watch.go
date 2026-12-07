// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// watch streams one ON_CHANGE subscription at the path (gNMI 3.5.1.5.2)
// and prints a line per update, a line per delete and "sync" at the
// sync_response (OS-14), until the stream ends or ctx does. Updates
// are per leaf (OS-16), so every value is one leaf's JSON.
func watch(ctx context.Context, c gpb.GNMIClient, s *config.Schema, arg string, w io.Writer) error {
	p, err := config.ParsePath(arg)
	if err != nil {
		return err
	}
	if _, _, err := planList(s, p); err != nil {
		return err
	}
	stream, err := c.Subscribe(ctx)
	if err != nil {
		return err
	}
	err = stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode:         gpb.SubscriptionList_STREAM,
		Encoding:     gpb.Encoding_JSON,
		Subscription: []*gpb.Subscription{{Path: toGNMI(p), Mode: gpb.SubscriptionMode_ON_CHANGE}},
	}}})
	if err != nil { // covskip: a stream just opened takes its first message; a dead CP fails at Recv
		return err
	}
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if resp.GetSyncResponse() {
			fmt.Fprintln(w, "sync")
			continue
		}
		n := resp.GetUpdate()
		ts := time.Unix(0, n.GetTimestamp()).UTC().Format(time.RFC3339Nano)
		for _, d := range n.GetDelete() {
			fmt.Fprintf(w, "%s %s deleted\n", ts, fromGNMI(n.GetPrefix(), d))
		}
		for _, u := range n.GetUpdate() {
			v, err := decode(u.GetVal())
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "%s %s %s\n", ts, fromGNMI(n.GetPrefix(), u.GetPath()), text(v))
		}
	}
}
