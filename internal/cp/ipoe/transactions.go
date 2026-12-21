// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/encoding/protojson"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The relay's in-flight transaction (design/dhcpv4-relay-and-proxy.md,
// "The transaction record"; DH4-59): what a server's reply needs to
// find its way back, written to Redis before the forward so a second
// CP replica can answer the reply (ADR 0031 point 3: live state,
// rebuildable by the client's retransmission; its loss costs one
// retransmission, never a wrong lease). Keyed by giaddr, chaddr and
// xid, the three fields a BOOTREPLY carries unchanged (rfc1542 4.1.2),
// with an index by subscriber key so a retransmitted DISCOVER finds the
// same record and a new one replaces it. The TTL is the profile's
// transaction-timeout.
type transaction struct {
	Key     string `json:"key"`
	AC      string `json:"ac"`
	Mode    string `json:"mode"`
	Gateway string `json:"gateway"`
	MAC     string `json:"mac"`
	Xid     uint32 `json:"xid"`
	// Identity is the client identity the lease record carries (rfc2131
	// 4.2: option 61, else chaddr).
	Identity string `json:"identity"`
	// Circuit is the arrival the request came with, as protojson, so
	// the reply is injected with the exact encapsulation the subscriber
	// spoke on (an N:1 circuit's inner tag is the arrival's).
	Circuit json.RawMessage `json:"circuit"`
	// Inserted82: we appended the relay agent information, so the
	// server's echo is ours to strip (rfc3046 2.1, DH4-44).
	Inserted82 bool `json:"inserted82,omitempty"`
	// Admitted: the forwarded frame ran the Authenticate stage, so an
	// outcome without a session abandons the attempt.
	Admitted bool `json:"admitted,omitempty"`
	// Admission is what the Commit at the ACK needs of the admitted
	// frame; nil on a forward that admitted nothing (a bound client's
	// renewal).
	Admission *pipeline.Admission `json:"admission,omitempty"`
	// Request is what the session keeps of a forwarded DHCPREQUEST, its
	// options as the client sent them (ADR 0128), for the Commit at the
	// server's ACK; nil for any other message.
	Request []byte    `json:"request,omitempty"`
	Servers []string  `json:"servers"`
	Replied []string  `json:"replied,omitempty"`
	Started time.Time `json:"started"`
	// Offers, under PROXY: the offered address to the server that
	// offered it, so the REQUEST's option 50 names the upstream whose
	// identifier is restored (ADR 0039 point 10).
	Offers map[string]string `json:"offers,omitempty"`

	// The DHCPv6 record's own fields (design/dhcpv6-ipoe.md "Client to
	// server", step 7). Peer is the datagram's source address, which
	// with the gateway (our level's link-address) and the inner
	// transaction-id is what a Relay-reply carries back unchanged
	// (rfc9915 9.2, 19.3) and so the record's key in the MAC's place;
	// DUID is the client's, checked against the reply's Client
	// Identifier; LinkLocal is the client's own link-local (the
	// innermost level's peer-address behind an LDRA, rfc6221 6.1), the
	// install's next hop; Type is the message forwarded (a Release's
	// Reply grants nothing); Relayed says the arrival was a Relay-forward
	// chain, so the reply is unwrapped one level and sent to 547;
	// Hostname and VendorClass are the forwarded message's evidence for
	// the Dhcpv6Evidence arm; Offers6 maps an advertised address or
	// prefix to the upstream's DUID as hex (ADR 0040 point 10).
	Peer        string            `json:"peer,omitempty"`
	DUID        string            `json:"duid,omitempty"`
	LinkLocal   string            `json:"link_local,omitempty"`
	Type        uint8             `json:"type,omitempty"`
	Relayed     bool              `json:"relayed,omitempty"`
	Hostname    string            `json:"hostname,omitempty"`
	VendorClass string            `json:"vendor_class,omitempty"`
	Offers6     map[string]string `json:"offers6,omitempty"`
}

// id is the record's name: giaddr, chaddr and xid for DHCPv4; the
// gateway, the peer-address and the inner transaction-id for DHCPv6.
func (tx *transaction) id() string {
	if tx.Peer != "" {
		return txID(tx.Gateway, tx.Peer, tx.Xid)
	}
	return txID(tx.Gateway, tx.MAC, tx.Xid)
}

func txID(gateway, mac string, xid uint32) string {
	return fmt.Sprintf("%s:%s:%08x", gateway, mac, xid)
}

// circuitRef decodes the arrival the record carries.
func (tx *transaction) circuitRef() *cpriv1.CircuitRef {
	ref := &cpriv1.CircuitRef{}
	_ = protojson.Unmarshal(tx.Circuit, ref) // written by protojson.Marshal below
	return ref
}

// unanswered is the servers the transaction heard nothing from.
func (tx *transaction) unanswered() []string {
	replied := map[string]bool{}
	for _, s := range tx.Replied {
		replied[s] = true
	}
	var out []string
	for _, s := range tx.Servers {
		if !replied[s] {
			out = append(out, s)
		}
	}
	return out
}

// txStore is the records over one Redis, scoped by shard as the lock
// is. The client's timeouts are the lock's: a Redis that does not
// answer in a second is away and the frame is refused.
type txStore struct {
	c      *redis.Client
	prefix string
}

// newTxStore opens the records of one kind ("dhcp4tx" or "dhcp6tx")
// in the shard's Redis.
func newTxStore(addr, shard, kind string) *txStore {
	return &txStore{
		c:      redis.NewClient(&redis.Options{Addr: addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, MaxRetries: -1}),
		prefix: "osvbng:" + shard + ":" + kind + ":",
	}
}

func (s *txStore) close() error { return s.c.Close() }

var errNoTransaction = errors.New("no transaction")

// recordLife is how long a record stays in Redis: three times the
// profile's transaction-timeout. A reply is taken only within the
// timeout (late), but the record must outlive it to be read as timed
// out: the per-server timeout counters (DH4-64) and the DHCPv6 proxy's
// answer to a silent upstream (ADR 0040 point 10) both come from the
// previous record of the key, which the client's retransmission finds
// one retransmission timer later (rfc2131 4.1: 4 s doubling; rfc9915
// 7.6: REN_TIMEOUT 10 s doubling). A record that ended with its
// timeout was never there to be found: no timeout was ever counted
// and a proxied client heard nothing until its lease ended.
func recordLife(timeout time.Duration) time.Duration { return 3 * timeout }

// late reports a record past its transaction's timeout: a server's
// reply to it is dropped and counted, the client having retransmitted
// or given up.
func (tx *transaction) late(now time.Time, timeout time.Duration) bool {
	return !now.Before(tx.Started.Add(timeout))
}

// begin writes the record and its key index, replacing the key's
// previous transaction. It returns the servers the previous record was
// still waiting on past its timeout, for the per-server timeout
// counters (DH4-64), and the previous record's offers when the new
// frame continues the same exchange (the same xid: a REQUEST after the
// OFFERs), so the proxy's selection survives the rewrite.
func (s *txStore) begin(ctx context.Context, tx *transaction, ttl, timeout time.Duration) (timedOut []string, err error) {
	prev, err := s.byKey(ctx, tx.Key)
	if err != nil && !errors.Is(err, errNoTransaction) {
		return nil, err
	}
	if prev != nil {
		if prev.Xid == tx.Xid && tx.Offers == nil {
			tx.Offers = prev.Offers
		}
		if tx.Offers6 == nil {
			// A DHCPv6 Request carries a new transaction-id (18.2.2),
			// so the Advertises' offers follow the key, not the xid.
			tx.Offers6 = prev.Offers6
		}
		if !tx.Started.Before(prev.Started.Add(timeout)) {
			timedOut = prev.unanswered()
		}
		if prev.id() != tx.id() {
			_ = s.c.Del(ctx, s.prefix+prev.id()).Err()
		}
	}
	raw, err := json.Marshal(tx)
	if err != nil { // covskip: the record holds JSON-able fields only
		return nil, err
	}
	pipe := s.c.TxPipeline()
	pipe.Set(ctx, s.prefix+tx.id(), raw, ttl)
	pipe.Set(ctx, s.prefix+"key:"+tx.Key, tx.id(), ttl)
	if _, err := pipe.Exec(ctx); err != nil { // covskip: Redis dying between the index read above and this write
		return nil, fmt.Errorf("transaction record: %w", err)
	}
	return timedOut, nil
}

// update rewrites a record found by get (a reply recorded against it),
// keeping its remaining life.
func (s *txStore) update(ctx context.Context, tx *transaction) error {
	raw, err := json.Marshal(tx)
	if err != nil { // covskip: the record holds JSON-able fields only
		return err
	}
	if err := s.c.Set(ctx, s.prefix+tx.id(), raw, redis.KeepTTL).Err(); err != nil { // covskip: Redis dying between the get and this write under the same lock
		return fmt.Errorf("transaction record: %w", err)
	}
	return nil
}

// get finds the transaction a reply belongs to.
func (s *txStore) get(ctx context.Context, gateway net.IP, mac net.HardwareAddr, xid uint32) (*transaction, error) {
	return s.load(ctx, s.prefix+txID(gateway.String(), mac.String(), xid))
}

// get6 finds the transaction a Relay-reply belongs to: our level's
// link-address and peer-address and the inner transaction-id.
func (s *txStore) get6(ctx context.Context, gateway, peer net.IP, xid uint32) (*transaction, error) {
	return s.load(ctx, s.prefix+txID(gateway.String(), peer.String(), xid))
}

// byKey finds the key's current transaction, if any.
func (s *txStore) byKey(ctx context.Context, key string) (*transaction, error) {
	id, err := s.c.Get(ctx, s.prefix+"key:"+key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, errNoTransaction
	}
	if err != nil {
		return nil, fmt.Errorf("transaction index: %w", err)
	}
	return s.load(ctx, s.prefix+id)
}

func (s *txStore) load(ctx context.Context, name string) (*transaction, error) {
	raw, err := s.c.Get(ctx, name).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errNoTransaction
	}
	if err != nil {
		return nil, fmt.Errorf("transaction record: %w", err)
	}
	tx := &transaction{}
	if err := json.Unmarshal(raw, tx); err != nil {
		return nil, fmt.Errorf("transaction record %s: %w", name, err)
	}
	return tx, nil
}

// end removes a finished transaction (the ACK or NAK that closed it).
func (s *txStore) end(ctx context.Context, tx *transaction) {
	_ = s.c.Del(ctx, s.prefix+tx.id(), s.prefix+"key:"+tx.Key).Err()
}
