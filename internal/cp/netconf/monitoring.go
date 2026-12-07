// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The two state providers (ADR 0044 point 1; ADR 0061 point 10):
// ietf-netconf-monitoring's /netconf-state (rfc6022 2; NC-48) and
// ietf-yang-library's /yang-library with the deprecated /modules-state
// (rfc8525 3; rfc7950 5.6.4, 5.6.5; NC-46, NC-47). Both are config
// false trees served at read time from what the server holds, over
// gNMI as over NETCONF.

var (
	netconfStatePath = config.MustParsePath("/netconf-state")
	yangLibraryPath  = config.MustParsePath("/yang-library")
)

// StateProviders are the frontend's providers, added to the config
// component once it exists: the two of the first issue and the
// publication's /streams and /subscriptions (rfc8639 3.1, 3.3; NC-76)
// with rfc5277 3.4's /netconf/streams, the same stream in the older
// shape.
func (s *Server) StateProviders() []config.StateProvider {
	return []config.StateProvider{monitoringProvider{s}, libraryProvider{s}, streamsProvider{s}, subscriptionsProvider{s}, ncStreamsProvider{s}}
}

var (
	streamsPath       = config.MustParsePath("/streams")
	subscriptionsPath = config.MustParsePath("/subscriptions")
	ncStreamsPath     = config.MustParsePath("/netconf")
)

// streamDescription names what the NETCONF stream carries.
const streamDescription = "the NETCONF stream: netconf-config-change, netconf-session-start, netconf-session-end and " +
	"netconf-confirmed-commit (rfc6470); netconf-capability-change is defined and never raised, the capability set is fixed"

type ncStreamsProvider struct{ s *Server }

func (ncStreamsProvider) Prefix() config.Path { return ncStreamsPath }

// Provide fills rfc5277 3.4's /netconf/streams (nc-notifications), the
// discovery an rfc5277 client makes with a get (3.2.5.1): the NETCONF
// stream, no replay.
func (p ncStreamsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	return v.Merge(config.MustParsePath("/netconf/streams/stream[name=NETCONF]"), map[string]any{
		"name": "NETCONF", "description": streamDescription, "replaySupport": false,
	})
}

type streamsProvider struct{ s *Server }

func (streamsProvider) Prefix() config.Path { return streamsPath }

// Provide fills /streams: the one stream, NETCONF (rfc5277 3.2.3,
// rfc8639 2.1, rfc8640 4), with the records it carries; no replay
// fields, the feature is off.
func (p streamsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	return v.Merge(config.MustParsePath("/streams/stream[name=NETCONF]"), map[string]any{"name": "NETCONF", "description": streamDescription})
}

type subscriptionsProvider struct{ s *Server }

func (subscriptionsProvider) Prefix() config.Path { return subscriptionsPath }

// Provide fills /subscriptions with every live dynamic subscription
// (rfc8639 2.8, 3.3; the list is operational state by osvbng-netconf's
// deviation): its target and trigger, encoding, stop-time, and its one
// receiver, the session, with the counters. rfc5277 subscriptions are
// not dynamic subscriptions and are not listed.
func (p subscriptionsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	subs := p.s.subList()
	sort.Slice(subs, func(i, j int) bool { return subs[i].id < subs[j].id })
	var errs []error
	for _, sb := range subs {
		sb.mu.Lock()
		obj := map[string]any{"id": sb.id, "encoding": "ietf-subscribed-notifications:encode-xml"}
		switch sb.kind {
		case kindStream:
			obj["stream"] = "NETCONF"
		case kindDatastore:
			obj["datastore"] = "ietf-datastores:" + sb.datastore
			if sb.periodic {
				periodic := map[string]any{"period": uint32(sb.period / (10 * time.Millisecond))}
				if !sb.anchor.IsZero() {
					periodic["anchor-time"] = timestamp(sb.anchor)
				}
				obj["periodic"] = periodic
			} else {
				onChange := map[string]any{"dampening-period": uint32(sb.dampening / (10 * time.Millisecond)), "sync-on-start": sb.syncOnStart}
				var excluded []string
				for k := range sb.excluded {
					excluded = append(excluded, k)
				}
				sort.Strings(excluded)
				if len(excluded) > 0 {
					onChange["excluded-change"] = excluded
				}
				obj["on-change"] = onChange
			}
		}
		if !sb.stop.IsZero() {
			obj["stop-time"] = timestamp(sb.stop)
		}
		obj["receivers"] = map[string]any{"receiver": []any{map[string]any{
			"name": "session-" + itoa(sb.sess.id), "sent-event-records": sb.sent, "excluded-event-records": sb.excludedN, "state": "active",
		}}}
		sb.mu.Unlock()
		if err := v.Merge(config.MustParsePath("/subscriptions/subscription[id="+itoa(sb.id)+"]"), obj); err != nil { // covskip: every value is typed by the server's own code against the standard module
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type monitoringProvider struct{ s *Server }

func (monitoringProvider) Prefix() config.Path { return netconfStatePath }

// Provide fills /netconf-state: the capabilities of the hello, the two
// datastores with their locks, the schemas every module the schema
// holds, the sessions and the global statistics (rfc6022 2.1.1 to
// 2.1.5).
func (p monitoringProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	s := p.s
	var errs []error
	merge := func(path string, obj any) {
		if err := v.Merge(config.MustParsePath(path), obj); err != nil { // covskip: every value is typed by the server's own code against the standard module
			errs = append(errs, err)
		}
	}
	merge("/netconf-state/capabilities", map[string]any{"capability": s.caps})
	holder, since := s.ds.LockHolder()
	running := map[string]any{"name": "running"}
	if holder != "" {
		running["locks"] = map[string]any{"global-lock": map[string]any{
			"locked-by-session": s.sessionIDOf(holder), "locked-time": timestamp(since)}}
	}
	merge("/netconf-state/datastores/datastore[name=running]", running)
	candidate := map[string]any{"name": "candidate"}
	// The candidates are private; the entry reports the lowest session
	// holding its candidate's lock, the one lock a reader can act on.
	sessions := s.sessionList()
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].id < sessions[j].id })
	for _, sess := range sessions {
		sess.mu.Lock()
		locked := sess.candLocked
		sess.mu.Unlock()
		if locked {
			candidate["locks"] = map[string]any{"global-lock": map[string]any{"locked-by-session": sess.id, "locked-time": timestamp(sess.loginTime)}}
			break
		}
	}
	merge("/netconf-state/datastores/datastore[name=candidate]", candidate)
	for _, m := range s.ds.Schema().Modules() {
		merge("/netconf-state/schemas/schema[identifier="+m.Name+"][version="+m.Revision+"][format=ietf-netconf-monitoring:yang]",
			map[string]any{"identifier": m.Name, "version": m.Revision, "format": "ietf-netconf-monitoring:yang", "namespace": m.Namespace, "location": []string{"NETCONF"}})
	}
	for _, sess := range sessions {
		sess.mu.Lock()
		obj := map[string]any{
			"session-id":        sess.id,
			"transport":         "ietf-netconf-monitoring:netconf-ssh",
			"username":          sess.user,
			"source-host":       sess.sourceHost(),
			"login-time":        timestamp(sess.loginTime),
			"in-rpcs":           sess.inRPCs,
			"in-bad-rpcs":       sess.inBadRPCs,
			"out-rpc-errors":    sess.outRPCErrors,
			"out-notifications": sess.outNotifications,
		}
		sess.mu.Unlock()
		merge("/netconf-state/sessions/session[session-id="+itoa(sess.id)+"]", obj)
	}
	s.mu.Lock()
	st := s.stats
	s.mu.Unlock()
	merge("/netconf-state/statistics", map[string]any{
		"netconf-start-time": timestamp(s.started),
		"in-bad-hellos":      st.inBadHellos,
		"in-sessions":        st.inSessions,
		"dropped-sessions":   st.droppedSessions,
		"in-rpcs":            st.inRPCs,
		"in-bad-rpcs":        st.inBadRPCs,
		"out-rpc-errors":     st.outRPCErrors,
		"out-notifications":  st.outNotifications,
	})
	return errors.Join(errs...)
}

// timestamp is yang:date-and-time (rfc6991), RFC 3339 in UTC.
func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

type libraryProvider struct{ s *Server }

func (libraryProvider) Prefix() config.Path { return yangLibraryPath }

// Provide fills /yang-library and /modules-state (rfc8525 3): one
// module-set with every module the schema holds, implemented or
// import-only, with ietf-netconf's features and the deviation of
// ietf-netconf-monitoring; one schema; the running, candidate and
// operational datastores on it; the content-id and module-set-id the
// hash of the sorted modules and revisions.
func (p libraryProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	s := p.s.ds.Schema()
	var errs []error
	merge := func(path string, obj any) {
		if err := v.Merge(config.MustParsePath(path), obj); err != nil { // covskip: as the monitoring provider's
			errs = append(errs, err)
		}
	}
	id := contentID(s)
	mods := s.Modules()
	sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	for _, m := range mods {
		if m.ImportOnly {
			merge("/yang-library/module-set[name=complete]/import-only-module[name="+m.Name+"][revision="+m.Revision+"]",
				map[string]any{"name": m.Name, "revision": m.Revision, "namespace": m.Namespace})
		} else {
			obj := map[string]any{"name": m.Name, "namespace": m.Namespace}
			if m.Revision != "" {
				obj["revision"] = m.Revision
			}
			if fs := moduleFeatures[m.Name]; len(fs) > 0 {
				obj["feature"] = fs
			}
			if devs := deviations[m.Name]; len(devs) > 0 {
				obj["deviation"] = devs
			}
			merge("/yang-library/module-set[name=complete]/module[name="+m.Name+"]", obj)
		}
		legacy := map[string]any{"name": m.Name, "revision": m.Revision, "namespace": m.Namespace, "conformance-type": "implement"}
		if m.ImportOnly {
			legacy["conformance-type"] = "import"
		}
		if fs := moduleFeatures[m.Name]; len(fs) > 0 {
			legacy["feature"] = fs
		}
		merge("/modules-state/module[name="+m.Name+"][revision="+m.Revision+"]", legacy)
		for _, dev := range deviations[m.Name] {
			rev := ""
			for _, d := range mods {
				if d.Name == dev {
					rev = d.Revision
				}
			}
			merge("/modules-state/module[name="+m.Name+"][revision="+m.Revision+"]/deviation[name="+dev+"][revision="+rev+"]",
				map[string]any{"name": dev, "revision": rev})
		}
	}
	merge("/yang-library/schema[name=complete]", map[string]any{"name": "complete", "module-set": []string{"complete"}})
	for _, ds := range []string{"running", "candidate", "operational"} {
		merge("/yang-library/datastore[name=ietf-datastores:"+ds+"]", map[string]any{"name": "ietf-datastores:" + ds, "schema": "complete"})
	}
	merge("/yang-library", map[string]any{"content-id": id})
	merge("/modules-state", map[string]any{"module-set-id": id})
	return errors.Join(errs...)
}

// contentID is the YANG library's content identifier (rfc8525 3) and
// the hello's module-set-id (rfc7950 5.6.4): a hash of the sorted
// modules and revisions, so it changes whenever the set does.
func contentID(s *config.Schema) string {
	mods := s.Modules()
	sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	h := sha256.New()
	for _, m := range mods {
		h.Write([]byte(m.Name + "@" + m.Revision + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
