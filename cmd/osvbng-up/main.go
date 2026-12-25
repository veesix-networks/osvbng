// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/agent"
	"github.com/veesix-networks/osvbng/internal/cpri"
	"github.com/veesix-networks/osvbng/internal/dataplane"
	"github.com/veesix-networks/osvbng/internal/logging"
	"github.com/veesix-networks/osvbng/internal/profiling"
	"github.com/veesix-networks/osvbng/internal/routing"
)

var version = "dev"

func main() {
	cpAddr := flag.String("cp", "localhost:9500", "CP SCi addresses, comma separated and tried in order: the replica that leads is the one that listens (ADR 0055 point 7)")
	cpriAddr := flag.String("cp-cpri", "localhost:9501", "CP CPRi addresses, the same list shape, on a separate connection (ADR 0010)")
	nodeID := flag.String("node-id", "node-dev", "node identity (enrollment stub)")
	logicalUP := flag.String("logical-up", "up-dev", "logical UP this node is bound to")
	dataDir := flag.String("data", "osvbng-up-data", "desired-state mirror directory (ADR 0022)")
	faultWindow := flag.Duration("cp-fault-window", 15*time.Minute, "how long to run without the CP before deleting session state (TR-459 R-173, ADR 0026); 0 disables")
	dpName := flag.String("dataplane", "mock", "dataplane driver: mock or vpp")
	dpConfig := flag.String("dataplane-config", "", "driver settings, k=v comma separated; see the driver package for its keys")
	rtName := flag.String("routing", "none", "routing stack: none, mock or frr (ADR 0038)")
	rtConfig := flag.String("routing-config", "", "routing driver settings, k=v comma separated; see internal/routing for its keys")
	profileListen := flag.String("profile-listen", "", "pprof listen address with block and mutex profiling on, plain HTTP (design/cp-performance-and-logging.md); empty disables")
	logLevel := slog.LevelInfo
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "log level: debug, info, warn or error; per-event detail is debug (design/cp-performance-and-logging.md)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("osvbng-up %s\n", version)
		return
	}

	// SIGTERM ends the process through main, not through the default
	// action: the deferred closes run and a coverage-instrumented lab
	// binary writes its counters (ADR 0027). VPP is not ours to stop
	// here; it runs detached and the next agent life adopts it (ADR
	// 0022).
	//
	// Taken before anything that has a deferred close, so that it is
	// given back after them all: a host's unit sends SIGTERM to the
	// agent and to its supervisor, which sends it on, and the second
	// one killed the agent in the middle of closing its mirror.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := logging.New(os.Stderr, logLevel)
	defer logger.Close()
	log := logger.Logger
	if *profileListen != "" {
		prof, err := profiling.Serve(*profileListen)
		if err != nil {
			log.Error("profiling", "err", err)
			return
		}
		defer prof.Close()
	}

	// The mirror opens first: the agent resumes from it, and the
	// driver's first epoch callback decides against it whether the
	// dataplane is adopted or reprogrammed (ADR 0022).
	mirror, err := agent.OpenMirror(log, *dataDir)
	if err != nil {
		log.Error("mirror", "err", err)
		return
	}
	defer mirror.Close()

	// The driver reports each attach with the dataplane's identity.
	// A new dataplane life is reprogrammed from the mirror inside the
	// callback, then the association is dropped so the CP full-syncs
	// and audits the result; an adopted dataplane needs neither.
	var a *agent.Agent
	var conn *grpc.ClientConn
	sciRun, resync := agent.Resyncable(func(ctx context.Context) error { return a.Run(ctx, conn) })
	driver, err := dataplane.Open(log, *dpName, *dpConfig, func(identity string) {
		if a.OnDataplaneEpoch(identity) {
			log.Info("dataplane epoch started, resyncing")
			resync()
		}
	}, func() { a.GroupsChanged() }, func() { a.PortsChanged() }, func(e *upv1.SessionEvent) { a.ReportSessionEvent(e) })
	if err != nil {
		log.Error("dataplane", "err", err)
		return
	}
	// A stack answering for a protocol the Hello left out
	// re-associates, as the dataplane does above.
	rt, err := routing.Open(log, *rtName, *rtConfig, func() {
		if a.RoutingChanged() {
			resync()
		}
	})
	if err != nil {
		log.Error("routing", "err", err)
		return
	}

	dp := dataplane.Logged(log, driver)
	a = agent.New(log, *nodeID, *logicalUP, dp, mirror)
	a.FaultWindow = *faultWindow
	if rt != nil {
		rt = routing.Logged(log, rt)
		a.SetRouting(rt)
		go agent.Retry(ctx, log, "routing", time.Second, rt.Run)
	}
	go a.WatchFaults(ctx)

	conn, err = agent.Dial(*cpAddr)
	if err != nil {
		log.Error("dial", "err", err)
		return
	}
	defer conn.Close()

	cpriConn, err := agent.Dial(*cpriAddr)
	if err != nil {
		log.Error("dial cpri", "err", err)
		return
	}
	defer cpriConn.Close()

	log.Info("osvbng-up starting", "version", version, "cp", *cpAddr,
		"cpri", *cpriAddr, "node", *nodeID, "logical_up", *logicalUP,
		"dataplane", *dpName, "applied_generation", a.AppliedGeneration(),
		"dataplane_epoch", a.DataplaneEpoch())

	// The driver owns both directions of the punt leg: its channel feeds
	// the CPRi client, and it is the client's inject sink. Nothing here
	// touches a punt transport (up-contract.md, driver punt boundary).
	cpriClient := cpri.NewClient(log, *logicalUP, dp.Punts(), dp)
	go agent.Retry(ctx, log, "cpri", time.Second, func(ctx context.Context) error {
		return cpriClient.Run(ctx, cpriConn)
	})

	// A UP that has never synced starts its dataplane after its first
	// sync, with the CP's launch settings (ADR 0048 point 9).
	go func() {
		select {
		case <-a.Synced():
		case <-ctx.Done():
			return
		}
		// A dataplane life counts as healthy after two minutes; one that
		// dies sooner backs off up to 30 s, and how it ended reaches the
		// CP in the next StatusReport.
		agent.RetryHealthy(ctx, log, "dataplane", time.Second, dataplane.HealthyLife, func(ctx context.Context) error {
			return a.RunDataplane(ctx, dp.Run)
		})
	}()

	agent.Retry(ctx, log, "sci", time.Second, sciRun)
	log.Info("osvbng-up stopping")
}
