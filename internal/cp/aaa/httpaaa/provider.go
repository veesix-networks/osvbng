// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Provider is the HTTP identity of the aaa component (the Authenticate
// stage under a policy whose provider is HTTP) and an accounting
// sender behind the aaa Service's dispatcher (ADR 0054 point 4): it
// sends and reports acknowledgements back, the core owns the record
// (ADR 0033 point 3). The endpoints and the policy selections are read
// from the running tree once per generation; the endpoints' clients
// and counters persist across generations under the endpoint's name.
type Provider struct {
	log    *slog.Logger
	sample *logging.Sampler
	ds     *config.Datastore
	core   pipeline.Acknowledger
	now    func() time.Time
	// unit is what the leaves' seconds are scaled by: a second, or
	// milliseconds under the tests so a schedule runs in a blink.
	unit time.Duration

	mu        sync.Mutex
	view      *view
	endpoints map[string]*endpoint
	queue     map[string]*pending
	// counts is the policy counters by "policy/<name>/refused"; drops
	// the reply fields ignored by reason (ADR 0044 point 7). Read by
	// the state provider.
	counts map[string]uint64
	drops  map[string]uint64
	wake   chan struct{}
	bus    bus.Bus
}

// SetBus binds the bus the provider publishes state.changed on.
func (pr *Provider) SetBus(b bus.Bus) { pr.bus = b }

// pending is one accounting record in the retry queue (ADR 0033
// points 3 to 5, the RADIUS provider's shape): a Start, one interim
// generation or a Stop, sent once per pass, backing off doubling from
// the endpoint's timeout to a cap between passes, forever, until a 2xx.
type pending struct {
	kind     pipeline.AckKind
	sc       *journalv1.SessionContext
	total    *upv1.SessionCounters
	endpoint string
	event    time.Time
	nextAt   time.Time
	backoff  time.Duration
	inFlight bool
}

// NewProvider builds the provider over the datastore and the core its
// acknowledgements go to. Registration with the aaa service is main's
// wiring.
func NewProvider(log *slog.Logger, ds *config.Datastore, core pipeline.Acknowledger) *Provider {
	return &Provider{log: log, sample: logging.NewSampler(log), ds: ds, core: core, now: time.Now, unit: time.Second,
		endpoints: map[string]*endpoint{}, queue: map[string]*pending{}, counts: map[string]uint64{}, drops: map[string]uint64{}, wake: make(chan struct{}, 1)}
}

type policyView struct {
	provider, authEndpoint, acctEndpoint string
}

type view struct {
	generation uint64
	endpoints  map[string]*endpoint
	policies   map[string]policyView
	names      names
	interim    map[string]uint32 // service profile -> acct-interim-interval
}

var smPath = config.MustParsePath("/subscriber-management")

func (pr *Provider) current() *view {
	gen := pr.ds.RunningGeneration()
	pr.mu.Lock()
	if pr.view != nil && pr.view.generation == gen {
		v := pr.view
		pr.mu.Unlock()
		return v
	}
	pr.mu.Unlock()
	// A caller racing this one renders the same generation again, which
	// is harmless: the endpoints and their state live in pr.endpoints.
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
			HTTP     struct {
				Endpoints endpointsConfig `json:"endpoints"`
			} `json:"http"`
		} `json:"aaa"`
	}
	// The modules are compiled in and the path is the core's; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(smPath, &sm)
	v := &view{generation: gen, endpoints: map[string]*endpoint{}, policies: map[string]policyView{},
		names: names{pools: map[string]bool{}, pools6: map[string]bool{}, pdPools: map[string]bool{}, profiles: map[string]bool{}}, interim: map[string]uint32{}}
	for _, e := range sm.AAA.HTTP.Endpoints.Endpoint {
		ep, ok := pr.endpoints[e.Config.Name]
		if !ok {
			ep = newEndpoint(e.Config.Name)
			pr.endpoints[e.Config.Name] = ep
		}
		ep.configure(e.Config)
		v.endpoints[e.Config.Name] = ep
	}
	for _, p := range sm.AAA.Policies.Policy {
		v.policies[p.Config.Name] = policyView{provider: p.Config.AuthenticationProvider, authEndpoint: p.HTTP.Config.AuthenticationEndpoint, acctEndpoint: p.HTTP.Config.AccountingEndpoint}
	}
	for _, p := range sm.Ipv4Pools.Ipv4Pool {
		v.names.pools[p.Config.Name] = true
	}
	for _, p := range sm.Ipv6Pools.Ipv6Pool {
		v.names.pools6[p.Config.Name] = true
	}
	for _, p := range sm.PdPools.PdPool {
		v.names.pdPools[p.Config.Name] = true
	}
	for _, p := range sm.ServiceProfiles.ServiceProfile {
		v.names.profiles[p.Config.Name] = true
		v.interim[p.Config.Name] = p.Config.AcctInterimInterval
	}
	pr.view = v
	return v
}

// refuse counts a policy's refusal: everything but the server's own
// reject (the endpoint dead or failing, the credentials refused, a
// reply the reader could not honour).
func (pr *Provider) refuse(policy string) {
	pr.mu.Lock()
	pr.counts["policy/"+policy+"/refused"]++
	pr.mu.Unlock()
}

// drop counts a reply field ignored, by reason, for the module's
// drops list; a reason never embeds a value.
func (pr *Provider) drop(reason string) {
	pr.mu.Lock()
	pr.drops[reason]++
	pr.mu.Unlock()
}

// Authenticate is the HTTP arm of the Authenticate stage (ADR 0054
// points 1 and 3): one POST of the authenticate document to the
// policy's endpoint, the 200 read onto the AuthResult, accept false a
// reject, 401 and 403 the endpoint's credentials refused, a 5xx, a
// timeout or a transport error a dead marking, anything else a failure
// by status; a dead endpoint refuses at once with no request.
func (pr *Provider) Authenticate(policy, username string, req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	v := pr.current()
	pol := v.policies[policy]
	e, ok := v.endpoints[pol.authEndpoint]
	if !ok {
		return pipeline.AuthResult{}, fmt.Errorf("http: policy %s names no authentication endpoint", policy)
	}
	if e.dead(pr.now()) {
		pr.refuse(policy)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s is dead", e.name)
	}
	e.mu.Lock()
	nasID := e.cfg.NasIdentifier
	e.mu.Unlock()
	body, err := json.Marshal(authenticate(nasID, policy, username, req))
	if err != nil { // covskip: the document's fields are strings, integers and byte slices
		return pipeline.AuthResult{}, err
	}
	e.count("authenticate-requests")
	out, err := pr.post(e, "/authenticate", body)
	if err != nil {
		pr.refuse(policy)
		pr.markDead(e, 0)
		pr.sample.Warn("http aaa authenticate failed", "endpoint", e.name, "username", username, "err", err)
		return pipeline.AuthResult{}, fmt.Errorf("http: %w", err)
	}
	switch {
	case out.status == http.StatusUnauthorized || out.status == http.StatusForbidden:
		// rfc9110 15.5.2, 15.5.4 (HTA-5): the CP's credentials, not an
		// outage; the next commit fixes them and the next admission
		// tries again.
		e.count("unauthorized")
		pr.markAlive(e)
		pr.refuse(policy)
		pr.sample.Warn("http aaa credentials refused by the endpoint", "endpoint", e.name, "status", out.status)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s refused the credentials with %d", e.name, out.status)
	case out.status >= 500:
		e.count("failures")
		pr.refuse(policy)
		pr.markDead(e, out.retryAfter)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s answered %d", e.name, out.status)
	case out.status != http.StatusOK:
		// A 3xx (not followed, HTA-4), another 2xx or a 4xx that says
		// the document was refused (HTA-7): the server is up and the
		// contract is off on one side.
		e.count("failures")
		pr.markAlive(e)
		pr.refuse(policy)
		pr.sample.Warn("http aaa reply off the contract", "endpoint", e.name, "status", out.status)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s answered %d where 200 is expected", e.name, out.status)
	}
	pr.markAlive(e)
	if out.contentType != "application/json" {
		e.count("failures")
		pr.refuse(policy)
		pr.sample.Warn("http aaa reply off the contract", "endpoint", e.name, "content_type", out.contentType)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s answered %q where application/json is expected", e.name, out.contentType)
	}
	if len(out.body) > maxReplyBytes {
		e.count("failures")
		pr.refuse(policy)
		pr.sample.Warn("http aaa reply off the contract", "endpoint", e.name, "err", "reply over the size bound")
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s answered more than %d bytes", e.name, maxReplyBytes)
	}
	res, err := pr.readReply(out.body, v.names)
	switch {
	case errors.Is(err, errRejected):
		e.count("rejects")
		if pr.log.Enabled(context.Background(), slog.LevelDebug) {
			pr.log.Debug("http aaa rejected", "endpoint", e.name, "username", username, "reason", err)
		}
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s %w", e.name, err)
	case err != nil:
		e.count("failures")
		pr.refuse(policy)
		pr.sample.Warn("http aaa accept treated as a refusal", "endpoint", e.name, "username", username, "err", err)
		return pipeline.AuthResult{}, fmt.Errorf("http: endpoint %s: %w", e.name, err)
	}
	e.count("accepts")
	if pr.log.Enabled(context.Background(), slog.LevelDebug) {
		pr.log.Debug("http aaa accepted", "endpoint", e.name, "username", username)
	}
	return res, nil
}

// Plan is the accounting decision at Commit for a policy that names an
// accounting endpoint (ADR 0054 point 4): the service profile's
// acct-interim-interval overrides the reply's (rfc2869 2.1 as the
// RADIUS reader applies it); no NAS-Port-Id (the document carries the
// circuit and the tags); Acct-Authentic by the policy's provider.
func (pr *Provider) Plan(sc *journalv1.SessionContext, acceptInterval uint32) pipeline.AccountingPlan {
	v := pr.current()
	pol, ok := v.policies[sc.GetAaaPolicy()]
	if !ok || pol.acctEndpoint == "" {
		return pipeline.AccountingPlan{}
	}
	plan := pipeline.AccountingPlan{Enabled: true, Interval: acceptInterval, Authentic: journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL}
	if iv := v.interim[sc.GetServiceProfile()]; iv != 0 {
		plan.Interval = iv
	}
	switch pol.provider {
	case "RADIUS":
		plan.Authentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS
	case "HTTP":
		plan.Authentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE
	}
	return plan
}

// Accounts answers the dispatcher: this provider sends the records of
// a policy that names an accounting endpoint.
func (pr *Provider) Accounts(policy string) bool {
	return pr.current().policies[policy].acctEndpoint != ""
}

// Groups is empty and On never called: there is no on event (ADR 0054
// point 1).
func (pr *Provider) Groups() []string { return nil }
func (pr *Provider) On(string)        {}

// Start queues the session's start (ADR 0033 point 4), its event
// instant the establishment.
func (pr *Provider) Start(sc *journalv1.SessionContext) {
	pr.enqueue(&pending{kind: pipeline.AckStart, sc: sc, endpoint: pr.current().policies[sc.GetAaaPolicy()].acctEndpoint, event: sc.GetEstablishedAt().AsTime()})
}

// Interim queues one generation of the session's interim with the
// total the core computed; a pending generation is replaced, never
// queued behind.
func (pr *Provider) Interim(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	pr.enqueue(&pending{kind: pipeline.AckInterim, sc: sc, total: total, endpoint: pr.current().policies[sc.GetAaaPolicy()].acctEndpoint, event: pr.now()})
}

// Stop queues the session's stop with the total; a pending start of
// the same session is dropped (ADR 0033 point 5: the server never
// receives a start after the stop) and a pending interim too. The
// event instant is the ending's, so the delay grows from it across
// retries and restarts.
func (pr *Provider) Stop(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	pr.mu.Lock()
	delete(pr.queue, queueKey(pipeline.AckStart, sc.GetAccountingSessionId()))
	delete(pr.queue, queueKey(pipeline.AckInterim, sc.GetAccountingSessionId()))
	pr.mu.Unlock()
	pr.enqueue(&pending{kind: pipeline.AckStop, sc: sc, total: total, endpoint: pr.current().policies[sc.GetAaaPolicy()].acctEndpoint, event: sc.GetTerminatedAt().AsTime()})
}

// Drop implements the operator's clear (ADR 0044 point 8): every
// queued record of the session goes; one in flight finishes on its own
// goroutine and its acknowledgement is stale to the core.
func (pr *Provider) Drop(acctSessionID string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	n := 0
	for _, kind := range []pipeline.AckKind{pipeline.AckStart, pipeline.AckInterim, pipeline.AckStop} {
		if _, ok := pr.queue[queueKey(kind, acctSessionID)]; ok {
			delete(pr.queue, queueKey(kind, acctSessionID))
			n++
		}
	}
	if n > 0 {
		pr.log.Info("http aaa accounting records dropped", "acct_session_id", acctSessionID, "records", n)
	}
}

func queueKey(kind pipeline.AckKind, id string) string {
	return fmt.Sprintf("%d/%s", kind, id)
}

// enqueue puts one record in the queue, replacing a pending one of the
// same kind for the same session (one generation each), and wakes the
// loop. The first send is due now; a record in flight is left to
// finish, its replacement sent after.
func (pr *Provider) enqueue(p *pending) {
	p.nextAt = pr.now()
	pr.mu.Lock()
	key := queueKey(p.kind, p.sc.GetAccountingSessionId())
	if old, ok := pr.queue[key]; ok && old.inFlight {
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

// Run drives the queue until ctx ends: every due record is sent on its
// own goroutine (a slow endpoint must not hold the others), every
// second or on a wake.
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

// Pass sends every due record. Exported for the tests, which drive the
// clock.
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
}

// deliver runs one record to its endpoint and reports the
// acknowledgement to the core, or reschedules it on the backoff. A
// dead endpoint is not skipped here: the record is the probe, the
// backoff already spaces it out.
func (pr *Provider) deliver(v *view, p *pending) {
	pr.mu.Lock()
	sent := pending{kind: p.kind, sc: p.sc, total: p.total, endpoint: p.endpoint, event: p.event}
	pr.mu.Unlock()
	e, ok := v.endpoints[sent.endpoint]
	var err error
	if !ok {
		err = fmt.Errorf("accounting endpoint %q is not configured", sent.endpoint)
	} else {
		err = pr.sendRecord(e, &sent)
	}
	id := sent.sc.GetAccountingSessionId()
	if err == nil {
		if pr.log.Enabled(context.Background(), slog.LevelDebug) {
			pr.log.Debug("http aaa accounting acknowledged", "event", eventOf(sent.kind), "endpoint", sent.endpoint, "acct_session_id", id, "delay", pr.now().Sub(sent.event).Round(time.Second))
		}
		// The core is told outside pr.mu, which every enqueue takes.
		pr.core.AccountingAcked(ackOf(&sent))
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	p.inFlight = false
	key := queueKey(p.kind, id)
	if err == nil {
		if proto.Equal(p.total, sent.total) && proto.Equal(p.sc, sent.sc) && p.event.Equal(sent.event) {
			delete(pr.queue, key)
		} else {
			p.nextAt, p.backoff = pr.now(), 0
		}
		return
	}
	// Backoff doubling from the endpoint's timeout to the cap, forever;
	// a log line every pass at the cap (ADR 0033 point 4, HTA-26).
	cap := 60 * pr.unit
	if p.backoff == 0 {
		p.backoff = 5 * pr.unit
		if ok {
			e.mu.Lock()
			p.backoff = time.Duration(e.cfg.Timeout) * pr.unit
			e.mu.Unlock()
		}
	} else {
		p.backoff = min(2*p.backoff, cap)
	}
	p.nextAt = pr.now().Add(p.backoff)
	if p.backoff == cap {
		pr.sample.Warn("http aaa accounting still unacknowledged", "event", eventOf(p.kind), "endpoint", p.endpoint, "acct_session_id", id, "err", err)
	} else if pr.log.Enabled(context.Background(), slog.LevelDebug) {
		pr.log.Debug("http aaa accounting retry scheduled", "event", eventOf(p.kind), "endpoint", p.endpoint, "acct_session_id", id, "backoff", p.backoff, "err", err)
	}
}

// sendRecord posts one accounting document; any 2xx acknowledges it
// (HTA-7), anything else is a failure: a 5xx, a timeout or a transport
// error marks the endpoint dead for authentication too (ADR 0054 point
// 3), a 4xx leaves it live and is retried the same (HTA-26).
func (pr *Provider) sendRecord(e *endpoint, sent *pending) error {
	e.mu.Lock()
	nasID := e.cfg.NasIdentifier
	e.mu.Unlock()
	now := pr.now()
	body, err := json.Marshal(record(nasID, sent.kind, sent.sc, sent.total, sent.event, now))
	if err != nil { // covskip: the document's fields are strings, integers and byte slices
		return err
	}
	e.count("accounting-requests")
	out, err := pr.post(e, "/accounting", body)
	if err != nil {
		e.count("accounting-failures")
		pr.markDead(e, 0)
		return err
	}
	switch {
	case out.status >= 200 && out.status < 300:
		e.count("accounting-acks")
		pr.markAlive(e)
		return nil
	case out.status >= 500:
		e.count("accounting-failures")
		pr.markDead(e, out.retryAfter)
	default:
		e.count("accounting-failures")
		pr.markAlive(e)
	}
	return fmt.Errorf("endpoint %s answered %d", e.name, out.status)
}

func ackOf(p *pending) pipeline.AccountingAck {
	ack := pipeline.AccountingAck{Kind: p.kind, SubscriberKey: p.sc.GetSubscriberKey(), AcctSessionID: p.sc.GetAccountingSessionId()}
	if p.total != nil {
		ack.Total = proto.Clone(p.total).(*upv1.SessionCounters)
	}
	return ack
}
