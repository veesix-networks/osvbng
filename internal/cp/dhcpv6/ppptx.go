// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
)

// The in-flight transaction of a message relayed from a PPP link (ADR
// 0106 point 4): what a server's Relay-reply needs to find the session
// again, written to Redis before the forward so that any CP replica
// can take the reply (ADR 0031 point 3: live state, rebuilt by the
// client's retransmission; its loss costs one retransmission, never a
// wrong lease). Keyed by the gateway, the peer-address and the inner
// transaction-id, the three fields a Relay-reply brings back unchanged
// (rfc9915 9.2, 19.3), with an index by subscriber key so that a new
// message of the key replaces its previous record. The IPoE frontend's
// record is its own (it is DHCPv4's too, and names a circuit and a
// MAC); the two live under different names in the shard.
type pppTx struct {
	Key string `json:"key"`
	// Access is the frontend whose session the key is (its
	// AccessProtocol): a reply is taken by that frontend alone.
	Access  string `json:"access"`
	Mode    string `json:"mode"`
	Gateway string `json:"gateway"`
	Peer    string `json:"peer"`
	Xid     uint32 `json:"xid"`
	// DUID is the client's, which the reply's Client Identifier must
	// equal: two links may share a link-local (an IPv6CP identifier is
	// unique on its link only).
	DUID string `json:"duid"`
	// Type is the message forwarded: a Release's Reply grants nothing.
	Type uint8 `json:"type"`
	// Request is what the session keeps of a message a Reply may bind it
	// on (ADR 0128), for the bind at the server's Reply; nil otherwise.
	Request     []byte    `json:"request,omitempty"`
	Hostname    string    `json:"hostname,omitempty"`
	VendorClass string    `json:"vendor_class,omitempty"`
	Replied     []string  `json:"replied,omitempty"`
	Started     time.Time `json:"started"`
	// Offers, under PROXY: an advertised address or prefix to the DUID,
	// as hex, of the upstream that advertised it (ADR 0040 point 10).
	Offers map[string]string `json:"offers,omitempty"`
}

func (tx *pppTx) id() string { return pppTxID(tx.Gateway, tx.Peer, tx.Xid) }

func pppTxID(gateway, peer string, xid uint32) string {
	return fmt.Sprintf("%s:%s:%06x", gateway, peer, xid)
}

// renewalTimedOut: the record is a renewal's that no server answered
// within the timeout, the upstream being silent.
func (tx *pppTx) renewalTimedOut(now time.Time, timeout time.Duration) bool {
	return (tx.Type == TypeRenew || tx.Type == TypeRebind) && len(tx.Replied) == 0 && !now.Before(tx.Started.Add(timeout))
}

// Transactions is the records of the PPP relay over the shard's Redis.
// One is shared by every frontend that carries PPP. The client's
// timeouts are the per-key lock's: a Redis that does not answer in a
// second is away and the message is dropped for the client to send
// again.
type Transactions struct {
	c      *redis.Client
	prefix string
}

// NewTransactions opens the records in the shard's Redis.
func NewTransactions(addr, shard string) *Transactions {
	return &Transactions{
		c:      redis.NewClient(&redis.Options{Addr: addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, MaxRetries: -1}),
		prefix: "osvbng:" + shard + ":dhcp6ppptx:",
	}
}

// Close releases the connection.
func (s *Transactions) Close() error { return s.c.Close() }

var errNoTransaction = errors.New("no transaction")

// begin writes the record and its key index, replacing the key's
// previous one. The previous record's offers follow the key: a Request
// carries a new transaction-id (18.2.2).
func (s *Transactions) begin(ctx context.Context, tx *pppTx, ttl time.Duration) error {
	prev, err := s.byKey(ctx, tx.Key)
	if err != nil && !errors.Is(err, errNoTransaction) {
		return err
	}
	if prev != nil {
		if tx.Offers == nil {
			tx.Offers = prev.Offers
		}
		if prev.id() != tx.id() {
			_ = s.c.Del(ctx, s.prefix+prev.id()).Err()
		}
	}
	raw, err := json.Marshal(tx)
	if err != nil { // covskip: the record holds JSON-able fields only
		return err
	}
	pipe := s.c.TxPipeline()
	pipe.Set(ctx, s.prefix+tx.id(), raw, ttl)
	pipe.Set(ctx, s.prefix+"key:"+tx.Key, tx.id(), ttl)
	if _, err := pipe.Exec(ctx); err != nil { // covskip: Redis dying between the index read above and this write
		return fmt.Errorf("transaction record: %w", err)
	}
	return nil
}

// update rewrites a record found by get, keeping its remaining life.
func (s *Transactions) update(ctx context.Context, tx *pppTx) error {
	raw, err := json.Marshal(tx)
	if err != nil { // covskip: the record holds JSON-able fields only
		return err
	}
	if err := s.c.Set(ctx, s.prefix+tx.id(), raw, redis.KeepTTL).Err(); err != nil { // covskip: Redis dying between the get and this write under the same lock
		return fmt.Errorf("transaction record: %w", err)
	}
	return nil
}

// get finds the record a Relay-reply belongs to.
func (s *Transactions) get(ctx context.Context, gateway, peer net.IP, xid uint32) (*pppTx, error) {
	return s.load(ctx, s.prefix+pppTxID(gateway.String(), peer.String(), xid))
}

// byKey finds the key's current record, if any.
func (s *Transactions) byKey(ctx context.Context, key string) (*pppTx, error) {
	id, err := s.c.Get(ctx, s.prefix+"key:"+key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, errNoTransaction
	}
	if err != nil {
		return nil, fmt.Errorf("transaction index: %w", err)
	}
	return s.load(ctx, s.prefix+id)
}

func (s *Transactions) load(ctx context.Context, name string) (*pppTx, error) {
	raw, err := s.c.Get(ctx, name).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errNoTransaction
	}
	if err != nil {
		return nil, fmt.Errorf("transaction record: %w", err)
	}
	tx := &pppTx{}
	if err := json.Unmarshal(raw, tx); err != nil {
		return nil, fmt.Errorf("transaction record %s: %w", name, err)
	}
	return tx, nil
}

// end removes a finished transaction.
func (s *Transactions) end(ctx context.Context, tx *pppTx) {
	_ = s.c.Del(ctx, s.prefix+tx.id(), s.prefix+"key:"+tx.Key).Err()
}
