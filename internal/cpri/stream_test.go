// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cpri

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

var errGone = errors.New("stream gone")

// scriptedClient is the CP side as the agent's client sees it: Recv
// plays the script then returns the given error, Send fails when told.
type scriptedClient struct {
	grpc.ClientStream
	frames   chan *cpriv1.CpFrame
	recvErr  error
	failSend bool
}

func (s *scriptedClient) Recv() (*cpriv1.CpFrame, error) {
	f, ok := <-s.frames
	if !ok {
		return nil, s.recvErr
	}
	return f, nil
}

func (s *scriptedClient) Send(*cpriv1.UpFrame) error {
	if s.failSend {
		return errGone
	}
	return nil
}

type failingSink struct{}

func (failingSink) Inject(*cpriv1.CpFrame) error { return errors.New("dataplane refused") }

func TestClientLogsAFailedInjectAndEndsWithTheReceiveError(t *testing.T) {
	var buf bytes.Buffer
	c := NewClient(slog.New(slog.NewTextHandler(&buf, nil)), "up-1", nil, failingSink{})
	st := &scriptedClient{frames: make(chan *cpriv1.CpFrame, 1), recvErr: errGone}
	st.frames <- &cpriv1.CpFrame{Payload: []byte{1}}
	close(st.frames)
	if err := c.serve(context.Background(), st); !errors.Is(err, errGone) {
		t.Fatalf("serve ended with %v", err)
	}
	if !strings.Contains(buf.String(), "inject failed") {
		t.Fatalf("inject failure not logged: %s", buf.String())
	}
}

func TestClientEndsWhenAPuntCannotBeSent(t *testing.T) {
	punts := make(chan *cpriv1.UpFrame, 1)
	punts <- &cpriv1.UpFrame{Payload: []byte{1}}
	c := NewClient(slog.Default(), "up-1", punts, &recordingSink{})
	st := &scriptedClient{frames: make(chan *cpriv1.CpFrame), failSend: true}
	if err := c.serve(context.Background(), st); !errors.Is(err, errGone) {
		t.Fatalf("serve ended with %v", err)
	}
}

func TestClientRunReportsAStreamItCannotOpen(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///down",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return nil, errors.New("down") }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := NewClient(slog.Default(), "up-1", nil, &recordingSink{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Run(ctx, conn); err == nil {
		t.Fatal("run on a dead connection returned nil")
	}
}

// scriptedServer is the agent side as the CP's handler sees it.
type scriptedServer struct {
	grpc.ServerStream
	ctx      context.Context
	frames   chan *cpriv1.UpFrame
	recvErr  error
	failSend bool
}

func (s *scriptedServer) Context() context.Context { return s.ctx }

func (s *scriptedServer) Recv() (*cpriv1.UpFrame, error) {
	select {
	case f, ok := <-s.frames:
		if !ok {
			return nil, s.recvErr
		}
		return f, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *scriptedServer) Send(*cpriv1.CpFrame) error {
	if s.failSend {
		return errGone
	}
	return nil
}

func upStream(ctx context.Context, logicalUP string) *scriptedServer {
	if logicalUP != "" {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(logicalUpMetadataKey, logicalUP))
	}
	return &scriptedServer{ctx: ctx, frames: make(chan *cpriv1.UpFrame), recvErr: errGone}
}

func TestServerStreamNeedsTheLogicalUp(t *testing.T) {
	s := NewServer(slog.Default(), func(string, *cpriv1.UpFrame) {})
	err := s.Stream(upStream(context.Background(), ""))
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("stream without identity: %v", err)
	}
}

func TestServerStreamEndsWithTheReceiveError(t *testing.T) {
	s := NewServer(slog.Default(), func(string, *cpriv1.UpFrame) {})
	st := upStream(context.Background(), "up-1")
	close(st.frames)
	if err := s.Stream(st); !errors.Is(err, errGone) {
		t.Fatalf("stream ended with %v", err)
	}
	if err := s.Inject("up-1", &cpriv1.CpFrame{}); err == nil {
		t.Fatal("inject found a stream that has ended")
	}
}

func TestServerStreamEndsWhenAnInjectCannotBeSent(t *testing.T) {
	s := NewServer(slog.Default(), func(string, *cpriv1.UpFrame) {})
	st := upStream(context.Background(), "up-1")
	st.failSend = true
	done := make(chan error, 1)
	go func() { done <- s.Stream(st) }()
	waitFor(t, "stream registered", func() bool { return s.Inject("up-1", &cpriv1.CpFrame{Payload: []byte{1}}) == nil })
	select {
	case err := <-done:
		if !errors.Is(err, errGone) {
			t.Fatalf("stream ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not end on the failed send")
	}
}

// A second stream for the same logical UP supersedes the first (ADR
// 0010): the first ends with its context cancelled.
func TestServerSecondStreamSupersedesTheFirst(t *testing.T) {
	s := NewServer(slog.Default(), func(string, *cpriv1.UpFrame) {})
	first := upStream(context.Background(), "up-1")
	done := make(chan error, 1)
	go func() { done <- s.Stream(first) }()
	waitFor(t, "first registered", func() bool { return s.Inject("up-1", &cpriv1.CpFrame{}) == nil })
	ctx, cancel := context.WithCancel(context.Background())
	second := upStream(ctx, "up-1")
	go func() { s.Stream(second) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first stream ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first stream was not superseded")
	}
	cancel()
}
