// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The tunnel record (ADR 0070 point 1), when it is written (point 2)
// and what a new leader does with one (points 5 and 6).
//
// What is written before what:
//
//   - the record, before the entity is applied and before the SCCRQ
//     leaves (tunnel.start), or the SCCRP or StopCCN that answers a
//     peer's SCCRQ (tunnel.accept);
//   - the record with the new Ns and the queued message, before the
//     message leaves, and the new Nr with the message's effect before
//     its acknowledgement does (the channel calls write, which reads
//     the tunnel as it stands, so a state change made before a send
//     is in the record that send writes);
//   - a call, before its ICRQ leaves or before the ICRP that answers
//     a peer's, and "established", before the SCCCN that acknowledges
//     the SCCRP or the ZLB that acknowledges a peer's SCCCN (all by
//     the rule above);
//   - the deletion, after the retransmission cycle that follows a
//     StopCCN (tunnel.remove).
//
// The record holds no secret and no Call Serial Number counter
// (design choice 3).

// tunnelJournal is the journal as a tunnel uses it. The journal
// marshals the record inside Append, so the queue's octets, which are
// the channel's own memory, are not copied here.
type tunnelJournal interface {
	Append(rec *journalv1.Record) (uint64, error)
	Delete(kind journalv1.Kind, key string) (uint64, error)
}

// ADR 0103: the queue and the calls in their exchange are not inside
// the tunnel's record. Each queued message is a record of its own,
// written when it is queued and deleted when the peer acknowledges
// it, and each call in its exchange a record of its own, written when
// what the journal knows of it changes and deleted when it is
// established or gone. The tunnel's record keeps Ns, Nr and the
// tunnel's own state. Held inside it, both were written again whole at
// every message: a burst of 10,000 calls wrote the queue and the calls
// 40,000 times over, 4 GB of journal a minute, and every tunnel's
// exchange stalled behind the disk (research/l2tp-at-scale.md).
//
// What ADR 0070 point 2 orders is kept by the order of the appends in
// one write: the deletions of what was acknowledged, the new
// messages, the calls, and the tunnel's record last. The journal is
// one ordered log, so what survives a crash is a prefix of that: a
// message or a call may be there ahead of the tunnel record that
// counts it, never the other way about, and a restore reads Ns from
// the messages when they are ahead (assemble).

// journalled is what the journal holds of a tunnel beside its record:
// the Ns of its message records, [first, next), and its call records
// by key with what each says.
type journalled struct {
	first, next uint16
	calls       map[string]callMark
}

// callMark is a call as its record has it.
type callMark struct {
	local, peer uint16
	serial      uint32
	icrqSent    bool
}

func messageKey(id string, ns uint16) string { return fmt.Sprintf("%s/m/%05d", id, ns) }

func callKey(id, key string) string { return id + "/c/" + key }

// write brings the journal to the tunnel as it stands with the
// channel state it is handed. It is the channel's record function. A
// failed append leaves kept at what was written, so the next write
// carries on from there.
func (t *tunnel) write(st channelState) error {
	j, id := t.cfg.journal, t.cfg.id
	first := st.ns - uint16(len(st.queue))
	k := &t.kept
	// A message that was queued and whose record failed has given its
	// Ns back (channel.send): its record, if it was written, goes.
	for k.next != k.first && k.next != st.ns && seqLE(st.ns, k.next) {
		if _, err := j.Delete(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey(id, k.next-1)); err != nil {
			return err
		}
		k.next--
	}
	// Acknowledged, or passed over by a resynchronisation: no longer
	// queued.
	for k.first != k.next && k.first != first && seqLE(k.first, first) {
		if _, err := j.Delete(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey(id, k.first)); err != nil {
			return err
		}
		k.first++
	}
	if k.first == k.next {
		k.first, k.next = first, first
	}
	for k.next != st.ns {
		_, err := j.Append(&journalv1.Record{
			Kind: journalv1.Kind_KIND_L2TP_MESSAGE,
			Key:  messageKey(id, k.next),
			Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{
				TunnelId: id, Message: st.queue[k.next-first], Ns: uint32(k.next),
			}},
		})
		if err != nil {
			return err
		}
		k.next++
	}
	// "A call still in its exchange"; an established call of ours lives
	// on its session's context, and an established call of a peer's on
	// the L2tpSession the component placed for it (ADR 0087 point 1). A
	// call whose ICCN is sent and not yet acknowledged still has its
	// record: its owner has not been told, so no context holds it.
	for key, c := range t.exchanging {
		if t.calls[key] != c || c.state == callEstablished {
			delete(t.exchanging, key)
			continue
		}
		mark := callMark{local: c.local, peer: c.peer, serial: c.serial, icrqSent: c.state != callWaitTunnel}
		if was, written := k.calls[key]; written && was == mark {
			continue
		}
		_, err := j.Append(&journalv1.Record{
			Kind: journalv1.Kind_KIND_L2TP_CALL,
			Key:  callKey(id, key),
			Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: id, Call: &journalv1.L2TpTunnelRecord_Call{
				Key:              key,
				LocalSessionId:   uint32(mark.local),
				PeerSessionId:    uint32(mark.peer),
				CallSerialNumber: mark.serial,
				IcrqSent:         mark.icrqSent,
			}}},
		})
		if err != nil {
			return err
		}
		k.calls[key] = mark
	}
	for key := range k.calls {
		if t.exchanging[key] != nil {
			continue
		}
		if _, err := j.Delete(journalv1.Kind_KIND_L2TP_CALL, callKey(id, key)); err != nil {
			return err
		}
		delete(k.calls, key)
	}
	_, err := j.Append(&journalv1.Record{
		Kind: journalv1.Kind_KIND_L2TP_TUNNEL,
		Key:  id,
		Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: t.record(st)},
	})
	return err
}

// erase deletes the tunnel's record and what the journal holds beside
// it.
func (t *tunnel) erase() {
	erase(t.cfg, t.kept)
	t.kept = journalled{calls: map[string]callMark{}}
}

// keptOf is what the journal may hold beside a record a restore read:
// a message record for each of its queue and a call record for each
// of its calls. A record of before ADR 0103 held both inside it and
// has neither; deleting what was never written is a deletion record
// and nothing more.
func keptOf(rec *journalv1.L2TpTunnelRecord) journalled {
	k := journalled{next: uint16(rec.GetNs()), calls: map[string]callMark{}}
	k.first = k.next - uint16(len(rec.GetQueue()))
	for _, c := range rec.GetCalls() {
		k.calls[c.GetKey()] = callMark{
			local: uint16(c.GetLocalSessionId()), peer: uint16(c.GetPeerSessionId()),
			serial: c.GetCallSerialNumber(), icrqSent: c.GetIcrqSent(),
		}
	}
	return k
}

func erase(cfg tunnelConfig, kept journalled) {
	failed := func(err error) {
		// A record left behind is withdrawn or cleared by the next
		// restore: its peer no longer answers.
		cfg.log.Error("l2tp: tunnel record not deleted", "tunnel", cfg.id, "error", err)
	}
	// The tunnel's record first: a message or a call no tunnel record
	// names is removed by a restore (assemble), a tunnel record whose
	// messages were gone would resume with a hole in its queue.
	if _, err := cfg.journal.Delete(journalv1.Kind_KIND_L2TP_TUNNEL, cfg.id); err != nil {
		failed(err)
		return
	}
	for ns := kept.first; ns != kept.next; ns++ {
		if _, err := cfg.journal.Delete(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey(cfg.id, ns)); err != nil {
			failed(err)
			return
		}
	}
	for key := range kept.calls {
		if _, err := cfg.journal.Delete(journalv1.Kind_KIND_L2TP_CALL, callKey(cfg.id, key)); err != nil {
			failed(err)
			return
		}
	}
}

// record is the tunnel as the journal keeps it.
func (t *tunnel) record(st channelState) *journalv1.L2TpTunnelRecord {
	rec := &journalv1.L2TpTunnelRecord{
		Id:                t.cfg.id,
		Role:              t.cfg.role,
		ResilienceGroup:   t.cfg.resilienceGroup,
		Circuit:           t.cfg.circuit,
		NetworkInstance:   t.cfg.networkInstance,
		LocalAddress:      t.cfg.localAddress.String(),
		PeerAddress:       t.cfg.peerAddress.String(),
		PeerPort:          uint32(t.peerPort),
		LocalTunnelId:     uint32(t.localID),
		PeerTunnelId:      uint32(t.peerID),
		TunnelProfile:     t.cfg.profile.name,
		ClientName:        t.cfg.clientName,
		AssignmentId:      t.cfg.assignmentID,
		State:             recordStates[t.state],
		Authenticated:     t.authenticated,
		PeerHostName:      t.peerHostName,
		PeerReceiveWindow: uint32(st.peerWindow),
		Ns:                uint32(st.ns),
		Nr:                uint32(st.nr),
		Resynchronised:    st.resynchronised,
		PeerVendorName:    t.peerVendorName,
	}
	if !t.establishedAt.IsZero() {
		rec.EstablishedAt = timestamppb.New(t.establishedAt)
	}
	return rec
}

// replayed is the l2tp records of a journal as a restore replayed
// them: the tunnels by id, the messages and the calls by their own
// keys.
type replayed struct {
	tunnels  map[string]*journalv1.L2TpTunnelRecord
	messages map[string]*journalv1.L2TpMessageRecord
	calls    map[string]*journalv1.L2TpCallRecord
}

// assemble makes every tunnel record whole for the restore that reads
// it: its queue from the tunnel's message records, oldest first, and
// its calls from the tunnel's call records (ADR 0103).
//
//   - A message or a call whose tunnel has no record is what the end of
//     a tunnel left behind (erase deletes the tunnel's record first),
//     and is deleted.
//   - A record that still holds its queue or its calls inside it is one
//     of before ADR 0103. It is authoritative as it stands, since no
//     write of the new shape leaves one behind: its messages and calls
//     are written as their own records and the record again without
//     them, so the tunnel carries on in the one shape.
//   - Otherwise the messages are the queue. A crash may have kept a
//     message and lost the tunnel record that counted it (write's
//     order), so Ns is read forward from the last message.
func assemble(j tunnelJournal, log *slog.Logger, r replayed) error {
	messages := map[string][]string{}
	for key, m := range r.messages {
		messages[m.GetTunnelId()] = append(messages[m.GetTunnelId()], key)
	}
	calls := map[string][]string{}
	for key, c := range r.calls {
		calls[c.GetTunnelId()] = append(calls[c.GetTunnelId()], key)
	}
	drop := func(kind journalv1.Kind, keys []string) error {
		for _, key := range keys {
			if _, err := j.Delete(kind, key); err != nil {
				return err
			}
		}
		return nil
	}
	for id, keys := range messages {
		if r.tunnels[id] == nil {
			log.Info("l2tp: messages of a tunnel with no record, removed at the restore", "tunnel", id, "messages", len(keys))
			if err := drop(journalv1.Kind_KIND_L2TP_MESSAGE, keys); err != nil {
				return err
			}
		}
	}
	for id, keys := range calls {
		if r.tunnels[id] == nil {
			log.Info("l2tp: calls of a tunnel with no record, removed at the restore", "tunnel", id, "calls", len(keys))
			if err := drop(journalv1.Kind_KIND_L2TP_CALL, keys); err != nil {
				return err
			}
		}
	}
	for id, rec := range r.tunnels {
		if len(rec.GetQueue()) > 0 || len(rec.GetCalls()) > 0 {
			if err := reshape(j, rec, messages[id], calls[id], drop); err != nil {
				return err
			}
			continue
		}
		// Oldest first: every Ns of one tunnel's queue is within half
		// the sequence space of its record's (5.8).
		base := uint16(rec.GetNs()) - 32768
		keys := messages[id]
		slices.SortFunc(keys, func(a, b string) int {
			return int(uint16(r.messages[a].GetNs())-base) - int(uint16(r.messages[b].GetNs())-base)
		})
		for _, key := range keys {
			rec.Queue = append(rec.Queue, r.messages[key].GetMessage())
		}
		if n := len(keys); n > 0 {
			if next := uint16(r.messages[keys[n-1]].GetNs()) + 1; seqLE(uint16(rec.GetNs()), next) {
				rec.Ns = uint32(next)
			}
		}
		for _, key := range calls[id] {
			rec.Calls = append(rec.Calls, r.calls[key].GetCall())
		}
	}
	return nil
}

// reshape writes a record of before ADR 0103 in the shape since: its
// queue and its calls as their own records, anything else the journal
// held under the tunnel's name removed, and the record without them.
// rec keeps both for the restore that goes on to read it.
func reshape(j tunnelJournal, rec *journalv1.L2TpTunnelRecord, messages, calls []string, drop func(journalv1.Kind, []string) error) error {
	id := rec.GetId()
	if err := drop(journalv1.Kind_KIND_L2TP_MESSAGE, messages); err != nil {
		return err
	}
	if err := drop(journalv1.Kind_KIND_L2TP_CALL, calls); err != nil {
		return err
	}
	ns := uint16(rec.GetNs()) - uint16(len(rec.GetQueue()))
	for _, m := range rec.GetQueue() {
		if _, err := j.Append(&journalv1.Record{
			Kind: journalv1.Kind_KIND_L2TP_MESSAGE,
			Key:  messageKey(id, ns),
			Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: id, Message: m, Ns: uint32(ns)}},
		}); err != nil {
			return err
		}
		ns++
	}
	for _, c := range rec.GetCalls() {
		if _, err := j.Append(&journalv1.Record{
			Kind: journalv1.Kind_KIND_L2TP_CALL,
			Key:  callKey(id, c.GetKey()),
			Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: id, Call: c}},
		}); err != nil {
			return err
		}
	}
	slim := proto.Clone(rec).(*journalv1.L2TpTunnelRecord)
	slim.Queue, slim.Calls = nil, nil
	_, err := j.Append(&journalv1.Record{
		Kind: journalv1.Kind_KIND_L2TP_TUNNEL,
		Key:  id,
		Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: slim},
	})
	return err
}

// replayer is the journal as a reader of the l2tp records uses it.
type replayer interface {
	tunnelJournal
	Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error
}

// replay reads the l2tp records of a journal: the tunnels by id, the
// messages and the calls by their own keys, each as its newest record
// left it.
func replay(j replayer) (replayed, error) {
	r := replayed{
		tunnels:  map[string]*journalv1.L2TpTunnelRecord{},
		messages: map[string]*journalv1.L2TpMessageRecord{},
		calls:    map[string]*journalv1.L2TpCallRecord{},
	}
	if err := j.Replay(journalv1.Kind_KIND_L2TP_TUNNEL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(r.tunnels, rec.GetKey())
		} else {
			r.tunnels[rec.GetKey()] = rec.GetL2TpTunnel()
		}
		return nil
	}); err != nil {
		return r, fmt.Errorf("l2tp: replay of the tunnel records: %w", err)
	}
	if err := j.Replay(journalv1.Kind_KIND_L2TP_MESSAGE, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(r.messages, rec.GetKey())
		} else {
			r.messages[rec.GetKey()] = rec.GetL2TpMessage()
		}
		return nil
	}); err != nil {
		return r, fmt.Errorf("l2tp: replay of the message records: %w", err)
	}
	if err := j.Replay(journalv1.Kind_KIND_L2TP_CALL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(r.calls, rec.GetKey())
		} else {
			r.calls[rec.GetKey()] = rec.GetL2TpCall()
		}
		return nil
	}); err != nil {
		return r, fmt.Errorf("l2tp: replay of the call records: %w", err)
	}
	return r, nil
}

// ToFormat1 writes the l2tp records of a journal as a control plane
// of before ADR 0103 reads them (data format 1, ADR 0098 point 7):
// every tunnel record with its queue and its calls inside it, and no
// message or call record left. It is the way back that a rollback of
// the packages runs on a stopped control plane's data.
//
// A tunnel's record is written whole before its message and call
// records are deleted, so a conversion that stops half way leaves a
// record with both inside it and records beside it, which either
// control plane reads as the record alone (assemble's second case).
func ToFormat1(j replayer, log *slog.Logger) error {
	r, err := replay(j)
	if err != nil {
		return err
	}
	if err := assemble(j, log, r); err != nil {
		return err
	}
	for id, rec := range r.tunnels {
		if len(rec.GetQueue()) == 0 && len(rec.GetCalls()) == 0 {
			continue
		}
		if _, err := j.Append(&journalv1.Record{
			Kind: journalv1.Kind_KIND_L2TP_TUNNEL,
			Key:  id,
			Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: rec},
		}); err != nil {
			return err
		}
		kept := keptOf(rec)
		for ns := kept.first; ns != kept.next; ns++ {
			if _, err := j.Delete(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey(id, ns)); err != nil {
				return err
			}
		}
		for key := range kept.calls {
			if _, err := j.Delete(journalv1.Kind_KIND_L2TP_CALL, callKey(id, key)); err != nil {
				return err
			}
		}
	}
	return nil
}

// recordStates maps 7.2.1's states to the record's.
var recordStates = map[tunnelState]journalv1.L2TpTunnelRecord_State{
	tunnelWaitReply:   journalv1.L2TpTunnelRecord_STATE_WAIT_CTL_REPLY,
	tunnelWaitConn:    journalv1.L2TpTunnelRecord_STATE_WAIT_CTL_CONN,
	tunnelEstablished: journalv1.L2TpTunnelRecord_STATE_ESTABLISHED,
	tunnelStopped:     journalv1.L2TpTunnelRecord_STATE_STOPPED,
}

// restoredCall is an established call of a restored tunnel, read by
// the component from the l2tp evidence of its session's context (a
// call of ours) or from the L2tpSession placed for it (a peer's, which
// holds no Call Serial Number).
type restoredCall struct {
	key              string
	localSessionID   uint16
	peerSessionID    uint16
	callSerialNumber uint32
}

// restoreTunnel is what a new leader does with one tunnel record (ADR
// 0070 point 5). An established tunnel "resumes from its record with
// its Ns, Nr and queue, and its timers are re-armed": the tunnel is
// returned for the component to run, and its first item sends the
// Hello of point 6. A record in wait-ctl-conn that holds the peer's
// id is returned too, to send the StopCCN of row S34 and live for its
// retention. Any other record is finished here and nil is returned.
//
// cfg is the tunnel's configuration as the component rebuilds it from
// the record and the running tree, the secret included: the record
// holds none. established is the tunnel's calls that have a session
// context with l2tp evidence; a call the record still lists and a
// context also holds is established (the context is written after the
// record that last listed the call), and is not withdrawn.
func restoreTunnel(cfg tunnelConfig, host tunnelHost, rec *journalv1.L2TpTunnelRecord, established []restoredCall, now time.Time) *tunnel {
	localID := uint16(rec.GetLocalTunnelId())
	if rec.GetState() != journalv1.L2TpTunnelRecord_STATE_ESTABLISHED {
		// "A tunnel still in SCCRQ, SCCRP or SCCCN ... is withdrawn,
		// never resumed ... and the entity is deleted." A record in
		// the retention after a StopCCN has nothing left to resume
		// either: its sessions were told when it stopped. An
		// originator's record in its exchange never holds the peer's
		// id, which is learned with the SCCRP that establishes the
		// tunnel, so nothing is sent (row S34: "when the record holds
		// the peer's id").
		for _, c := range rec.GetCalls() {
			host.callFailed(c.GetKey(), failWithdrawn)
		}
		if rec.GetState() == journalv1.L2TpTunnelRecord_STATE_WAIT_CTL_CONN && rec.GetPeerTunnelId() != 0 {
			// A receiver's record holds the peer's id from its SCCRQ:
			// "One StopCCN ... is sent", through the entity the old
			// leader placed, behind the SCCRP the record's queue still
			// holds, and the tunnel is kept for the retention like any
			// we close (5.7).
			t := continueTunnel(cfg, host, rec, cfg.profile.maxRetransmissionsNotEstablished)
			t.state = tunnelWaitConn
			t.queue.put(item{kind: itemWithdraw})
			t.publish()
			return t
		}
		host.deleteTunnel(cfg.id)
		erase(cfg, keptOf(rec))
		// The peer may hold the id for a cycle yet (L2TP-191).
		cfg.ids.release(localID, now.Add(retransmissionCycle(cfg.profile)))
		return nil
	}

	t := continueTunnel(cfg, host, rec, cfg.profile.maxRetransmissions)
	t.state = tunnelEstablished
	t.peerHostName = rec.GetPeerHostName()
	t.peerVendorName = rec.GetPeerVendorName()
	t.authenticated = rec.GetAuthenticated()
	t.establishedAt = rec.GetEstablishedAt().AsTime()
	for _, e := range established {
		c := &call{
			key:    e.key,
			state:  callEstablished,
			local:  e.localSessionID,
			peer:   e.peerSessionID,
			serial: e.callSerialNumber,
		}
		t.calls[c.key] = c
		t.byLocal[c.local] = c
		t.byPeer[c.peer] = c
		t.sessions.claim(c.local)
	}
	for _, c := range rec.GetCalls() {
		if _, held := t.calls[c.GetKey()]; !held {
			t.withdrawn = append(t.withdrawn, c)
		}
	}
	t.queue.put(item{kind: itemResume})
	t.publish()
	return t
}

// continueTunnel is a tunnel with its record's ids and channel: the
// Ns, Nr and queue as they were written, and the one forward
// resynchronisation of ADR 0070 point 6, which restoreChannel grants.
func continueTunnel(cfg tunnelConfig, host tunnelHost, rec *journalv1.L2TpTunnelRecord, count uint32) *tunnel {
	t := makeTunnel(cfg, host, uint16(rec.GetLocalTunnelId()))
	cfg.ids.claim(t.localID)
	t.peerID = uint16(rec.GetPeerTunnelId())
	t.peerPort = uint16(rec.GetPeerPort())
	t.ch = restoreChannel(t.channelConfig(count), channelState{
		ns:             uint16(rec.GetNs()),
		nr:             uint16(rec.GetNr()),
		queue:          rec.GetQueue(),
		peerWindow:     uint16(rec.GetPeerReceiveWindow()),
		resynchronised: rec.GetResynchronised(),
	})
	t.ch.peerTunnelID = t.peerID
	t.resyncs = rec.GetResynchronised()
	// The journal holds a record for each message and each call the
	// record was assembled from; the calls a restore withdraws are in
	// no exchange of this tunnel and go with its first write.
	t.kept = keptOf(rec)
	return t
}

// resume is the first item of a restored tunnel. ADR 0070 point 6:
// "At a restore the leader sends a Hello on every established tunnel
// at once"; the record's queue leaves ahead of it. Point 5: "a
// session still in ICRQ, ICRP or ICCN, is withdrawn, never resumed
// ... One StopCCN or CDN is sent when the record holds the peer's id,
// nothing otherwise".
func (t *tunnel) resume(now time.Time) {
	t.host.count("tunnels-restored", 1)
	t.hello(now)
	withdrawn := t.withdrawn
	t.withdrawn = nil
	for _, c := range withdrawn {
		local, peer := uint16(c.GetLocalSessionId()), uint16(c.GetPeerSessionId())
		// A failed write on the way closed the tunnel: nothing more
		// may be sent, and every owner is still told.
		if peer != 0 && t.state == tunnelEstablished {
			// Row S35.
			t.cdn(now, peer, local, resultCallWithdrawn)
		}
		if local != 0 {
			// The peer may send for the id until it has cleaned up
			// (L2TP-191).
			t.sessions.release(local, now.Add(retransmissionCycle(t.cfg.profile)))
		}
		t.host.callFailed(c.GetKey(), failWithdrawn)
	}
	t.emptied(now)
}
