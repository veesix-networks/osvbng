// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// An ADR 0030 shaped module with a config and state pair, a sensitive
// leaf, a state-only list and counters blocks: what the frontend
// serves over the config component's assembly.
const stateModule = `module so {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:so";
  prefix so;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-10-25 { description "test"; reference "test"; }
  grouping system-config {
    description "g";
    leaf hostname { type vt:name; description "h"; }
    leaf mtu { type uint16 { range "68..9216"; } default 1500; description "m"; }
    leaf secret { type string; osvbng:sensitive; description "s"; }
  }
  container system {
    description "s";
    container config { description "c"; uses system-config; }
    container state {
      config false;
      description "st";
      uses system-config;
      leaf up { type boolean; description "u"; }
      container counters { description "k"; leaf pkts { type uint64; description "p"; } }
    }
  }
  container inventory {
    config false;
    description "i";
    container items {
      description "w";
      list item {
        key "id";
        description "e";
        leaf id { type leafref { path "../state/id"; } description "k"; }
        container state {
          description "s";
          leaf id { type vt:name; description "i"; }
          leaf up { type boolean; description "u"; }
          container counters { description "k"; leaf pkts { type uint64; description "p"; } leaf collected-at { type vt:timestamp; description "t"; } }
        }
      }
    }
  }
}`

// memory is a component's state as it holds it; the provider reads
// it per request and a test mutates it, then publishes state.changed
// as an owner would.
type memory struct {
	mu      sync.Mutex
	items   map[string]item
	sysUp   bool
	sysPkts uint64
}

type item struct {
	up   bool
	pkts uint64
	// at is the counters' collection time; zero leaves the leaf out,
	// which is how every item read before #228.
	at uint64
}

func (m *memory) set(id string, it item) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[id] = it
}

func (m *memory) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, id)
}

type memProvider struct{ m *memory }

func (memProvider) Prefix() config.Path { return config.Path{} }

func (p memProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	// A read narrowed to one item renders that item and, as a provider
	// may, the system's state besides.
	only := ""
	if len(prefix) > 2 && prefix[2].Name == "item" {
		only = prefix[2].Keys["id"]
	}
	if err := v.Set(config.MustParsePath("/system/state/up"), strconv.FormatBool(p.m.sysUp)); err != nil {
		return err
	}
	if err := v.Set(config.MustParsePath("/system/state/counters/pkts"), strconv.FormatUint(p.m.sysPkts, 10)); err != nil {
		return err
	}
	for id, it := range p.m.items {
		if only != "" && id != only {
			continue
		}
		counters := map[string]any{"pkts": it.pkts}
		if it.at != 0 {
			counters["collected-at"] = it.at
		}
		if err := v.Merge(config.Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": id}}, {Name: "state"}},
			map[string]any{"id": id, "up": it.up, "counters": counters}); err != nil {
			return err
		}
	}
	return nil
}

// OS-10, OS-16 (gNMI 3.5.2.3): the Updates under a counters container
// that carries collected-at travel in a Notification of their own
// stamped with it, one per container, in the initial updates, on
// change, in a sample and in a Get at or under the container; every
// other Update is stamped with the time of the read.
func TestCountersNotificationCarriesTheCollectionTime(t *testing.T) {
	r := newStateRig(t)
	r.setSystem(t, `{"config":{"hostname":"h"}}`)
	r.mem.set("b", item{up: true, pkts: 5, at: 1700000000000000000})
	r.mem.set("c", item{up: true, pkts: 6, at: 1700000000000000001})
	start := time.Now().UnixNano()
	// stamps collects every Notification up to the sync_response as
	// timestamp by update path.
	stamps := func(rd *reader, untilSync bool) map[string]int64 {
		got := map[string]int64{}
		for {
			resp, ok := rd.next(t, 3*time.Second)
			if !ok {
				t.Fatalf("no message within 3s; got %v", got)
			}
			switch x := resp.Response.(type) {
			case *gpb.SubscribeResponse_Update:
				for _, u := range x.Update.Update {
					got[u.Path.String()] = x.Update.Timestamp
				}
				if !untilSync {
					return got
				}
			case *gpb.SubscribeResponse_SyncResponse:
				return got
			}
		}
	}
	rd := streamOn(t, r, streamList("/inventory", gpb.SubscriptionMode_ON_CHANGE))
	got := stamps(rd, true)
	bPkts, bAt, cPkts := gp("/inventory/items/item[id=b]/state/counters/pkts").String(), gp("/inventory/items/item[id=b]/state/counters/collected-at").String(), gp("/inventory/items/item[id=c]/state/counters/pkts").String()
	if got[bPkts] != 1700000000000000000 || got[bAt] != 1700000000000000000 || got[cPkts] != 1700000000000000001 {
		t.Fatalf("initial counters stamped %d %d %d", got[bPkts], got[bAt], got[cPkts])
	}
	if ts := got[gp("/inventory/items/item[id=b]/state/up").String()]; ts < start || ts == 1700000000000000000 {
		t.Fatalf("an event leaf stamped %d", ts)
	}
	if ts := got[gp("/inventory/items/item[id=a]/state/counters/pkts").String()]; ts < start {
		t.Fatalf("a counters block without collected-at stamped %d", ts)
	}
	// On change: b's up and counters move together; two Notifications,
	// the counters' at the new collection time.
	r.mem.set("b", item{up: false, pkts: 7, at: 1700000000000000009})
	r.changed("/inventory/items/item[id=b]")
	seen := map[string]int64{}
	for i := 0; i < 2; i++ {
		for k, v := range stamps(rd, false) {
			seen[k] = v
		}
	}
	if seen[bPkts] != 1700000000000000009 || seen[bAt] != 1700000000000000009 || seen[gp("/inventory/items/item[id=b]/state/up").String()] < start {
		t.Fatalf("on change: %v", seen)
	}
	// A sample over the list: one Notification per item's block.
	sample := streamList("/inventory", gpb.SubscriptionMode_SAMPLE)
	sample.UpdatesOnly = true
	rd = streamOn(t, r, sample)
	if resp, ok := rd.next(t, 3*time.Second); !ok || !resp.GetSyncResponse() {
		t.Fatalf("updates_only: %v", resp)
	}
	seen = map[string]int64{}
	for len(seen) < 3 {
		for k, v := range stamps(rd, false) {
			if strings.Contains(k, "pkts") {
				seen[k] = v
			}
		}
	}
	if seen[bPkts] != 1700000000000000009 || seen[cPkts] != 1700000000000000001 || seen[gp("/inventory/items/item[id=a]/state/counters/pkts").String()] < start {
		t.Fatalf("sample: %v", seen)
	}
	// Get: at or under the container takes its time, above it the read's.
	for path, want := range map[string]int64{
		"/inventory/items/item[id=b]/state/counters":      1700000000000000009,
		"/inventory/items/item[id=b]/state/counters/pkts": 1700000000000000009,
		"/inventory/items/item[id=b]/state":               0,
	} {
		resp, err := r.client.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{gp(path)}, Type: gpb.GetRequest_STATE, Encoding: gpb.Encoding_JSON_IETF})
		if err != nil {
			t.Fatal(err)
		}
		ts := resp.Notification[0].Timestamp
		if (want != 0 && ts != want) || (want == 0 && ts < start) {
			t.Fatalf("Get %s stamped %d, want %d", path, ts, want)
		}
	}
}

type stateRig struct {
	comp   *config.Component
	bus    *bus.Local
	mem    *memory
	client gpb.GNMIClient
	mi     miv1.ManagementServiceClient
	srv    *Server
}

func newStateRig(t *testing.T) *stateRig {
	t.Helper()
	b := bus.NewLocal(slog.Default(), 64)
	t.Cleanup(b.Close)
	mem := &memory{items: map[string]item{"a": {up: true, pkts: 1}}, sysUp: true, sysPkts: 10}
	comp, err := config.New(slog.Default(), b, config.ComponentOptions{Persistence: config.NewMemory(10)},
		config.Registration{Component: "so", Modules: []config.Module{{Name: "so", YANG: stateModule}}, State: []config.StateProvider{memProvider{mem}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	t.Cleanup(func() { _ = comp.Stop(context.Background()) })
	srv := New(slog.Default(), comp.Datastore(), Options{Bus: b, SampleFloor: 10 * time.Millisecond, State: comp})
	t.Cleanup(srv.Close)
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	srv.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &stateRig{comp: comp, bus: b, mem: mem, client: gpb.NewGNMIClient(conn), mi: miv1.NewManagementServiceClient(conn), srv: srv}
}

// setSystem commits the system config and waits for the component to
// apply it, so the re-exports are from that generation.
func (r *stateRig) setSystem(t *testing.T, js string) {
	t.Helper()
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", js)}}); err != nil {
		t.Fatal(err)
	}
	_, gen := r.comp.Datastore().Running()
	deadline := time.Now().Add(3 * time.Second)
	for r.comp.Statuses()["so"].Generation != gen && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if r.comp.Statuses()["so"].Generation != gen {
		t.Fatalf("generation %d not applied", gen)
	}
}

func (r *stateRig) changed(prefix string) {
	r.bus.Publish(bus.StateChanged("so", prefix))
}

// getJSON reads one path with the type and decodes the value.
func getJSON(t *testing.T, c gpb.GNMIClient, path string, typ gpb.GetRequest_DataType) (any, codes.Code) {
	t.Helper()
	resp, err := c.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{gp(path)}, Type: typ, Encoding: gpb.Encoding_JSON_IETF})
	if err != nil {
		return nil, code(err)
	}
	if len(resp.Notification) == 0 {
		return nil, codes.OK
	}
	var v any
	if err := json.Unmarshal(resp.Notification[0].Update[0].Val.GetJsonIetfVal(), &v); err != nil {
		t.Fatal(err)
	}
	return v, codes.OK
}

func obj(v any, keys ...string) map[string]any {
	m, _ := v.(map[string]any)
	for _, k := range keys {
		m, _ = m[k].(map[string]any)
	}
	return m
}

// OS-1, OS-18, OS-34: STATE is the config false set with the re-exports
// from the applied generation, OPERATIONAL the same without them, ALL
// both with configuration, CONFIG nothing under a state path; the
// sensitive re-export reads as the configuration leaf does, as stored
// (ADR 0061, amendment of 2026-12-02).
func TestGetStateOperationalAndAll(t *testing.T) {
	r := newStateRig(t)
	r.setSystem(t, `{"config":{"hostname":"h","secret":"s"}}`)
	state, _ := getJSON(t, r.client, "/system", gpb.GetRequest_STATE)
	st := obj(state, "state")
	if _, has := obj(state)["config"]; has || st["hostname"] != "h" || fmt.Sprint(st["mtu"]) != "1500" || st["secret"] != "s" || st["up"] != true || fmt.Sprint(obj(st, "counters")["pkts"]) != "10" {
		t.Fatalf("STATE: %v", state)
	}
	oper, _ := getJSON(t, r.client, "/system", gpb.GetRequest_OPERATIONAL)
	st = obj(oper, "state")
	if _, has := st["hostname"]; has || st["up"] != true || len(st) != 2 {
		t.Fatalf("OPERATIONAL: %v", oper)
	}
	all, _ := getJSON(t, r.client, "/system", gpb.GetRequest_ALL)
	if obj(all, "config")["hostname"] != "h" || obj(all, "config")["secret"] != "s" || obj(all, "state")["hostname"] != "h" || obj(all, "state")["up"] != true {
		t.Fatalf("ALL: %v", all)
	}
	if v, c := getJSON(t, r.client, "/system/state", gpb.GetRequest_CONFIG); c != codes.OK || v != nil {
		t.Fatalf("CONFIG under state: %v %v", v, c)
	}
	inv, _ := getJSON(t, r.client, "/inventory", gpb.GetRequest_STATE)
	items, _ := obj(inv, "items")["item"].([]any)
	if len(items) != 1 || obj(items[0], "state")["id"] != "a" || obj(items[0])["id"] != "a" {
		t.Fatalf("STATE list: %v", inv)
	}
	if v, _ := getJSON(t, r.client, "/system/state/up", gpb.GetRequest_STATE); v != true {
		t.Fatalf("STATE leaf: %v", v)
	}
	if _, c := getJSON(t, r.client, "/system/state/hostname", gpb.GetRequest_OPERATIONAL); c != codes.NotFound {
		t.Fatalf("OPERATIONAL of a re-export: %v", c)
	}
	if _, c := getJSON(t, r.client, "/inventory/items/item[id=zz]", gpb.GetRequest_STATE); c != codes.NotFound {
		t.Fatalf("STATE of an absent entry: %v", c)
	}
	if _, c := getJSON(t, r.client, "/nope", gpb.GetRequest_STATE); c != codes.InvalidArgument {
		t.Fatalf("STATE of an unknown path: %v", c)
	}
}

// reader drains one Subscribe stream on its own goroutine so a test
// can wait with a timeout without losing the message to an abandoned
// Recv.
type reader struct {
	ch   chan *gpb.SubscribeResponse
	errs chan error
}

func streamOn(t *testing.T, r *stateRig, list *gpb.SubscriptionList) *reader {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := r.client.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}); err != nil {
		t.Fatal(err)
	}
	rd := &reader{ch: make(chan *gpb.SubscribeResponse, 64), errs: make(chan error, 1)}
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				rd.errs <- err
				return
			}
			rd.ch <- resp
		}
	}()
	return rd
}

// next is one message, or none within d.
func (rd *reader) next(t *testing.T, d time.Duration) (*gpb.SubscribeResponse, bool) {
	t.Helper()
	select {
	case resp := <-rd.ch:
		return resp, true
	case err := <-rd.errs:
		t.Fatalf("stream ended: %v", err)
	case <-time.After(d):
	}
	return nil, false
}

// updates is recvUpdates over the reader: one notification, or every
// message up to the sync_response.
func (rd *reader) updates(t *testing.T, untilSync bool) (map[string]string, bool) {
	t.Helper()
	got := map[string]string{}
	for {
		resp, ok := rd.next(t, 3*time.Second)
		if !ok {
			t.Fatalf("no message within 3s; got %v", got)
		}
		switch x := resp.Response.(type) {
		case *gpb.SubscribeResponse_Update:
			for _, u := range x.Update.Update {
				got[u.Path.String()] = string(u.Val.GetJsonVal()) + string(u.Val.GetJsonIetfVal())
			}
			for _, d := range x.Update.Delete {
				got[d.String()] = "<deleted>"
			}
			if !untilSync {
				return got, true
			}
		case *gpb.SubscribeResponse_SyncResponse:
			return got, true
		}
	}
}

// OS-2, OS-11, OS-13, OS-14, OS-16: ON_CHANGE over state sends the
// initial state and sync_response, then exactly what an owner's
// state.changed changed, a delete at a removed entry, the re-export
// of a newly applied generation, and the heartbeat regardless.
func TestSubscribeStateOnChangeFromStateChanged(t *testing.T) {
	r := newStateRig(t)
	r.setSystem(t, `{"config":{"hostname":"h"}}`)
	// Two paths above the same entry re-read it once per event.
	rd := streamOn(t, r, &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{
		{Path: gp("/inventory"), Mode: gpb.SubscriptionMode_ON_CHANGE},
		{Path: gp("/inventory/items"), Mode: gpb.SubscriptionMode_ON_CHANGE},
		{Path: gp("/system/state"), Mode: gpb.SubscriptionMode_ON_CHANGE, HeartbeatInterval: uint64(300 * time.Millisecond)},
	}})
	got, synced := rd.updates(t, true)
	if !synced || got[gp("/inventory/items/item[id=a]/state/up").String()] != "true" || got[gp("/system/state/hostname").String()] != `"h"` || got[gp("/system/state/counters/pkts").String()] != "10" {
		t.Fatalf("initial %v synced=%v", got, synced)
	}
	r.mem.set("a", item{up: false, pkts: 1})
	r.changed("/inventory/items/item[id=a]")
	got, _ = rd.updates(t, false)
	if len(got) != 1 || got[gp("/inventory/items/item[id=a]/state/up").String()] != "false" {
		t.Fatalf("on-change: %v", got)
	}
	r.mem.remove("a")
	r.changed("/inventory/items/item[id=a]")
	got, _ = rd.updates(t, false)
	if len(got) != 1 || got[gp("/inventory/items/item[id=a]").String()] != "<deleted>" {
		t.Fatalf("delete at the entry: %v", got)
	}
	// A commit the component applies moves the re-export (one message,
	// from the commit's rebuild or the component's state.changed).
	r.setSystem(t, `{"config":{"hostname":"h2"}}`)
	got, _ = rd.updates(t, false)
	if got[gp("/system/state/hostname").String()] != `"h2"` {
		t.Fatalf("re-export after the commit: %v", got)
	}
	// The heartbeat resends the subscribed state unchanged.
	got, _ = rd.updates(t, false)
	if got[gp("/system/state/hostname").String()] != `"h2"` || got[gp("/system/state/up").String()] != "true" {
		t.Fatalf("heartbeat: %v", got)
	}

	// A collector that fails on the change's send ends the RPC with
	// that error (the stream fixture of subscribe_stream_test.go).
	r.mem.set("a", item{up: true, pkts: 9})
	st, cancel := newSubStream(t, 3, nil, subscribe(streamList("/inventory", gpb.SubscriptionMode_ON_CHANGE)))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.srv.Subscribe(st) }()
	st.wait(t, 2)
	r.mem.set("a", item{up: false, pkts: 9})
	r.changed("/inventory/items/item[id=a]")
	select {
	case err := <-done:
		if err != errCollectorGone {
			t.Fatalf("stream ended with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the RPC survived a failed send")
	}
}

// OS-15: a subscription to an entry that does not exist yet stays
// open and emits when the owner's event names it.
func TestSubscribeStateEntryThatAppearsLater(t *testing.T) {
	r := newStateRig(t)
	rd := streamOn(t, r, streamList("/inventory/items/item[id=n]/state/up", gpb.SubscriptionMode_ON_CHANGE))
	got, synced := rd.updates(t, true)
	if !synced || len(got) != 0 {
		t.Fatalf("initial %v synced=%v", got, synced)
	}
	r.mem.set("n", item{up: true})
	r.changed("/inventory/items/item[id=n]")
	got, _ = rd.updates(t, false)
	if len(got) != 1 || got[gp("/inventory/items/item[id=n]/state/up").String()] != "true" {
		t.Fatalf("after the entry appeared: %v", got)
	}
	// An event for an unrelated prefix is not re-read for this stream;
	// a message that is not a state change and one whose path does not
	// parse are ignored.
	r.changed("/system")
	r.bus.Publish(bus.Event{Topic: bus.TopicStateChanged, Msg: wrapperspb.String("not a state change")})
	r.changed("no leading slash")
	if resp, came := rd.next(t, 50*time.Millisecond); came {
		t.Fatalf("an unrelated event produced a message: %v", resp)
	}
}

// OS-12, OS-17: SAMPLE over state honours the floor and
// suppress_redundant, TARGET_DEFINED samples the counters leaves and
// delivers the rest on change, refuses a sample_interval, and a SAMPLE
// subscription is never delivered on change.
func TestSubscribeStateSampleAndTargetDefined(t *testing.T) {
	r := newStateRig(t)
	r.setSystem(t, `{"config":{"hostname":"h"}}`)

	// A SAMPLE path beside an ON_CHANGE one: the sample carries the
	// first alone.
	sample := streamList("/inventory/items/item[id=a]/state/counters", gpb.SubscriptionMode_SAMPLE)
	sample.Subscription[0].SuppressRedundant = true
	sample.Subscription = append(sample.Subscription, &gpb.Subscription{Path: gp("/system/state/up"), Mode: gpb.SubscriptionMode_ON_CHANGE})
	sample.UpdatesOnly = true
	rd := streamOn(t, r, sample)
	if resp, ok := rd.next(t, 3*time.Second); !ok || !resp.GetSyncResponse() {
		t.Fatalf("updates_only: %v", resp)
	}
	if resp, came := rd.next(t, 50*time.Millisecond); came {
		t.Fatalf("an unchanged sample was sent: %v", resp)
	}
	r.mem.set("a", item{up: true, pkts: 2}) // no event: the sample re-reads
	got, _ := rd.updates(t, false)
	if len(got) != 1 || got[gp("/inventory/items/item[id=a]/state/counters/pkts").String()] != "2" {
		t.Fatalf("sample after a change: %v", got)
	}

	target := streamList("/inventory", gpb.SubscriptionMode_TARGET_DEFINED)
	target.Subscription[0].SuppressRedundant = true
	rd = streamOn(t, r, target)
	if got, synced := rd.updates(t, true); !synced || len(got) != 4 {
		t.Fatalf("target-defined initial %v", got)
	}
	r.mem.set("a", item{up: false, pkts: 3})
	r.changed("/inventory/items/item[id=a]")
	seen := map[string]string{}
	for i := 0; i < 2; i++ {
		got, _ := rd.updates(t, false)
		for k, v := range got {
			seen[k] = v
		}
		if len(got) != 1 {
			t.Fatalf("message %d mixed counters and events: %v", i, got)
		}
	}
	if seen[gp("/inventory/items/item[id=a]/state/up").String()] != "false" || seen[gp("/inventory/items/item[id=a]/state/counters/pkts").String()] != "3" {
		t.Fatalf("target-defined: %v", seen)
	}

	bad := streamList("/inventory", gpb.SubscriptionMode_TARGET_DEFINED)
	bad.Subscription[0].SampleInterval = uint64(time.Second)
	rd = streamOn(t, r, bad)
	select {
	case err := <-rd.errs:
		if code(err) != codes.InvalidArgument {
			t.Fatalf("sample_interval under TARGET_DEFINED: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sample_interval under TARGET_DEFINED accepted")
	}

	// A SAMPLE subscription sees a commit through its next sample
	// only: one message for the change, never two.
	host := streamList("/system/state/hostname", gpb.SubscriptionMode_SAMPLE)
	host.Subscription[0].SuppressRedundant = true
	rd = streamOn(t, r, host)
	if got, synced := rd.updates(t, true); !synced || got[gp("/system/state/hostname").String()] != `"h"` {
		t.Fatalf("sample initial %v", got)
	}
	r.setSystem(t, `{"config":{"hostname":"h2"}}`)
	got, _ = rd.updates(t, false)
	if got[gp("/system/state/hostname").String()] != `"h2"` {
		t.Fatalf("sampled commit: %v", got)
	}
	if resp, came := rd.next(t, 60*time.Millisecond); came {
		t.Fatalf("a SAMPLE subscription was delivered on change: %v", resp)
	}
}
