// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/grpc"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/httpaaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/radius"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/component"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dataformat"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/gnmi"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw/line"
	"github.com/veesix-networks/osvbng/internal/cp/l2tp"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/cp/metrics"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netconf"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/replica"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/system"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/cpri"
	"github.com/veesix-networks/osvbng/internal/journal"
	"github.com/veesix-networks/osvbng/internal/kube"
	"github.com/veesix-networks/osvbng/internal/logging"
	"github.com/veesix-networks/osvbng/internal/profiling"
	"github.com/veesix-networks/osvbng/internal/sdnotify"
)

var version = "dev"

func main() {
	listen := flag.String("listen", ":9500", "SCi listen address")
	cpriListen := flag.String("cpri-listen", ":9501", "CPRi listen address (separate connection per ADR 0010)")
	gnmiListen := flag.String("gnmi-listen", "127.0.0.1:9339", "gNMI listen address (ADR 0019)")
	gnmiCert := flag.String("gnmi-cert", "", "gNMI TLS certificate file; TLS is mandatory off loopback (gNMI 3.1)")
	gnmiKey := flag.String("gnmi-key", "", "gNMI TLS key file")
	gnmiClientCA := flag.String("gnmi-client-ca", "", "gNMI client CA bundle (PEM); with it every client presents a certificate it verifies against (gNMI 3.1 mutual authentication)")
	gnmiUsers := flag.String("gnmi-users", "", "gNMI credentials file: user:password or token:value:principal per line")
	metricsListen := flag.String("metrics-listen", "127.0.0.1:9502", "Prometheus /metrics listen address, plain HTTP (ADR 0044 point 9); empty disables")
	gnmiInsecure := flag.Bool("gnmi-insecure-loopback", false, "allow a plaintext gNMI listener, on a loopback address only (dev rig)")
	netconfListen := flag.String("netconf-listen", ":830", "NETCONF over SSH listen address (rfc6242, ADR 0061); served only with -netconf-host-key")
	netconfHostKey := flag.String("netconf-host-key", "", "NETCONF SSH host key, a PEM private key the operator generated once; without it the NETCONF listener is off")
	netconfUsers := flag.String("netconf-users", "", "NETCONF password users: the gNMI credentials file's user:password lines (the same file as -gnmi-users may be given to both); its own flag so the loopback gNMI listener stays unauthenticated when only NETCONF has passwords")
	netconfKeys := flag.String("netconf-authorized-keys-dir", "", "directory of OpenSSH authorized_keys files, one per NETCONF user named by the user; passwords come from -netconf-users")
	dataDir := flag.String("data", "osvbng-cp-data", "journal directory (ADR 0011)")
	configStore := flag.String("config-store", "file", "where configuration generations persist: file (under -data), kubernetes (Secrets in the pod's namespace, ADR 0050) or journal (records in the shard's journal, shipped to a follower; ADR 0090)")
	configInstance := flag.String("config-instance", "osvbng-cp", "kubernetes store: the instance naming the Secrets <instance>-gen-<n> and their label")
	configRetain := flag.Int("config-retain", 50, "configuration generations kept in the store")
	configSeed := flag.String("config-seed", "", "JSON_IETF tree committed as generation 1 when the store holds none, ignored after (ADR 0050 point 4)")
	auditInterval := flag.Duration("audit-interval", 5*time.Minute, "SCi digest audit cadence per UP (ADR 0010)")
	upFaultWindow := flag.Duration("up-fault-window", 15*time.Minute, "how long a UP may be silent before its sessions are dropped (TR-459 R-174, ADR 0026); 0 disables")
	heartbeatInterval := flag.Duration("sci-heartbeat-interval", time.Second, "SCi heartbeat period per UP (ADR 0010); 0 sends none and any stream end is a lost member at once")
	heartbeatMisses := flag.Int("sci-heartbeat-misses", 3, "heartbeat intervals with nothing from a UP before its association is declared down (ADR 0010, ADR 0046)")
	shardID := flag.String("shard", "shard-0", "shard id")
	leaseMode := flag.String("lease", "none", "the shard's leader-election lock (ADR 0055): none leads at once; kubernetes runs as a candidate for the Lease <config-instance>-<shard> in the pod's namespace and leads only while it holds it; pair leads while two of three voters, this CP, its peer and a witness, grant it (ADR 0090)")
	leaseVoters := flag.String("lease-voters", "", "lease pair: the two other voters as host:port, comma separated, the peer CP's -lease-vote-listen and the witness's")
	leaseVoteListen := flag.String("lease-vote-listen", ":9504", "lease pair: where this CP serves its own vote, from its start")
	leaseWitness := flag.String("lease-witness", "", "run as a pair's witness on this listen address and nothing else: the third vote of ADR 0090, its terms file under -data")
	leaseDuration := flag.Duration("lease-duration", 15*time.Second, "lease: how long a candidate waits without an observed change before it may acquire (client-go's LeaseDuration)")
	leaseRenewDeadline := flag.Duration("lease-renew-deadline", 10*time.Second, "lease: how long the leader retries a renew before it stops leading and exits (RenewDeadline)")
	leaseRetryPeriod := flag.Duration("lease-retry-period", 2*time.Second, "lease: the wait between attempts (RetryPeriod)")
	replicaName := flag.String("replica-name", "", "lease: this replica's name in the Lease, a name the other replicas resolve (the pod's name under its headless Service in the chart); empty is the hostname")
	shipListen := flag.String("ship-listen", ":9503", "lease: the journal shipping listener of a leader (ADR 0055 point 3); a follower dials the Lease's holder on this port")
	redisAddr := flag.String("redis", "127.0.0.1:6379", "Redis address for the shard's per-subscriber-key lock (ADR 0031); unreachable refuses new admissions until it returns")
	profileListen := flag.String("profile-listen", "", "pprof listen address with block and mutex profiling on, plain HTTP (design/cp-performance-and-logging.md); empty disables")
	logLevel := slog.LevelInfo
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "log level: debug, info, warn or error; per-event detail is debug (design/cp-performance-and-logging.md)")
	convertDataTo := flag.Int("convert-data-to", 0, "convert the data under -data to this earlier data format and exit, for a rollback of the packages to a release that reads it (ADR 0098 point 7); the control plane must not be running on the data")
	checkConfig := flag.Bool("check-config", false, "check that the running configuration in the config store loads under this release's schema and passes its checks, and exit, for `osvbng update` before it installs this release (#860); the control plane must not be running on the data")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("osvbng-cp %s\n", version)
		return
	}

	logger := logging.New(stderr, logLevel)
	defer logger.Close()
	log := logger.Logger
	fatal := func(what string, err error) {
		log.Error(what, "err", err)
		logger.Close()
		exit(1)
	}
	if *profileListen != "" {
		prof, err := profiling.Serve(*profileListen)
		if err != nil {
			fatal("profiling", err)
		}
		defer prof.Close()
	}
	// The witness opens nothing of a CP (ADR 0090 point 5, CPP-9).
	if *leaseWitness != "" {
		wctx, wstop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer wstop()
		if err := replica.RunWitness(wctx, log, *leaseWitness, *dataDir, *leaseDuration); err != nil {
			fatal("witness", err)
		}
		return
	}
	// The way back for a rollback of the packages: each format's step
	// belongs to the package whose records changed.
	if *convertDataTo != 0 {
		err := dataformat.Back(*dataDir, *convertDataTo, func(from int) error {
			if from != 2 { // covskip: Back hands over the formats above the one asked for up to dataformat.Current, which is 2
				return dataformat.StepBack(from)
			}
			j, err := journal.Open(*dataDir)
			if err != nil {
				return err
			}
			return errors.Join(l2tp.ToFormat1(j, log), j.Sync(), j.Close())
		})
		if err != nil {
			fatal("convert data", err)
		}
		log.Info("data converted", "format", *convertDataTo)
		return
	}
	// Before the format check: the data may be a later release's,
	// which this one reads only after the conversion that follows.
	if *checkConfig {
		var jl config.JournalLog
		if *configStore == "journal" {
			cj, err := journal.Open(*dataDir)
			if err != nil {
				fatal("open journal", err)
			}
			defer cj.Close()
			jl = cj
		}
		store, err := config.OpenStore(log, *configStore, filepath.Join(*dataDir, "config"), *configInstance, *configRetain, jl)
		if err != nil {
			fatal("config store", err)
		}
		schema, err := builtin.Schema()
		if err != nil { // covskip: the modules are compiled in, and a build whose modules do not load fails internal/cp/builtin's tests
			fatal("schema", err)
		}
		if err := config.CheckStored(schema, builtin.Verifiers(), store); err != nil {
			fatal("check config", err)
		}
		log.Info("the running configuration loads under this release and passes its checks")
		return
	}
	// Before anything reads the directory: a CP put back on data a
	// later release wrote must not open it (ADR 0098 point 7).
	if err := dataformat.Check(*dataDir); err != nil {
		fatal("data format", err)
	}
	j, err := journal.Open(*dataDir)
	if err != nil {
		fatal("open journal", err)
	}
	defer j.Close()
	j.Logger = log

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The root context ends with a cause: a signal (nil) is a graceful
	// stop that releases the Lease; the Lease's loss (replica.ErrLost)
	// is the deposed leader's exit (ADR 0055 point 6).
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)

	// The gate (ADR 0055 point 2; design/cp-takeover.md "The pieces"):
	// with a Lease the replica is a follower until it holds it, serving
	// nothing but its metrics, and the start sequence below is the
	// takeover as much as the first start.
	candidacy, err := replica.Enabled(*leaseMode, *configStore)
	if err != nil {
		fatal("lease", err)
	}
	var cand replica.Leader
	if candidacy {
		if *replicaName == "" {
			*replicaName, _ = os.Hostname()
		}
		opts := replica.Options{Lease: replica.Name(*configInstance, *shardID), Identity: *replicaName,
			LeaseDuration: *leaseDuration, RenewDeadline: *leaseRenewDeadline, RetryPeriod: *leaseRetryPeriod}
		if *leaseMode == "pair" {
			// This CP's own vote is served for its whole life, following
			// or leading, and stopped last (ADR 0090 point 1).
			_, votePort, _ := net.SplitHostPort(*leaseVoteListen)
			others, err := replica.DialVoters(*leaseVoters, net.JoinHostPort(*replicaName, votePort))
			if err != nil {
				fatal("lease", err)
			}
			voter, err := replica.NewVoter(log, filepath.Join(*dataDir, replica.TermsFile), *leaseDuration)
			if err != nil {
				fatal("lease", err)
			}
			stopVotes, _, err := replica.ServeVotes(log, *leaseVoteListen, voter)
			if err != nil {
				fatal("lease", err)
			}
			defer stopVotes()
			cand, err = replica.NewPair(log, append([]leasev1.LeaseVoteServiceClient{replica.LocalVoter(voter)}, others...), opts)
			if err != nil {
				fatal("lease", err)
			}
		} else {
			api, err := kube.InCluster(kube.ServiceAccountDir)
			if err != nil {
				fatal("lease api", err)
			}
			cand, err = replica.New(log, api, opts)
			if err != nil {
				fatal("lease", err)
			}
		}
		var following *metrics.Listener
		if *metricsListen != "" {
			following = metrics.NewListener(*metricsListen, cand.Collector())
			if err := following.Start(ctx); err != nil {
				fatal("metrics listen", err)
			}
		}
		// The shipping client runs beside the candidate: the holder's
		// journal arrives on this replica's disk until it leads (ADR
		// 0055 point 3), and the takeover below restores from it.
		_, shipPort, err := net.SplitHostPort(*shipListen)
		if err != nil {
			fatal("ship listen", err)
		}
		shipCtx, stopShipping := context.WithCancel(ctx)
		shipped := make(chan struct{})
		go func() {
			defer close(shipped)
			replica.NewClient(log, j, *replicaName, shipPort, func() string { return cand.State().Holder }, *leaseRetryPeriod).Run(shipCtx)
		}()
		log.Info("osvbng-cp following", "version", version, "lease", replica.Name(*configInstance, *shardID), "replica", *replicaName,
			"metrics", listenerAddr(following))
		// A replica that follows another is as ready as it gets: its
		// vote is served and its journal arrives. The host's tools read
		// the unit, not gNMI, which a follower does not serve (ADR
		// 0108). One that finds the Lease free leads instead, and says
		// so below once it has converged.
		go func() {
			following := func() bool { return cand.State().Following() }
			if err := sdnotify.ReadyWhen(shipCtx, following, 200*time.Millisecond, "following"); err != nil && shipCtx.Err() == nil {
				log.Warn("telling the service manager", "err", err)
			}
		}()
		err = cand.Acquire(ctx)
		stopShipping()
		<-shipped
		if err != nil {
			log.Info("osvbng-cp stopping while following")
			return
		}
		if following != nil {
			following.Stop(context.Background())
		}
		// The term before the first record of this lead (point 4).
		if err := replica.WriteTerm(j, cand.State().Term); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
			fatal("write term", err)
		}
		go func() {
			if err := cand.Renew(ctx); err != nil {
				end(err)
			}
		}()
	}

	srv, err := cp.NewServer(log, *shardID, j)
	if err != nil { // covskip: a journal that opened replays; a corrupt record is the cp package's test, not a flag
		fatal("recover state", err)
	}
	srv.AuditInterval = *auditInterval
	srv.UpFaultWindow = *upFaultWindow
	srv.HeartbeatInterval = *heartbeatInterval
	srv.HeartbeatMisses = *heartbeatMisses

	// Components on the bus (rule 7, ADR 0016): the config component
	// first, then the frontends that serve it. Registration order is
	// the dependency order and the only documentation of it.
	b := bus.NewLocal(log, 256)
	// Stats reports arrive in waves the size of a storm (bus.QueueFor;
	// Brandon, 2026-10-28): 16384 holds a 4000-session release wave's
	// final reports several times over.
	b.QueueFor(bus.TopicSessionStats, 16384)
	defer b.Close()
	orch := component.NewOrchestrator(log)
	identity := &system.Identity{}
	// A nil interface, not a nil candidate in one: single without a Lease.
	var rep system.Replica
	if cand != nil {
		rep = cand
	}
	// Generations persist so a restart keeps the configuration that
	// placed the entities: beside the journal on the file store, as
	// Secrets in the CP's namespace under Kubernetes (ADR 0050 point 2),
	// in the journal itself on a pair, which ships them (ADR 0090).
	persist, err := config.OpenStore(log, *configStore, filepath.Join(*dataDir, "config"), *configInstance, *configRetain, j)
	if err != nil {
		fatal("config persistence", err)
	}
	// The nat component's pool keys live in the journal (ADR 0062 point
	// 7) and the reconciler renders them, so the store is built before
	// the component and replayed before the first commit.
	natKeys := nat.NewKeys(j)
	if err := natKeys.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the nat package's test
		fatal("restore nat pool keys", err)
	}
	// rfc7422 3's configuration record: at the commits that change a
	// deterministic pool through the reconciler, daily through Run.
	natRecorder := nat.NewRecorder(log)
	// The IPFIX export (ADR 0062 point 12): the event log in the journal,
	// replayed for its next sequence before anything can write one; the
	// exporter's runs follow the committed collectors; the static
	// mappings' store is bound to the allocator below.
	natEvents := nat.NewEvents(log, j)
	if err := natEvents.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the nat package's test
		fatal("restore nat events", err)
	}
	natRecorder.SetEvents(natEvents)
	natExporter := nat.NewExporter(log, j, natEvents)
	natStatic := nat.NewStatic()
	cfg, err := config.New(log, b, config.ComponentOptions{Persistence: persist},
		system.Registration(identity, rep), userplanes.Registration(srv), netinst.Registration(srv), access.Registration(srv),
		routing.Registration(srv), pipeline.Registration(), ipam.Registration(), aaa.Registration(), radius.Registration(), httpaaa.Registration(),
		ipoe.Registration(), ppp.Registration(), pppoe.Registration(), l2tp.Registration(), l2gw.Registration(), qos.Registration(srv), nat.Registration(srv, natKeys, natRecorder, natExporter, natStatic), netconf.Registration())
	if err != nil { // covskip: the modules are compiled in and the config package tests their load
		fatal("config component", err)
	}
	// The seed is generation 1 on an empty store and nothing after
	// (ADR 0050 point 4); it commits before anything is built over the
	// datastore, so the first start sees the same running tree a
	// restart does.
	if *configSeed != "" {
		g, err := cfg.Datastore().SeedFile(*configSeed)
		if err != nil {
			fatal("config seed", err)
		}
		if g != nil {
			log.Info("configuration seeded", "generation", g.Number, "file", *configSeed)
		} else {
			log.Info("configuration seed ignored: the store holds generations", "file", *configSeed)
		}
	}
	creds, auth, err := gnmi.Setup(*gnmiListen, *gnmiCert, *gnmiKey, *gnmiClientCA, *gnmiUsers, *gnmiInsecure)
	if err != nil {
		fatal("gnmi", err)
	}
	gsrv := gnmi.New(log, cfg.Datastore(), gnmi.Options{Target: identity.Name, Auth: auth, Bus: b, Show: srv.Show, State: cfg, Actions: cfg})
	comps := []component.Component{cfg, gnmi.NewListener(gsrv, *gnmiListen, creds)}
	// The NETCONF frontend (ADR 0061): the second frontend over the same
	// datastore, assembly and actions, on when the host key is given;
	// its two IETF state trees join the providers.
	ncCfg, err := netconf.Setup(*netconfHostKey, *netconfUsers, *netconfKeys)
	if err != nil {
		fatal("netconf", err)
	}
	if ncCfg != nil {
		nsrv := netconf.New(log, cfg.Datastore(), netconf.Options{Users: ncCfg.Users, AuthorizedKeysDir: ncCfg.AuthorizedKeysDir, State: cfg, Actions: cfg, Bus: b})
		if err := cfg.AddProviders(nsrv.StateProviders()...); err != nil { // covskip: the prefixes are the frontend's own modules', compiled in
			fatal("netconf state providers", err)
		}
		comps = append(comps, netconf.NewListener(nsrv, *netconfListen, ncCfg.HostKey))
	}
	// The leader ships its journal to the followers (ADR 0055 point 3):
	// the shipper reads the state epoch the server just minted or
	// loaded, and its followers are the replica state's.
	var shipper *replica.Shipper
	if cand != nil {
		shipper = replica.NewShipper(log, j)
		cand.SetShipper(shipper)
	}
	// The Prometheus reader over the same assembly (ADR 0044 point 9),
	// with the replica's own collectors beside it when there is one.
	var scrape *metrics.Listener
	if *metricsListen != "" {
		collector, err := metrics.NewCollector(cfg)
		if err != nil { // covskip: the sources are compiled in and the metrics package checks them against the product's schema
			fatal("metrics collector", err)
		}
		if cand != nil {
			scrape = metrics.NewListener(*metricsListen, collector, cand.Collector(), shipper.Collector())
		} else {
			scrape = metrics.NewListener(*metricsListen, collector)
		}
		comps = append(comps, scrape)
	}
	for _, c := range comps {
		if err := orch.Register(c); err != nil { // covskip: two fixed component names cannot collide
			fatal("register component", err)
		}
	}
	// Providers behind the stage interfaces (DH4-26): the aaa component
	// authenticates by the profile's policy, the ipam component
	// allocates from the pools and replays its lease records before
	// the first punt can arrive (ADR 0031 point 6).
	allocator := ipam.New(log, cfg.Datastore(), j)
	if _, err := allocator.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the ipam package's test, not a flag
		fatal("restore leases", err)
	}
	var pipe *pipeline.Pipeline
	var punts *pipeline.PuntWorkers
	var tunnels *l2tp.Component
	cpriSrv := cpri.NewServer(log, func(logicalUP string, frame *cpriv1.UpFrame) {
		// Tunnel control is not a subscriber frame (ADR 0071 point 1):
		// the l2tp component takes it here, in the stream's order, and
		// everything else goes to the punt workers, which would spread
		// one tunnel's messages over several of them.
		if !tunnels.HandleFrame(logicalUP, frame) {
			punts.Handle(logicalUP, frame)
		}
		if log.Enabled(context.Background(), slog.LevelDebug) {
			log.Debug("punt", cpri.PuntAttrs(logicalUP, frame)...)
		}
	})
	// The per-key lock is the shard's Redis (ADR 0031 point 5); the
	// pipeline's records replay before the first punt, and the
	// server's own session drops reach it over the bus (RS-12), which
	// is why the bus and the subscription are in place before the
	// fault watcher can drop anything.
	locker := lock.New(*redisAddr, *shardID)
	defer locker.Close()
	authn := aaa.New(log, cfg.Datastore())
	// The ipoe frontend keeps a relayed request's transaction in the
	// same Redis as the lock (ADR 0039; design/dhcpv4-relay-and-proxy.md).
	ipoeFe := ipoe.New(log, cfg.Datastore(), *redisAddr, *shardID)
	defer ipoeFe.Close()
	pipe = pipeline.New(log, srv, cpriSrv, cfg.Datastore(), j, locker, authn, allocator, ipoeFe)
	// The nat component's block allocator (ADR 0062 point 8), its
	// mapping records replayed before the sessions are restored over
	// them and before the first punt can allocate.
	natAlloc := nat.NewAllocator(log, cfg.Datastore(), j, natKeys)
	if _, err := natAlloc.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the nat package's test
		fatal("restore nat mappings", err)
	}
	natAlloc.SetEvents(natEvents)
	natStatic.Bind(natAlloc, srv)
	pipe.SetNatAllocator(natAlloc)
	// Punts across 32 workers of 2,048 frames each (pipeline.PuntWorkers):
	// concurrency across subscriber keys, one key's frames in order. A
	// new frame is taken into the first 256 of a queue, as before ADR
	// 0099; the depth beyond is for what continues or ends a session.
	punts = pipeline.NewPuntWorkers(log, pipe.HandlePunt, 32, 2048)
	pipe.CountPuntDrops(punts)
	pipe.CountInjectDrops(cpriSrv.Dropped)
	// The RADIUS and HTTP providers are the aaa service's third and
	// fourth identities and its two accounting senders (ADR 0033 point
	// 3; ADR 0054 point 4: the service is the pipeline's one accounting
	// provider and dispatches by the policy's selection); their
	// acknowledgements come back to the core, so they are built over it
	// and bound before the restore hands them the pending records.
	rad := radius.NewProvider(log, cfg.Datastore(), pipe)
	authn.Register("RADIUS", rad)
	authn.RegisterAccounting(rad)
	web := httpaaa.NewProvider(log, cfg.Datastore(), pipe)
	authn.Register("HTTP", web)
	authn.RegisterAccounting(web)
	pipe.SetAccounting(authn)
	// The dynamic authorization server beside the provider, over the
	// core's Disconnect (ADR 0045 point 1).
	das := radius.NewDAS(log, rad, pipe)
	// The pppoe frontend injects its goodbye and ends sessions from its
	// own timers through the pipeline, so it is built over it and
	// registered before the restore hands it the sessions it withdraws
	// (ADR 0032 point 2).
	pppoeFe := pppoe.New(log, cfg.Datastore(), pipe)
	// DHCPv6 relayed from inside a PPP session keeps its transaction in
	// the same Redis (ADR 0106 point 4), one set of records for the
	// pppoe frontend and the LNS.
	pppTx := dhcpv6.NewTransactions(*redisAddr, *shardID)
	defer pppTx.Close()
	pppoeFe.SetTransactions(pppTx)
	pipe.Register(pppoeFe)
	// The L2GW frontend (ADR 0091 point 5): a trigger on an armed
	// circuit makes a line; registered before the restore, which
	// restores its lines and hands it their endings.
	pipe.Register(line.New(log, cfg.Datastore(), pipe))
	// The l2tp component (ADR 0071): the pipeline's handoff provider
	// for L2TP, registered before the restore, whose withdrawals
	// release through it; the LOCAL identity answers with the tunnel
	// set the component reads for a user (ADR 0075 point 6).
	tunnels = l2tp.New(log, cfg.Datastore(), pipe, srv, j, version)
	pipe.RegisterHandoff(tunnels)
	authn.SetUserTunnels(tunnels.UserTunnels)
	rad.SetHandsOff(pipe.HandsOff)
	// The component is also the frontend of the L2TP access protocol
	// (ADR 0071 point 2): the sessions of the calls its tunnel groups
	// accept, registered before the restore like the pppoe frontend.
	lnsFe := tunnels.ServeLNS()
	lnsFe.SetTransactions(pppTx)
	pipe.Register(lnsFe)
	// The subscribers tree (ADR 0044; design/operational-state.md "The
	// subscribers tree"): the core's entries first, then the blocks the
	// ipam, ipoe, pppoe and radius modules fill under them, all built
	// over the core's records and added before any reader starts.
	providers := []config.StateProvider{pipe.StateProvider(), allocator.StateProvider(pipe), ipoe.NewStateProvider(pipe), pppoe.NewStateProvider(pipe), l2tp.NewStateProvider(pipe), radius.NewStateProvider(pipe),
		// The modules' own state (#229, ADR 0044 point 7): the core's,
		// the frontends' and the provider's counters and drops, the
		// relay's per-server list, the pools' occupancy.
		pipe.StatisticsProvider(), ipoeFe.StateProvider(), pppoeFe.StateProvider(), tunnels.StateProvider(), rad.StateProvider(), das.StateProvider(), web.StateProvider()}
	providers = append(providers, allocator.PoolProviders()...)
	providers = append(providers, natAlloc.StateProvider(), natExporter.StateProvider(), natStatic.StateProvider())
	if err := cfg.AddProviders(providers...); err != nil { // covskip: the prefix is the module's own and compiled in
		fatal("state providers", err)
	}
	// The operator's actions (ADR 0044 point 8): the core's two, the
	// radius module's accounting clear over the core, the access
	// module's announce, the user-planes module's dataplane restart
	// (ADR 0049) over the association server and the nat module's
	// reverse function (ADR 0062 point 2) over the allocator, and the
	// access module's rebalance (ADR 0065 point 7) over the balanced
	// groups' writer, which reads the members from the association
	// server and the sessions by group from the core.
	balancer := access.NewBalancer(log, cfg.Datastore(), srv, pipe)
	if err := cfg.AddActions(pipe.ClearAction(), pipe.ClearCircuitAction(), radius.ClearAccountingAction(pipe),
		access.AnnounceAction(srv), balancer.RebalanceAction(), userplanes.RestartAction(srv), natAlloc.ReverseAction(), tunnels.ClearAction()); err != nil { // covskip: the paths are the modules' own and compiled in
		fatal("actions", err)
	}
	pipe.SetBus(b)
	rad.SetBus(b)
	web.SetBus(b)
	// The ipoe frontend narrows its sessions when a profile stops
	// serving a family (ADR 0040 point 3; design/dhcpv6-ipoe.md, the
	// family toggle), which takes the core and every commit.
	ipoeFe.SetCore(pipe)
	b.Subscribe(bus.TopicConfigCommitted, ipoeFe.OnCommitted)
	// A circuit removed by a commit takes its sessions with it.
	b.Subscribe(bus.TopicConfigCommitted, pipe.OnCommitted)
	if _, _, err := pipe.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the pipeline package's test, not a flag
		fatal("restore sessions", err)
	}
	// The tunnels after the sessions (ADR 0070 point 5): a resumed
	// tunnel takes its established calls from the restored contexts.
	if err := tunnels.Restore(); err != nil { // covskip: a journal that opened replays; a corrupt record is the l2tp package's test
		fatal("restore tunnels", err)
	}
	srv.Bus = b
	b.Subscribe(bus.TopicSessionsDropped, pipe.OnSessionsDropped)
	b.Subscribe(bus.TopicSessionEvents, pipe.OnSessionEvent)
	b.Subscribe(bus.TopicSessionRejected, pipe.OnSessionRejected)
	b.Subscribe(bus.TopicSessionStats, pipe.OnSessionStats)
	promoter := access.NewPromoter(log, cfg.Datastore(), srv, b)
	promoter.SetReconcile(cfg.Reconcile)
	b.Subscribe(bus.TopicUpStatus, promoter.OnUpStatus)
	b.Subscribe(bus.TopicUpStatus, natAlloc.OnUpStatus)
	b.Subscribe(bus.TopicUpLost, promoter.OnUpLost)
	b.Subscribe(bus.TopicUpStatus, balancer.OnUpStatus)
	b.Subscribe(bus.TopicConfigCommitted, balancer.OnCommitted)
	go srv.WatchFaults(ctx)
	if err := orch.Start(ctx); err != nil { // covskip: the config component's Start never fails, the gNMI listener's address was checked by gnmi.Setup, and the listeners' bind failures are their packages' tests
		fatal("start components", err)
	}
	if err := orch.WaitReady(ctx); err != nil { // covskip: both components signal ready inside Start
		fatal("components ready", err)
	}

	go pipe.Run(ctx)
	go punts.Run(ctx)
	go pppoeFe.Run(ctx)
	go lnsFe.Run(ctx)
	go tunnels.Run(ctx)
	go rad.Run(ctx)
	go web.Run(ctx)
	go das.Run(ctx)
	go natRecorder.Run(ctx, cfg.Datastore(), time.After)
	go natExporter.Run(ctx)
	defer natExporter.Stop()

	cpriLis, err := net.Listen("tcp", *cpriListen)
	if err != nil {
		fatal("cpri listen", err)
	}
	cg := grpc.NewServer(contract.ServerKeepalive())
	cpriSrv.Register(cg)
	go func() {
		// A server stopped before its goroutine reached Serve answers
		// ErrServerStopped, where one stopped while serving answers
		// nil: a CP told to stop as it starts must not exit 1 for it
		// (the ship server's did, in a test that ends at once).
		if err := cg.Serve(cpriLis); err != nil && !errors.Is(err, grpc.ErrServerStopped) { // covskip: Serve fails only if the listener breaks under it
			fatal("cpri serve", err)
		}
	}()

	// The ship port, a leader's alone: a follower listens on nothing
	// but its metrics (ADR 0055 point 2).
	var sg *grpc.Server
	shipAddr := ""
	if shipper != nil {
		shipLis, err := net.Listen("tcp", *shipListen)
		if err != nil {
			fatal("ship listen", err)
		}
		sg = grpc.NewServer(replica.ShipServerKeepalive())
		shipper.Register(sg)
		go func() {
			if err := sg.Serve(shipLis); err != nil && !errors.Is(err, grpc.ErrServerStopped) { // covskip: as above
				fatal("ship serve", err)
			}
		}()
		shipAddr = shipLis.Addr().String()
	}

	lis, err := net.Listen("tcp", *listen)
	if err != nil {
		fatal("listen", err)
	}
	// Stop returns only once every association handler has ended: an
	// association's end writes its last-seen instant, and the journal
	// closes after the stop (seen as a pebble panic at a test's close).
	g := grpc.NewServer(grpc.WaitForHandlers(true), contract.ServerKeepalive())
	srv.Register(g)
	go func() {
		if err := g.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) { // covskip: as above
			fatal("serve", err)
		}
	}()
	log.Info("osvbng-cp serving", "version", version, "listen", lis.Addr().String(),
		"cpri", cpriLis.Addr().String(), "gnmi", *gnmiListen, "metrics", listenerAddr(scrape), "ship", shipAddr, "shard", *shardID)
	// A leader is ready once every component has applied the running
	// configuration: what `osvbng update` waits for before it keeps a
	// release (ADR 0108).
	go func() {
		if err := sdnotify.ReadyWhen(ctx, cfg.Converged, 200*time.Millisecond, "leading"); err != nil && ctx.Err() == nil {
			log.Warn("telling the service manager", "err", err)
		}
	}()

	// Shutdown in reverse: SCi and CPRi stop accepting, then the
	// components stop in reverse registration order.
	<-ctx.Done()
	lost := errors.Is(context.Cause(ctx), replica.ErrLost)
	log.Info("osvbng-cp stopping", "lease_lost", lost)
	// The SCi associations and CPRi streams live as long as the UPs
	// do, so a graceful stop alone never returns while a UP is up and
	// the kubelet's grace period would end in SIGKILL (and the lab's
	// coverage counters would never be written). Grace for in-flight
	// unary calls, then the streams are cut; the UPs re-associate with
	// the next CP life through their own retry. A deposed leader gets
	// no grace: its lead ended at the renew deadline and the voters may
	// grant another a lease's duration after its last renewal, so its
	// streams to the UPs are cut at once, before anything else stops
	// (ADR 0090 point 3; the association epoch fences what follows).
	if lost {
		g.Stop()
		cg.Stop()
	}
	stopped := make(chan struct{})
	go func() {
		g.GracefulStop()
		cg.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		g.Stop()
		cg.Stop()
	}
	// The followers' streams are cut; they come back for the next
	// leader's log.
	if sg != nil {
		sg.Stop()
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := orch.Stop(stopCtx); err != nil { // covskip: neither component's Stop returns an error
		log.Error("stop components", "err", err)
	}
	if cand == nil {
		return
	}
	// The deposed leader exits non-zero once nothing of its lead is
	// left running, so its supervisor starts it again as a follower;
	// a graceful stop releases the Lease now that the critical path is
	// finished (ADR 0055 point 6, CPT-4 and CPT-6).
	if lost {
		logger.Close()
		exit(2)
		return
	}
	if err := cand.Release(context.Background()); err != nil {
		log.Error("lease release", "err", err)
	}
}

// exit and stderr are os.Exit and os.Stderr, replaced by the tests
// that run main in process.
var (
	exit             = os.Exit
	stderr io.Writer = os.Stderr
)

// listenerAddr is the bound address of a metrics listener that may not
// exist.
func listenerAddr(l *metrics.Listener) string {
	if l == nil {
		return ""
	}
	return l.Addr()
}
