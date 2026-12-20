// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"layeh.com/radius"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2867"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/template"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Provider is the RADIUS identity of the aaa component (the
// Authenticate stage under a policy whose provider is RADIUS) and the
// pipeline's Accounting provider (ADR 0033 point 3): it sends and
// reports acknowledgements back, the core owns the record. The
// groups, servers and policy selections are read from the running
// tree once per generation; the servers' sockets and identifier
// spaces persist across generations, keyed by group and address, so a
// secret or schedule change is hitless.
type Provider struct {
	log *slog.Logger
	// Storm-shaped warnings and errors, one line per message per
	// interval (design/cp-performance-and-logging.md logging rule 4).
	sample *logging.Sampler
	ds     *config.Datastore
	core   pipeline.Acknowledger
	now    func() time.Time
	// unit is what the leaves' seconds are scaled by: a second, or
	// milliseconds under the tests so a schedule runs in a blink.
	unit time.Duration

	mu      sync.Mutex
	view    *view
	servers map[string]*server
	queue   map[string]*pending
	// counts is the group and policy counters by "<group>/refused",
	// "<group>/queue-overflow" and "policy/<name>/refused"; drops the
	// Accept attributes ignored by reason (ADR 0044 point 7, OS-38);
	// the per-server counters live on each server. Read by the
	// provider in state.go.
	counts map[string]uint64
	drops  map[string]uint64
	wake   chan struct{}
	// bus carries state.changed for a server marked dead or alive
	// (design/operational-state.md "The state.changed event"); nil
	// publishes nothing.
	bus bus.Bus
	// handsOff is the pipeline's handoff registry (ADR 0074 point 3): a
	// tunnel set is usable only when its Tunnel-Type has a provider.
	// Nil, no set is usable and an Accept with tunnel attributes is a
	// reject.
	handsOff func(tunnelType uint32) bool
}

// SetBus binds the bus the provider publishes state.changed on.
func (pr *Provider) SetBus(b bus.Bus) { pr.bus = b }

// SetHandsOff binds the registry the usable test asks (wiring).
func (pr *Provider) SetHandsOff(f func(tunnelType uint32) bool) { pr.handsOff = f }

// pending is one accounting record in the retry queue (research/
// radius.md "Accounting durability"; ADR 0033 points 3 to 5): a
// Start, one interim generation, a Stop or an On, walking its group's
// schedule, then backing off doubling from the group's first server's
// timeout to a cap between passes, forever, until acknowledged.
type pending struct {
	kind     pipeline.AckKind
	sc       *journalv1.SessionContext
	total    *upv1.SessionCounters
	group    string
	event    time.Time
	nextAt   time.Time
	backoff  time.Duration
	inFlight bool
	// sentOwn: the session's own Start or Stop was acknowledged and its
	// Tunnel-Link record is still to go (rfc2867 3.4, 3.5; ADR 0074
	// point 10). The link record rides on the session's record: it is
	// sent after it, to the same group, and the core is told of the
	// record only when both were acknowledged, so the journal's pending
	// state covers both and a replay or a repeated Stop sends neither
	// twice beyond what a retry of the record itself would.
	sentOwn bool
}

// linkStatus is the Tunnel-Link record a session's own record carries
// under the policy's tunnel-link-records, or 0 for none: a Start's and
// a Stop's of a session that runs through a tunnel.
func linkStatus(v *view, p *pending) rfc2866.AcctStatusType {
	if p.sc.GetTunnel() == nil || !v.policies[p.sc.GetAaaPolicy()].tunnelLinkRecords {
		return 0
	}
	switch p.kind {
	case pipeline.AckStart:
		return rfc2867.AcctStatusType_Value_TunnelLinkStart
	case pipeline.AckStop:
		return rfc2867.AcctStatusType_Value_TunnelLinkStop
	}
	return 0
}

// NewProvider builds the provider over the datastore and the core its
// acknowledgements go to. Registration with the aaa service and the
// pipeline is main's wiring.
func NewProvider(log *slog.Logger, ds *config.Datastore, core pipeline.Acknowledger) *Provider {
	return &Provider{log: log, sample: logging.NewSampler(log), ds: ds, core: core, now: time.Now, unit: time.Second, servers: map[string]*server{}, queue: map[string]*pending{},
		counts: map[string]uint64{}, drops: map[string]uint64{}, wake: make(chan struct{}, 1)}
}

// The running tree's groups, servers, policies and the names the
// Accept reader checks against, rendered once per generation.
type policyView struct {
	provider, authGroup, acctGroup, password, nasPortIDFormat string
	nasPortType                                               uint32
	tunnelLinkRecords                                         bool
}

type view struct {
	generation uint64
	groups     map[string]*group
	policies   map[string]policyView
	names      names
	interim    map[string]uint32 // service profile -> acct-interim-interval
	das        dasConfig
}

var (
	smPath        = config.MustParsePath("/subscriber-management")
	natPath       = config.MustParsePath("/nat")
	instancesPath = config.MustParsePath("/network-instances")
	qosPath       = config.MustParsePath("/qos")
)

func (pr *Provider) current() *view {
	// The tree is copied only when the generation moved.
	gen := pr.ds.RunningGeneration()
	pr.mu.Lock()
	if pr.view != nil && pr.view.generation == gen {
		v := pr.view
		pr.mu.Unlock()
		return v
	}
	pr.mu.Unlock()
	// A caller racing this one renders the same generation again, which
	// is harmless: the servers and their state live in pr.servers.
	tree, gen := pr.ds.Running()
	pr.mu.Lock()
	defer pr.mu.Unlock()
	var sm struct {
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name                string `json:"name"`
					AcctInterimInterval uint32 `json:"acct-interim-interval"`
				} `json:"config"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
		Ipv4Pools struct {
			Ipv4Pool []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
			} `json:"ipv4-pool"`
		} `json:"ipv4-pools"`
		Ipv6Pools struct {
			Ipv6Pool []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
			} `json:"ipv6-pool"`
		} `json:"ipv6-pools"`
		PdPools struct {
			PdPool []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
			} `json:"pd-pool"`
		} `json:"pd-pools"`
		AAA struct {
			Policies policiesConfig `json:"policies"`
			Radius   struct {
				DynamicAuthorization dasConfig           `json:"dynamic-authorization"`
				Dictionary           dictionaryConfig    `json:"dictionary"`
				AttributeMaps        attributeMapsConfig `json:"attribute-maps"`
				ServerGroups         struct {
					ServerGroup []struct {
						Config struct {
							Name                        string `json:"name"`
							NasIdentifier               string `json:"nas-identifier"`
							DeadTime                    uint32 `json:"dead-time"`
							RequireMessageAuthenticator bool   `json:"require-message-authenticator"`
							AttributeMap                string `json:"attribute-map"`
						} `json:"config"`
						Servers struct {
							Server []struct {
								Config struct {
									Address            string `json:"address"`
									AuthPort           uint16 `json:"auth-port"`
									AcctPort           uint16 `json:"acct-port"`
									SecretKey          string `json:"secret-key"`
									SourceAddress      string `json:"source-address"`
									BindInterface      string `json:"bind-interface"`
									Timeout            uint32 `json:"timeout"`
									RetransmitAttempts uint32 `json:"retransmit-attempts"`
									StatusServer       bool   `json:"status-server"`
								} `json:"config"`
							} `json:"server"`
						} `json:"servers"`
					} `json:"server-group"`
				} `json:"server-groups"`
			} `json:"radius"`
		} `json:"aaa"`
	}
	// The modules are compiled in and the path is the core's; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(smPath, &sm)
	// The nat module's pools (ADR 0062 point 10), the names an Accept's
	// or a CoA's Veesix-Nat-Pool is checked against.
	var natRoot struct {
		Pools struct {
			Pool []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
			} `json:"pool"`
		} `json:"pools"`
	}
	_ = tree.Decode(natPath, &natRoot)
	// The network instances and the qos module's policers and scheduler
	// profiles (ADR 0124), the names an Accept's or a CoA's instance and
	// QoS policy are checked against.
	type named struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
	}
	var instances struct {
		NetworkInstance []named `json:"network-instance"`
	}
	_ = tree.Decode(instancesPath, &instances)
	var qosRoot struct {
		Policers struct {
			Policer []named `json:"policer"`
		} `json:"policers"`
		SchedulerProfiles struct {
			SchedulerProfile []named `json:"scheduler-profile"`
		} `json:"scheduler-profiles"`
	}
	_ = tree.Decode(qosPath, &qosRoot)
	v := &view{generation: gen, groups: map[string]*group{}, policies: map[string]policyView{}, names: names{pools: map[string]bool{}, pools6: map[string]bool{}, pdPools: map[string]bool{}, profiles: map[string]bool{}, natPools: map[string]bool{},
		instances: map[string]bool{}, policers: map[string]bool{}, schedulers: map[string]bool{}}, interim: map[string]uint32{}}
	for _, ni := range instances.NetworkInstance {
		v.names.instances[ni.Config.Name] = true
	}
	for _, p := range qosRoot.Policers.Policer {
		v.names.policers[p.Config.Name] = true
	}
	for _, s := range qosRoot.SchedulerProfiles.SchedulerProfile {
		v.names.schedulers[s.Config.Name] = true
	}
	for _, p := range natRoot.Pools.Pool {
		v.names.natPools[p.Config.Name] = true
	}
	for _, p := range sm.Ipv6Pools.Ipv6Pool {
		v.names.pools6[p.Config.Name] = true
	}
	for _, p := range sm.PdPools.PdPool {
		v.names.pdPools[p.Config.Name] = true
	}
	maps := compileMaps(sm.AAA.Radius.Dictionary, sm.AAA.Radius.AttributeMaps)
	for _, g := range sm.AAA.Radius.ServerGroups.ServerGroup {
		grp := &group{name: g.Config.Name, nasIdentifier: g.Config.NasIdentifier, deadTime: time.Duration(g.Config.DeadTime) * pr.unit, requireMA: g.Config.RequireMessageAuthenticator,
			attrMap: maps[g.Config.AttributeMap]}
		for _, sv := range g.Servers.Server {
			c := sv.Config
			key := g.Config.Name + "/" + c.Address
			s, ok := pr.servers[key]
			if !ok {
				s = newServer(g.Config.Name, c.Address)
				pr.servers[key] = s
			}
			s.mu.Lock()
			s.authPort, s.acctPort, s.secret = c.AuthPort, c.AcctPort, []byte(c.SecretKey)
			s.timeout, s.attempts, s.statusServer = time.Duration(c.Timeout)*pr.unit, int(c.RetransmitAttempts), c.StatusServer
			source := net.ParseIP(c.SourceAddress)
			if source != nil {
				grp.sources = append(grp.sources, source.To4())
			}
			if source != nil && (s.source == nil || !s.source.Equal(source)) {
				// A new source address is a new socket; the old one
				// finishes its in-flight requests and is dropped.
				s.source = source.To4()
				s.conn = nil
			}
			if c.BindInterface != s.device {
				// A new binding is a new socket the same way, so a
				// binding removed is never kept by a socket that
				// outlived its leaf (research/radius-vrf.md RVRF-10).
				s.device = c.BindInterface
				s.conn = nil
			}
			s.mu.Unlock()
			grp.servers = append(grp.servers, s)
		}
		v.groups[grp.name] = grp
	}
	for _, p := range sm.AAA.Policies.Policy {
		v.policies[p.Config.Name] = policyView{provider: p.Config.AuthenticationProvider, authGroup: p.Radius.Config.AuthenticationGroup, acctGroup: p.Radius.Config.AccountingGroup,
			password: p.Radius.Config.Password, nasPortIDFormat: p.Radius.Config.NasPortIDFormat, nasPortType: p.Radius.Config.NasPortType,
			tunnelLinkRecords: p.Radius.Config.TunnelLinkRecords}
	}
	for _, p := range sm.Ipv4Pools.Ipv4Pool {
		v.names.pools[p.Config.Name] = true
	}
	for _, p := range sm.ServiceProfiles.ServiceProfile {
		v.names.profiles[p.Config.Name] = true
		v.interim[p.Config.Name] = p.Config.AcctInterimInterval
	}
	v.das = sm.AAA.Radius.DynamicAuthorization
	pr.view = v
	return v
}

// countGroup increments a group's or a policy's counter by its leaf
// name ("<group>/refused", "policy/<name>/refused").
func (pr *Provider) countGroup(group, what string) {
	pr.mu.Lock()
	pr.counts[group+"/"+what]++
	pr.mu.Unlock()
}

// drop counts an Accept attribute ignored, by reason, for the radius
// drops list; a reason never embeds a value.
func (pr *Provider) drop(reason string) {
	pr.mu.Lock()
	pr.drops[reason]++
	pr.mu.Unlock()
}

// Authenticate is the RADIUS arm of the Authenticate stage: the
// Access-Request of request.go to the policy's authentication group,
// the Accept read onto the AuthResult (accept.go), a Reject refused
// with its Reply-Messages, a Challenge treated as a Reject (rfc2865
// sec 2: challenge/response is not supported, research/radius.md
// "Access-Challenge and State"), every server dead a refusal.
func (pr *Provider) Authenticate(policy, username string, req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	v := pr.current()
	pol := v.policies[policy]
	g, ok := v.groups[pol.authGroup]
	if !ok {
		return pipeline.AuthResult{}, fmt.Errorf("radius: policy %s names no authentication group", policy)
	}
	// The Request Authenticator of the request the reply answers, kept
	// until the Accept is read for Tunnel-Password (rfc2868 3.5; ADR
	// 0074 point 1). The servers are tried one after another and an
	// access request is never rebuilt for a retransmission, so the
	// last one built is the one the reply answers.
	var requestAuth [16]byte
	reply, s, err := pr.exchange(g, kindAuth, false, func(s *server, _ int) (*radius.Packet, error) {
		b, err := pr.accessRequest(g, s, pol, username, req)
		if err != nil {
			return nil, err
		}
		// The builder hands back a parsed copy so the transport can
		// set the Identifier before the packet is finished.
		p, _ := radius.Parse(b, s.secret)
		copy(p.Authenticator[:], b[4:20])
		requestAuth = p.Authenticator
		return p, nil
	})
	if err != nil {
		if errors.Is(err, errNoPassword) {
			pr.countGroup("policy/"+policy, "refused")
		}
		return pipeline.AuthResult{}, fmt.Errorf("radius: %w", err)
	}
	switch reply.Code {
	case radius.CodeAccessReject:
		s.count("access-rejects")
		if pr.log.Enabled(context.Background(), slog.LevelDebug) {
			pr.log.Debug("radius access rejected", "group", g.name, "server", s.addr, "username", username, "reply_message", replyMessages(reply))
		}
		return pipeline.AuthResult{}, fmt.Errorf("radius: access-reject from %s", s.addr)
	case radius.CodeAccessChallenge:
		s.count("access-challenges")
		pr.sample.Warn("radius access-challenge treated as a reject, challenge/response is not supported", "group", g.name, "server", s.addr, "username", username)
		return pipeline.AuthResult{}, fmt.Errorf("radius: access-challenge from %s treated as a reject", s.addr)
	}
	s.count("access-accepts")
	// The group's attribute map rewrites the vendor attributes it
	// matches into osvbng's own before the reader runs, so a mapped
	// value meets every check its native attribute does (ADR 0123
	// point 3, RAM-2); a value it cannot use is counted and the session
	// carries on without it (rfc2865 5.26, RAM-3).
	reply, ev := g.attrMap.translate(reply)
	pr.countAll(ev.counts)
	res, err := pr.readAccept(reply, s, v.names, requestAuth[:], req.Evidence.Tunnel.Type)
	if err != nil {
		pr.countGroup("policy/"+policy, "refused")
		pr.sample.Warn("radius accept treated as a reject", "group", g.name, "server", s.addr, "username", username, "err", err)
		return pipeline.AuthResult{}, fmt.Errorf("radius: %w", err)
	}
	if pr.log.Enabled(context.Background(), slog.LevelDebug) {
		pr.log.Debug("radius access accepted", "group", g.name, "server", s.addr, "username", username, "reply_message", replyMessages(reply))
	}
	return res, nil
}

// Plan is the accounting decision at Commit (ADR 0033 point 3): the
// policy's accounting group enables it; the service profile's
// acct-interim-interval overrides the Accept's (rfc2869 2.1 MUST);
// NAS-Port-Id is rendered once here from the context (rule 5, the
// same value in every Accounting-Request); Acct-Authentic is RADIUS
// when the policy's provider is RADIUS, Local otherwise (rfc2866 5.6).
func (pr *Provider) Plan(sc *journalv1.SessionContext, acceptInterval uint32) pipeline.AccountingPlan {
	v := pr.current()
	pol, ok := v.policies[sc.GetAaaPolicy()]
	if !ok || pol.acctGroup == "" {
		return pipeline.AccountingPlan{}
	}
	plan := pipeline.AccountingPlan{Enabled: true, Interval: acceptInterval, NasPortID: template.Expand(pol.nasPortIDFormat, lookupContext(sc)), Authentic: journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL}
	if iv := v.interim[sc.GetServiceProfile()]; iv != 0 {
		plan.Interval = iv
	}
	switch pol.provider {
	case "RADIUS":
		plan.Authentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS
	case "HTTP":
		// Authenticated by the HTTP provider's endpoint: rfc2866 5.6's
		// Remote (ADR 0054 point 4).
		plan.Authentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE
	}
	return plan
}

// Accounts answers the aaa Service's dispatcher (ADR 0054 point 4):
// this provider sends the records of a policy that names an accounting
// group.
func (pr *Provider) Accounts(policy string) bool {
	return pr.current().policies[policy].acctGroup != ""
}

// Groups is every group a policy names as its accounting group, the
// ones Accounting-On goes to (ADR 0033 point 8).
func (pr *Provider) Groups() []string {
	seen := map[string]bool{}
	var out []string
	for _, pol := range pr.current().policies {
		if pol.acctGroup != "" && !seen[pol.acctGroup] {
			seen[pol.acctGroup] = true
			out = append(out, pol.acctGroup)
		}
	}
	sort.Strings(out)
	return out
}

// Start queues the session's Start (ADR 0033 point 4), its event
// instant the establishment.
func (pr *Provider) Start(sc *journalv1.SessionContext) {
	pr.enqueue(&pending{kind: pipeline.AckStart, sc: sc, group: pr.current().policies[sc.GetAaaPolicy()].acctGroup, event: sc.GetEstablishedAt().AsTime()})
}

// Interim queues one generation of the session's Interim-Update with
// the total the core computed; a pending generation is replaced, never
// queued behind (rfc2869 2.1, RAD-55).
func (pr *Provider) Interim(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	pr.enqueue(&pending{kind: pipeline.AckInterim, sc: sc, total: total, group: pr.current().policies[sc.GetAaaPolicy()].acctGroup, event: pr.now()})
}

// Stop queues the session's Stop with the total; a pending Start of
// the same session is dropped (ADR 0033 point 5: the server never
// receives a Start after the Stop) and a pending interim too. The
// event instant is the ending's, so Acct-Delay-Time grows from it
// across retries and restarts (rfc2866 5.2).
func (pr *Provider) Stop(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	pr.mu.Lock()
	delete(pr.queue, queueKey(pipeline.AckStart, sc.GetAccountingSessionId()))
	delete(pr.queue, queueKey(pipeline.AckInterim, sc.GetAccountingSessionId()))
	pr.mu.Unlock()
	pr.enqueue(&pending{kind: pipeline.AckStop, sc: sc, total: total, group: pr.current().policies[sc.GetAaaPolicy()].acctGroup, event: sc.GetTerminatedAt().AsTime()})
}

// On queues the group's Accounting-On (rfc2866 5.1), once in the
// queue per group.
func (pr *Provider) On(group string) {
	pr.enqueue(&pending{kind: pipeline.AckOn, group: group, event: pr.now()})
}

func queueKey(kind pipeline.AckKind, id string) string {
	return fmt.Sprintf("%d/%s", kind, id)
}

// enqueue puts one record in the queue, replacing a pending one of
// the same kind for the same session or group (one generation each),
// and wakes the loop. The first send is due now; a record in flight
// is left to finish, its replacement sent after.
func (pr *Provider) enqueue(p *pending) {
	id := p.group
	if p.sc != nil {
		id = p.sc.GetAccountingSessionId()
	}
	p.nextAt = pr.now()
	pr.mu.Lock()
	key := queueKey(p.kind, id)
	if old, ok := pr.queue[key]; ok && old.inFlight {
		// The one in flight finishes and reports; what it carried is
		// stale only by one interval, and the replacement follows.
		old.sc, old.total, old.event = p.sc, p.total, p.event
		pr.mu.Unlock()
		return
	}
	pr.queue[key] = p
	pr.mu.Unlock()
	select {
	case pr.wake <- struct{}{}:
	default:
	}
}

// Run drives the queue and the Status-Server probes until ctx ends:
// every due record is sent on its own goroutine (a slow server must
// not hold the others), every second or on a wake.
func (pr *Provider) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-pr.wake:
		}
		pr.Pass(pr.now())
	}
}

// Pass sends every due record and probes every dead server whose dead
// time has passed and whose status-server leaf is set. Exported for
// the tests, which drive the clock.
func (pr *Provider) Pass(now time.Time) {
	v := pr.current()
	var due []*pending
	pr.mu.Lock()
	for _, p := range pr.queue {
		if !p.inFlight && !now.Before(p.nextAt) {
			p.inFlight = true
			due = append(due, p)
		}
	}
	pr.mu.Unlock()
	for _, p := range due {
		go pr.deliver(v, p)
	}
	for _, g := range v.groups {
		for _, s := range g.servers {
			s.mu.Lock()
			probe := !s.deadSince.IsZero() && s.statusServer && !now.Before(s.deadUntil) && !s.probing
			s.mu.Unlock()
			if probe {
				go pr.probe(g, s)
			}
		}
	}
}

// deliver runs one record through its group and reports the
// acknowledgement to the core, or reschedules it on the backoff.
func (pr *Provider) deliver(v *view, p *pending) {
	// What this delivery sends is what it acknowledges; a replacement
	// that lands meanwhile (the next interim's counters) stays queued
	// and goes after.
	pr.mu.Lock()
	sent := pending{kind: p.kind, sc: p.sc, total: p.total, group: p.group, event: p.event, sentOwn: p.sentOwn}
	pr.mu.Unlock()
	g, ok := v.groups[sent.group]
	var err error
	if !ok {
		err = fmt.Errorf("accounting group %q is not configured", sent.group)
	} else {
		if !sent.sentOwn {
			err = pr.sendRecord(v, g, &sent, sent.status())
		}
		if link := linkStatus(v, &sent); err == nil && link != 0 {
			// The session's record is through: a failed link record is
			// retried alone (pending.sentOwn).
			pr.mu.Lock()
			p.sentOwn = true
			pr.mu.Unlock()
			err = pr.sendRecord(v, g, &sent, link)
		}
	}
	id := sent.group
	if sent.sc != nil {
		id = sent.sc.GetAccountingSessionId()
	}
	if err == nil {
		if pr.log.Enabled(context.Background(), slog.LevelDebug) {
			pr.log.Debug("radius accounting acknowledged", "kind", sent.status().String(), "group", sent.group, "acct_session_id", id, "delay", pr.now().Sub(sent.event).Round(time.Second))
		}
	}
	if err == nil {
		// The core is told outside pr.mu, which every enqueue takes:
		// it journals the acknowledgement (design/cp-performance-and-
		// logging.md rule 2). The record stays in flight meanwhile, so
		// a replacement merges into it and its own acknowledgement
		// cannot overtake this one.
		pr.core.AccountingAcked(ackOf(&sent))
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	p.inFlight = false
	key := queueKey(p.kind, id)
	if err == nil {
		p.sentOwn = false
		// A replacement merged while in flight goes after only when it
		// carries something new: the core hands over a clone of the
		// same Stop again when its acknowledgement is slow, and a
		// pointer comparison resent it (tests/18, #299).
		if proto.Equal(p.total, sent.total) && proto.Equal(p.sc, sent.sc) && p.event.Equal(sent.event) {
			delete(pr.queue, key)
		} else {
			p.nextAt, p.backoff = pr.now(), 0
		}
		return
	}
	// Backoff doubling from the group's first server's timeout to the
	// cap, forever; a log line every pass at the cap.
	cap := 60 * pr.unit
	if p.backoff == 0 {
		p.backoff = 3 * pr.unit
		if ok {
			p.backoff = g.servers[0].timeout
		}
	} else {
		p.backoff = min(2*p.backoff, cap)
	}
	p.nextAt = pr.now().Add(p.backoff)
	if p.backoff == cap {
		pr.sample.Warn("radius accounting still unacknowledged", "kind", p.status().String(), "group", p.group, "acct_session_id", id, "err", err)
	} else if pr.log.Enabled(context.Background(), slog.LevelDebug) {
		pr.log.Debug("radius accounting retry scheduled", "kind", p.status().String(), "group", p.group, "acct_session_id", id, "backoff", p.backoff, "err", err)
	}
}

// sendRecord runs one Accounting-Request of the record with the status
// through the group.
func (pr *Provider) sendRecord(v *view, g *group, p *pending, status rfc2866.AcctStatusType) error {
	_, s, err := pr.exchange(g, kindAcct, true, func(s *server, attempt int) (*radius.Packet, error) {
		now := pr.now()
		var b []byte
		var err error
		if p.kind == pipeline.AckOn {
			b, err = accountingOn(g, s, now.Sub(p.event), p.event)
		} else {
			b, err = pr.accountingRequest(g, s, v.policies[p.sc.GetAaaPolicy()].nasPortType, p.sc, status, p.total, p.event, now.Sub(p.event))
		}
		if err != nil { // covskip: the encoder's attributes are bounded by their leaves and never fail
			return nil, err
		}
		parsed, _ := radius.Parse(b, s.secret)
		return parsed, nil
	})
	if err == nil {
		s.count("accounting-responses")
	}
	return err
}

func (p *pending) status() rfc2866.AcctStatusType {
	switch p.kind {
	case pipeline.AckStart:
		return rfc2866.AcctStatusType_Value_Start
	case pipeline.AckInterim:
		return rfc2866.AcctStatusType_Value_InterimUpdate
	case pipeline.AckStop:
		return rfc2866.AcctStatusType_Value_Stop
	}
	return rfc2866.AcctStatusType_Value_AccountingOn
}

func ackOf(p *pending) pipeline.AccountingAck {
	ack := pipeline.AccountingAck{Kind: p.kind, Group: p.group}
	if p.sc != nil {
		ack.SubscriberKey, ack.AcctSessionID = p.sc.GetSubscriberKey(), p.sc.GetAccountingSessionId()
	}
	if p.total != nil {
		ack.Total = proto.Clone(p.total).(*upv1.SessionCounters)
	}
	return ack
}
