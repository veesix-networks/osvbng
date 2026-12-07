// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"time"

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

// write appends the tunnel's record with the channel state it is
// handed. It is the channel's record function.
func (t *tunnel) write(st channelState) error {
	_, err := t.cfg.journal.Append(&journalv1.Record{
		Kind: journalv1.Kind_KIND_L2TP_TUNNEL,
		Key:  t.cfg.id,
		Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: t.record(st)},
	})
	return err
}

// erase deletes the tunnel's record.
func (t *tunnel) erase() {
	erase(t.cfg)
}

func erase(cfg tunnelConfig) {
	if _, err := cfg.journal.Delete(journalv1.Kind_KIND_L2TP_TUNNEL, cfg.id); err != nil {
		// A record left behind is withdrawn or cleared by the next
		// restore: its peer no longer answers.
		cfg.log.Error("l2tp: tunnel record not deleted", "tunnel", cfg.id, "error", err)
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
		Queue:             st.queue,
		Resynchronised:    st.resynchronised,
		PeerVendorName:    t.peerVendorName,
	}
	if !t.establishedAt.IsZero() {
		rec.EstablishedAt = timestamppb.New(t.establishedAt)
	}
	// "A call still in its exchange"; an established call of ours lives
	// on its session's context, and an established call of a peer's on
	// the L2tpSession the component placed for it (ADR 0087 point 1). A
	// call whose ICCN is sent and not yet acknowledged is still listed:
	// its owner has not been told, so no context holds it.
	for _, c := range t.calls {
		if c.state == callEstablished {
			continue
		}
		rec.Calls = append(rec.Calls, &journalv1.L2TpTunnelRecord_Call{
			Key:              c.key,
			LocalSessionId:   uint32(c.local),
			PeerSessionId:    uint32(c.peer),
			CallSerialNumber: c.serial,
			IcrqSent:         c.state != callWaitTunnel,
		})
	}
	return rec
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
		erase(cfg)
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
