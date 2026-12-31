// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// The datastore (ADR 0019, cp-config-and-reconcile.md "Datastore and
// transactions", ledger CFG-37, CFG-39, CFG-40, CFG-45):
//
//   - running is always a valid tree (CFG-37): a commit validates the
//     candidate against the schema and every component verifier
//     before anything changes, and fails as a whole or not at all
//     (RFC 6241 8.3.4.1, CFG-39);
//   - candidates are per principal, opened as a copy of running at a
//     base generation; a commit whose base is no longer running fails
//     with ErrConflict instead of merging (research note, options);
//   - every commit is a new generation holding the whole tree, so
//     rollback is a forward commit of an earlier tree and no component
//     ever runs backwards;
//   - a confirmed commit reverts to the previous generation unless
//     confirmed within its timeout; a follow-up resets the timer;
//     cancel reverts at once; a token lets any session confirm; a
//     restart with an unconfirmed commit pending restores the previous
//     generation (RFC 6241 8.4, CFG-40);
//   - every change is classified for impact; disruptive classes need
//     an explicit acknowledgement and dataplane-restart changes are
//     staged, never applied silently (ADR 0022, CFG-45).
//
// Resilience contract (rule 10): generations live in Persistence,
// which every CP replica reads; a replica that takes a shard opens
// the datastore from the same records and reaches the same running
// tree. Candidates and the confirmed-commit timer are process state
// and are lost with the process, which is what a restart before
// confirmation means.

// Verifier is a component's cross-node rule, named by osvbng:validate.
// It sees the whole candidate and returns errors naming paths; it
// never touches live state.
type Verifier func(t *Tree) error

// Generation is one committed configuration.
type Generation struct {
	Number    uint64
	Principal string
	Frontend  string
	Message   string
	// LockOwner is the CommitRequest.LockOwner the commit carried: the
	// one frontend-neutral identity of the requester (a NETCONF
	// session's owner string, empty for the frontends without locks).
	// A frontend that publishes the change names the requester from it
	// (rfc6470's changed-by). Not persisted: it names a session of
	// this process life.
	LockOwner string
	At        time.Time
	tree      *Tree
	// Changes from the predecessor, assessed for impact.
	Changes []Assessment
	// Staged holds the dataplane-restart changes this generation
	// accepted into running but did not realize (CFG-45).
	Staged []Assessment
	// Unconfirmed is set while a confirmed commit awaits confirmation.
	Unconfirmed bool
}

// Tree returns a copy of the generation's tree.
func (g *Generation) Tree() *Tree { return g.tree.Clone() }

// Candidate is one working copy of running, held under a key. The mi
// service and the CLI key a candidate by its principal (one per
// principal, GL-15); the NETCONF frontend keys a session's private
// candidate by its session (ADR 0061 point 2), so the key and the
// principal a commit records come apart (CommitRequest.Candidate).
type Candidate struct {
	Key  string
	Base uint64
	tree *Tree
}

// Tree is the editable copy. Edits are plain tree operations; nothing
// is validated until Validate or Commit.
func (c *Candidate) Tree() *Tree { return c.tree }

// Edit applies one edit to the candidate whole or not at all. A tree
// operation makes the path to its node before it types the value, and
// a document is merged a member at a time, so one that fails part way
// has already changed the tree it was given: a `set` of a pool's
// prefix refused for its pattern left the pool itself in the
// candidate, an entry nobody asked for that the next commit carried.
// The edit therefore runs on a copy, which becomes the candidate only
// when it succeeds; a refused edit leaves the candidate as it was.
func (c *Candidate) Edit(f func(*Tree) error) error {
	next := c.tree.Clone()
	if err := f(next); err != nil {
		return err
	}
	c.tree = next
	return nil
}

// CommitRequest carries who commits, through which frontend, with
// which acknowledgements, and the confirmed-commit parameters.
type CommitRequest struct {
	Principal string
	Frontend  string
	Message   string
	// Candidate is the key of the candidate a Commit consumes; empty
	// names the principal's own.
	Candidate string
	// LockOwner is the requester's identity for the running lock (RFC
	// 6241 7.5): while a lock is held, a commit, a Transaction or a
	// Rollback whose LockOwner is not the holder is refused. A frontend
	// without locks leaves it empty, and a NETCONF lock then blocks it,
	// which is what 7.5 asks of the non-NETCONF paths. A confirmed
	// commit records it so Lock can tell the issuing session.
	LockOwner string
	// Acknowledge lists the impact classes the principal accepts.
	Acknowledge []Impact
	// Confirmed asks for a confirmed commit with Timeout (default 600
	// seconds, RFC 6241 8.4.5.1). Token confirms or follows up a
	// pending confirmed commit from any session. ConfirmToken names
	// the token a new confirmed commit gets; the gNMI commit-confirmed
	// extension has the client choose it (its id), other frontends
	// leave it empty and receive a generated one.
	Confirmed    bool
	Timeout      time.Duration
	Token        string
	ConfirmToken string
}

// Errors the transaction verbs return.
var (
	ErrNoCandidate     = errors.New("no candidate for this principal")
	ErrCandidateExists = errors.New("principal already has a candidate")
	ErrConflict        = errors.New("running changed since the candidate was opened")
	ErrInvalid         = errors.New("candidate is not a valid configuration")
	ErrNoSuchGen       = errors.New("no such generation")
	ErrNoPending       = errors.New("no confirmed commit pending")
	ErrBadToken        = errors.New("confirm token does not match")
	// ErrPendingConfirm refuses a lock while another owner's confirmed
	// commit awaits confirmation (RFC 6241 7.5).
	ErrPendingConfirm = errors.New("a confirmed commit by another session is pending")
)

// ErrLocked is a commit, a lock or an unlock refused because another
// owner holds the running lock (RFC 6241 7.5, 8.3.4.1); Holder names
// it so the frontend can tell the client who (lock-denied's
// session-id, gNMI's FailedPrecondition message).
type ErrLocked struct{ Holder string }

func (e *ErrLocked) Error() string { return "running is locked by " + e.Holder }

const DefaultConfirmTimeout = 600 * time.Second

// Datastore holds running, the generation history, the candidates
// and the pending confirmed commit.
type Datastore struct {
	log         *slog.Logger
	s           *Schema
	persist     Persistence
	verifiers   map[string]Verifier
	classifiers []Classifier
	retain      int
	onCommit    func(*Generation)
	onConfirm   func(ConfirmEvent)

	mu      sync.Mutex
	running *Tree
	gen     uint64
	history []*Generation
	cands   map[string]*Candidate
	pending *pendingConfirm
	// lock is the running lock's holder (RFC 6241 7.5), empty when
	// free; lockedAt is when it was taken, for netconf-state.
	lock     string
	lockedAt time.Time
	// unlocked are called after the running lock is released
	// (OnUnlock).
	unlocked []func()
	now      func() time.Time
	after    func(time.Duration, func()) *time.Timer
}

type pendingConfirm struct {
	number   uint64
	revertTo uint64
	token    string
	// owner is the LockOwner of the request that issued the confirmed
	// commit; Lock by anyone else is refused while it is pending.
	// principal and frontend are the same request's, for the events
	// the procedure's later steps raise without a request of their own
	// (Confirm, SetTimeout, CancelCommit, the timer).
	owner     string
	principal string
	frontend  string
	timeout   time.Duration
	timer     *time.Timer
}

// ConfirmEventKind is one step of the confirmed-commit procedure
// (RFC 6241 8.4), in rfc6470's vocabulary for netconf-confirmed-commit.
type ConfirmEventKind int

const (
	// ConfirmStart: a confirmed commit opened a pending one.
	ConfirmStart ConfirmEventKind = iota
	// ConfirmExtend: a follow-up confirmed commit or SetTimeout reset
	// the timer.
	ConfirmExtend
	// ConfirmComplete: the confirming commit or Confirm made it
	// permanent.
	ConfirmComplete
	// ConfirmCancel: CancelCommit reverted it (an explicit
	// cancel-commit, or a session's end).
	ConfirmCancel
	// ConfirmTimeout: the timer reverted it.
	ConfirmTimeout
)

func (k ConfirmEventKind) String() string {
	switch k {
	case ConfirmStart:
		return "start"
	case ConfirmExtend:
		return "extend"
	case ConfirmComplete:
		return "complete"
	case ConfirmCancel:
		return "cancel"
	case ConfirmTimeout:
		return "timeout"
	}
	return "?"
}

// ConfirmEvent is one step of a confirmed commit, raised for the
// frontends that publish it (netconf-confirmed-commit, rfc6470). The
// identity is the request's for a step a commit request takes (start,
// a follow-up's extend, the confirming commit's complete) and the
// pending commit's issuer for the rest (Confirm, SetTimeout,
// CancelCommit, the timer), which is the session the procedure
// belongs to. Timeout is the new timeout on start and extend.
type ConfirmEvent struct {
	Kind       ConfirmEventKind
	Generation uint64
	Principal  string
	Frontend   string
	LockOwner  string
	Timeout    time.Duration
}

// Options for Open.
type DatastoreOptions struct {
	Persistence Persistence
	Verifiers   map[string]Verifier
	Classifiers []Classifier
	// Retain bounds the in-memory history; persistence has its own.
	Retain int
	// OnCommit is called after each new generation is running, with
	// the lock released; the component publishes the bus event here.
	OnCommit func(*Generation)
	// OnConfirm is called at each step of a confirmed commit, with the
	// lock released; the component publishes the bus event here.
	OnConfirm func(ConfirmEvent)
}

// storedTree reads a persisted generation under this schema. A
// generation stored under an earlier module revision is read in its
// stored form (MergeStored).
func storedTree(s *Schema, r Record) (*Tree, error) {
	tree := NewTree(s)
	if len(r.Tree) == 0 {
		return tree, nil
	}
	v, err := DecodeJSON(r.Tree)
	if err != nil {
		return nil, fmt.Errorf("generation %d: %w", r.Number, err)
	}
	if err := tree.MergeStored(v); err != nil {
		return nil, fmt.Errorf("generation %d: %w", r.Number, err)
	}
	return tree, nil
}

// CheckStored says whether the running configuration the store holds
// loads under this schema: what `osvbng-cp -check-config` answers for
// `osvbng update`, run from the release about to be installed, before
// anything changes (#860). A configuration with a node this release
// does not have (one a later release added, set and committed) would
// leave its control plane unable to start; the error names the node.
//
// It also holds that configuration to this release's rules, the
// schema's and every verifier's (#1072): a control plane starts on a
// stored configuration a new rule refuses and serves nothing the rule
// covers, which an operator must hear before the packages change.
func CheckStored(s *Schema, verifiers map[string]Verifier, p Persistence) error {
	records, err := p.Load()
	if err != nil {
		return fmt.Errorf("load generations: %w", err)
	}
	if len(records) == 0 {
		return nil
	}
	return check(s, verifiers, records[len(records)-1])
}

// CheckDocument is CheckStored for a running configuration read from
// a control plane that is up, as RFC 7951 JSON of the whole tree:
// what `osvbng update plan` holds to the release it plans, with
// nothing stopped.
func CheckDocument(s *Schema, verifiers map[string]Verifier, doc []byte) error {
	return check(s, verifiers, Record{Tree: doc})
}

func check(s *Schema, verifiers map[string]Verifier, r Record) error {
	// A control plane nothing was ever committed to has no
	// configuration for a rule to refuse.
	if len(r.Tree) == 0 {
		return nil
	}
	tree, err := storedTree(s, r)
	if err != nil {
		return err
	}
	return validate(tree, verifiers)
}

// Open builds the datastore from persisted generations. With none,
// running is the empty tree at generation 0 and the first commit is
// generation 1 (the chart seeds it, design doc "Persistence"). An
// unconfirmed latest generation is reverted on open (CFG-40).
func Open(log *slog.Logger, s *Schema, opts DatastoreOptions) (*Datastore, error) {
	d := &Datastore{
		log:         log,
		s:           s,
		persist:     opts.Persistence,
		verifiers:   opts.Verifiers,
		classifiers: opts.Classifiers,
		retain:      opts.Retain,
		onCommit:    opts.OnCommit,
		onConfirm:   opts.OnConfirm,
		running:     NewTree(s),
		cands:       map[string]*Candidate{},
		now:         time.Now,
		after:       time.AfterFunc,
	}
	if d.persist == nil {
		d.persist = NewMemory(50)
	}
	if d.retain < 1 {
		d.retain = 50
	}
	if d.verifiers == nil {
		d.verifiers = map[string]Verifier{}
	}
	records, err := d.persist.Load()
	if err != nil {
		return nil, fmt.Errorf("load generations: %w", err)
	}
	for i, r := range records {
		tree, err := storedTree(s, r)
		if err != nil && i < len(records)-1 && !r.Unconfirmed {
			// A generation of the history a later release wrote, with a
			// node this schema lacks, is history this CP cannot go back
			// to; it stays on disk for the release that wrote it. Only
			// the running generation must load, and `osvbng update`
			// checks that one against the release it installs before it
			// installs it (#860).
			d.log.Warn("a configuration generation of the history does not load under this release's schema; it is left out of the history",
				"generation", r.Number, "err", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		g := &Generation{Number: r.Number, Principal: r.Principal, Frontend: r.Frontend,
			Message: r.Message, At: r.At, tree: tree, Unconfirmed: r.Unconfirmed}
		if len(d.history) > 0 {
			g.Changes = assess(d.history[len(d.history)-1].tree.Diff(tree), d.classifiers)
			g.Staged = stagedOf(g.Changes)
		}
		d.history = append(d.history, g)
		d.running = tree
		d.gen = r.Number
	}
	d.trimHistory()
	if n := len(d.history); n > 0 && d.history[n-1].Unconfirmed {
		last := d.history[n-1]
		revert := d.findGen(records[len(records)-1].RevertTo)
		if revert == nil {
			return nil, fmt.Errorf("generation %d awaits confirmation but its revert target is gone", last.Number)
		}
		d.log.Warn("unconfirmed commit found at open, reverting (RFC 6241 8.4.1)",
			"generation", last.Number, "revert_to", revert.Number)
		if _, err := d.commitTree(revert.tree.Clone(), CommitRequest{Principal: "system",
			Frontend: "datastore", Message: fmt.Sprintf("revert unconfirmed generation %d at restart", last.Number)},
			d.gen, true); err != nil {
			return nil, err
		}
	} else if n > 0 {
		// The stored generation becomes running as it was stored: it
		// passed this validation at its commit, and a CP that refused
		// to start on its own configuration could not be given a
		// better one. What it does not pass now (a rule a newer build
		// added, a store edited by hand) is said here, loudly, rather
		// than found by the component that reads the tree on the
		// assumption that it holds (ipam's pool lookups); every commit
		// validates the whole tree, so the next one is refused until
		// the fault is edited out (vbng #513).
		if err := d.ValidateTree(d.running); err != nil {
			d.log.Error("the stored running configuration does not validate, started on it as stored; the next commit must correct it",
				"generation", d.gen, "err", err)
		}
	}
	return d, nil
}

func (d *Datastore) findGen(n uint64) *Generation {
	for _, g := range d.history {
		if g.Number == n {
			return g
		}
	}
	return nil
}

func (d *Datastore) trimHistory() {
	if len(d.history) > d.retain {
		d.history = d.history[len(d.history)-d.retain:]
	}
}

// Schema returns the schema running conforms to.
func (d *Datastore) Schema() *Schema { return d.s }

// RunningGeneration is the running tree's generation without the
// copy: the per-frame views compare it with the one they rendered and
// take the tree only when it moved. A clone per frame was a fifth of
// the CP's CPU in vbng #279's storm, and most of its garbage.
func (d *Datastore) RunningGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen
}

// Running returns a copy of the running tree and its generation.
func (d *Datastore) Running() (*Tree, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running.Clone(), d.gen
}

// History lists generations, oldest first, without their trees.
func (d *Datastore) History() []Generation {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Generation, 0, len(d.history))
	for _, g := range d.history {
		c := *g
		c.tree = nil
		out = append(out, c)
	}
	return out
}

// Generation returns one generation by number, or ErrNoSuchGen.
func (d *Datastore) Generation(n uint64) (*Generation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	g := d.findGen(n)
	if g == nil {
		return nil, fmt.Errorf("%w: %d", ErrNoSuchGen, n)
	}
	return g, nil
}

// generationTree is a retained generation's tree itself, not a copy,
// for the state assembly's read of the applied generation (OS-19): a
// committed tree is never mutated, so a reader may walk it in place.
// nil when the generation is not retained.
func (d *Datastore) generationTree(n uint64) *Tree {
	d.mu.Lock()
	defer d.mu.Unlock()
	if g := d.findGen(n); g != nil {
		return g.tree
	}
	return nil
}

// stagedOf picks the dataplane-restart changes a commit accepts into
// running but does not realize (CFG-45).
func stagedOf(changes []Assessment) []Assessment {
	var staged []Assessment
	for _, a := range changes {
		if a.Impact == DataplaneRestart {
			staged = append(staged, a)
		}
	}
	return staged
}

// Enter opens a candidate under key as a copy of running (RFC 6241
// 8.3.1). One candidate per key; Discard the old one first.
func (d *Datastore) Enter(key string) (*Candidate, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.cands[key]; exists {
		return nil, fmt.Errorf("%w: %s", ErrCandidateExists, key)
	}
	c := &Candidate{Key: key, Base: d.gen, tree: d.running.Clone()}
	d.cands[key] = c
	return c, nil
}

// Candidate returns the open candidate under key.
func (d *Datastore) Candidate(key string) (*Candidate, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.cands[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCandidate, key)
	}
	return c, nil
}

// Discard drops the candidate under key (RFC 6241 8.3.4.2).
func (d *Datastore) Discard(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.cands, key)
}

// Lock takes the global lock on running for owner (RFC 6241 7.5): it
// is refused while another owner holds it and while a confirmed commit
// another owner issued is pending (7.5's third condition; the issuing
// owner may lock). Held, it refuses every commit whose request does
// not carry the owner (commitTree), from any frontend, until Unlock.
// No timeout exists (rule 8a): a frontend releases the lock when its
// session ends, and kill-session is the tool for a dead client's.
func (d *Datastore) Lock(owner string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lock != "" {
		return &ErrLocked{Holder: d.lock}
	}
	if d.pending != nil && d.pending.owner != owner {
		return ErrPendingConfirm
	}
	d.lock = owner
	d.lockedAt = d.now()
	return nil
}

// Unlock releases the running lock; by anyone but the holder, or when
// no lock is held, it is refused (RFC 6241 7.6).
func (d *Datastore) Unlock(owner string) error {
	d.mu.Lock()
	if d.lock == "" || d.lock != owner {
		holder := d.lock
		d.mu.Unlock()
		return &ErrLocked{Holder: holder}
	}
	d.lock = ""
	unlocked := append([]func(){}, d.unlocked...)
	d.mu.Unlock()
	for _, fn := range unlocked {
		fn()
	}
	return nil
}

// OnUnlock registers fn to run each time the running lock is released,
// after the release and outside the datastore's own mutex, so fn may
// commit. It is for the CP's own writers whose commit the lock
// refused (RFC 6241 7.5) and who have no later event to try again on:
// the access component's promotion on a member loss and its balanced
// fill. Register before the frontends serve.
func (d *Datastore) OnUnlock(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unlocked = append(d.unlocked, fn)
}

// LockHolder reports the running lock's holder and when it was taken;
// an empty holder is a free lock.
func (d *Datastore) LockHolder() (owner string, since time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lock, d.lockedAt
}

// Diff assesses the candidate against running at its base.
func (d *Datastore) Diff(key string) ([]Assessment, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.cands[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCandidate, key)
	}
	base := d.findGen(c.Base)
	var baseTree *Tree
	if base != nil {
		baseTree = base.tree
	} else if c.Base == d.gen {
		baseTree = d.running
	} else {
		return nil, fmt.Errorf("%w: base generation %d is gone", ErrConflict, c.Base)
	}
	return assess(baseTree.Diff(c.tree), d.classifiers), nil
}

// Validate runs the schema rules and every component verifier over
// the candidate, joining all errors.
func (d *Datastore) Validate(key string) error {
	d.mu.Lock()
	c, ok := d.cands[key]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoCandidate, key)
	}
	return d.ValidateTree(c.tree)
}

// ValidateTree is the validation every commit runs, over any tree: the
// schema rules (Tree.Validate) and every component verifier, the
// errors joined under ErrInvalid. Exported for a frontend that
// validates a document before it is anyone's candidate (NETCONF's
// validate of inline config, rfc6241 8.6.4.1).
func (d *Datastore) ValidateTree(t *Tree) error {
	return validate(t, d.verifiers)
}

func validate(t *Tree, verifiers map[string]Verifier) error {
	var errs []error
	if err := t.Validate(); err != nil {
		errs = append(errs, err)
	}
	for name, v := range verifiers {
		if err := v(t); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalid, errors.Join(errs...))
	}
	return nil
}

// Commit makes a candidate running as a new generation, or changes
// nothing: the one under req.Candidate, or the principal's own when
// that is empty. The candidate is consumed on success and kept on
// failure so the principal can fix and retry.
func (d *Datastore) Commit(req CommitRequest) (*Generation, error) {
	key := req.Candidate
	if key == "" {
		key = req.Principal
	}
	d.mu.Lock()
	c, ok := d.cands[key]
	if !ok {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrNoCandidate, key)
	}
	if c.Base != d.gen {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: candidate base %d, running %d", ErrConflict, c.Base, d.gen)
	}
	d.mu.Unlock()
	g, err := d.commitTree(c.tree, req, c.Base, false)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	delete(d.cands, key)
	d.mu.Unlock()
	return g, nil
}

// Rollback commits an earlier generation's tree as a new generation.
// It goes through the same gate as any commit, impact included: a
// rollback can drop entities too.
func (d *Datastore) Rollback(to uint64, req CommitRequest) (*Generation, error) {
	d.mu.Lock()
	g := d.findGen(to)
	base := d.gen
	d.mu.Unlock()
	if g == nil {
		return nil, fmt.Errorf("%w: %d", ErrNoSuchGen, to)
	}
	if req.Message == "" {
		req.Message = fmt.Sprintf("rollback to generation %d", to)
	}
	return d.commitTree(g.tree.Clone(), req, base, false)
}

// Transaction is a one-shot edit and commit for frontends whose unit
// of work is a single request (a gNMI SetRequest, CFG-17): the edit
// runs on a private candidate and either becomes a generation or
// leaves running untouched.
func (d *Datastore) Transaction(req CommitRequest, edit func(*Tree) error) (*Generation, error) {
	d.mu.Lock()
	base := d.gen
	tree := d.running.Clone()
	d.mu.Unlock()
	if err := edit(tree); err != nil {
		return nil, err
	}
	return d.commitTree(tree, req, base, false)
}

// commitTree is the one path running changes through. base is the
// generation the tree was derived from; system reverts pass force to
// skip the acknowledgement gate and the lock, since reverting to a
// known-good tree is what the operator already asked for and is no
// session's change.
func (d *Datastore) commitTree(tree *Tree, req CommitRequest, base uint64, force bool) (*Generation, error) {
	if err := d.ValidateTree(tree); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if base != d.gen {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: base %d, running %d", ErrConflict, base, d.gen)
	}
	// The running lock (RFC 6241 7.5): held, only its owner's requests
	// change running, whatever frontend the others come through.
	if !force && d.lock != "" && req.LockOwner != d.lock {
		d.mu.Unlock()
		return nil, &ErrLocked{Holder: d.lock}
	}
	changes := assess(d.running.Diff(tree), d.classifiers)
	if !force {
		acked := map[Impact]bool{}
		for _, a := range req.Acknowledge {
			acked[a] = true
		}
		var un []Assessment
		for _, a := range changes {
			if a.Impact != Hitless && !acked[a.Impact] {
				un = append(un, a)
			}
		}
		if len(un) > 0 {
			d.mu.Unlock()
			return nil, &ErrImpact{Unacknowledged: un}
		}
	}
	staged := stagedOf(changes)
	if req.Token != "" {
		// Confirming or following up a pending confirmed commit.
		if d.pending == nil {
			d.mu.Unlock()
			return nil, ErrNoPending
		}
		if d.pending.token != req.Token {
			d.mu.Unlock()
			return nil, ErrBadToken
		}
	}
	// A commit that changes nothing is no generation: the candidate is
	// the running configuration, and the commit answers with the
	// generation that is running. It used to make one, a record of the
	// whole tree and a round of every reconciler for no difference,
	// and the history filled with entries that said nothing (found
	// from the CLI, tests/70). A confirmed commit and the commit that
	// confirms one are steps of rfc6241 8.4.1 whatever they change,
	// and a system revert is not a session's commit.
	if len(changes) == 0 && !force && !req.Confirmed && req.Token == "" && d.pending == nil {
		if cur := d.findGen(d.gen); cur != nil {
			d.mu.Unlock()
			return cur, nil
		}
	}
	g := &Generation{
		Number:      d.gen + 1,
		Principal:   req.Principal,
		Frontend:    req.Frontend,
		Message:     req.Message,
		LockOwner:   req.LockOwner,
		At:          d.now(),
		tree:        tree.Clone(),
		Changes:     changes,
		Staged:      staged,
		Unconfirmed: req.Confirmed,
	}
	rec := Record{Number: g.Number, Principal: g.Principal, Frontend: g.Frontend,
		Message: g.Message, At: g.At, Unconfirmed: req.Confirmed}
	if js, err := tree.JSONBytes(Path{}, true, false); err == nil {
		rec.Tree = js
	} else { // covskip: the root always exists and a tree's own values always marshal
		d.mu.Unlock()
		return nil, fmt.Errorf("serialize generation: %w", err)
	}
	// Confirmed-commit bookkeeping (RFC 6241 8.4.1): a follow-up
	// confirmed commit keeps the original revert target and resets the
	// timer; a confirming commit (token, not confirmed) clears it.
	revertTo := d.gen
	if d.pending != nil {
		revertTo = d.pending.revertTo
		d.pending.timer.Stop()
	}
	if req.Confirmed {
		rec.RevertTo = revertTo
	}
	if err := d.persist.Save(rec); err != nil {
		d.mu.Unlock()
		return nil, fmt.Errorf("persist generation: %w", err)
	}
	// The confirmed-commit step this commit is, for the frontends that
	// publish it (rfc6470): start, a follow-up's extend, the
	// confirming commit's complete, or none.
	var confirmEvents []ConfirmEvent
	if d.pending != nil && !req.Confirmed {
		_ = d.persist.Confirm(d.pending.number)
		if pg := d.findGen(d.pending.number); pg != nil {
			pg.Unconfirmed = false
		}
		confirmEvents = append(confirmEvents, ConfirmEvent{Kind: ConfirmComplete, Generation: d.pending.number,
			Principal: req.Principal, Frontend: req.Frontend, LockOwner: req.LockOwner})
		d.pending = nil
	}
	d.running = g.tree
	d.gen = g.Number
	d.history = append(d.history, g)
	d.trimHistory()
	if req.Confirmed {
		timeout := req.Timeout
		if timeout <= 0 {
			timeout = DefaultConfirmTimeout
		}
		token := req.ConfirmToken
		if token == "" {
			token = newToken()
		}
		kind := ConfirmStart
		if d.pending != nil {
			kind = ConfirmExtend
		}
		p := &pendingConfirm{number: g.Number, revertTo: revertTo, token: token, owner: req.LockOwner,
			principal: req.Principal, frontend: req.Frontend, timeout: timeout}
		p.timer = d.after(timeout, func() { d.expire(p) })
		d.pending = p
		confirmEvents = append(confirmEvents, ConfirmEvent{Kind: kind, Generation: g.Number,
			Principal: req.Principal, Frontend: req.Frontend, LockOwner: req.LockOwner, Timeout: timeout})
	}
	d.mu.Unlock()
	d.log.Info("configuration committed", "generation", g.Number, "principal", g.Principal,
		"frontend", g.Frontend, "changes", len(g.Changes), "staged", len(g.Staged), "confirmed", req.Confirmed)
	if d.onCommit != nil {
		d.onCommit(g)
	}
	for _, ev := range confirmEvents {
		d.confirmEvent(ev)
	}
	return g, nil
}

// confirmEvent hands one confirmed-commit step to the hook, outside
// the lock.
func (d *Datastore) confirmEvent(ev ConfirmEvent) {
	d.log.Info("confirmed commit step", "event", ev.Kind.String(), "generation", ev.Generation, "principal", ev.Principal, "frontend", ev.Frontend)
	if d.onConfirm != nil {
		d.onConfirm(ev)
	}
}

// eventOf is the pending commit's identity for the steps no request
// carries one for.
func (p *pendingConfirm) eventOf(kind ConfirmEventKind) ConfirmEvent {
	return ConfirmEvent{Kind: kind, Generation: p.number, Principal: p.principal, Frontend: p.frontend,
		LockOwner: p.owner, Timeout: p.timeout}
}

// Pending reports the token of the pending confirmed commit, if any.
func (d *Datastore) Pending() (token string, generation uint64, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		return "", 0, false
	}
	return d.pending.token, d.pending.number, true
}

// Confirm makes a pending confirmed commit permanent (RFC 6241
// 8.4.1: the confirming commit is a commit without confirmed; here it
// is a verb, since a gNMI session has no candidate to commit).
func (d *Datastore) Confirm(token string) error {
	d.mu.Lock()
	if d.pending == nil {
		d.mu.Unlock()
		return ErrNoPending
	}
	if d.pending.token != token {
		d.mu.Unlock()
		return ErrBadToken
	}
	d.pending.timer.Stop()
	_ = d.persist.Confirm(d.pending.number)
	if g := d.findGen(d.pending.number); g != nil {
		g.Unconfirmed = false
	}
	d.log.Info("confirmed commit made permanent", "generation", d.pending.number)
	ev := d.pending.eventOf(ConfirmComplete)
	d.pending = nil
	d.mu.Unlock()
	d.confirmEvent(ev)
	return nil
}

// SetTimeout restarts the pending confirmed commit's timer with a new
// duration (the gNMI commit-confirmed extension's set-rollback-
// duration, specs/gnmi/gnmi-commit-confirmed.md 3.2.4).
func (d *Datastore) SetTimeout(token string, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("rollback duration must be greater than zero")
	}
	d.mu.Lock()
	if d.pending == nil {
		d.mu.Unlock()
		return ErrNoPending
	}
	if d.pending.token != token {
		d.mu.Unlock()
		return ErrBadToken
	}
	p := d.pending
	p.timer.Stop()
	p.timer = d.after(timeout, func() { d.expire(p) })
	p.timeout = timeout
	ev := p.eventOf(ConfirmExtend)
	d.mu.Unlock()
	d.confirmEvent(ev)
	return nil
}

// CancelCommit reverts a pending confirmed commit now (RFC 6241
// 8.4.4.1), as a forward commit of the revert target.
func (d *Datastore) CancelCommit(token string) (*Generation, error) {
	d.mu.Lock()
	if d.pending == nil {
		d.mu.Unlock()
		return nil, ErrNoPending
	}
	if d.pending.token != token {
		d.mu.Unlock()
		return nil, ErrBadToken
	}
	p := d.pending
	p.timer.Stop()
	d.mu.Unlock()
	g, err := d.revert(p, "cancel-commit")
	if err == nil {
		d.confirmEvent(p.eventOf(ConfirmCancel))
	}
	return g, err
}

func (d *Datastore) expire(p *pendingConfirm) {
	d.mu.Lock()
	if d.pending != p {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	d.log.Warn("confirmed commit timed out, reverting", "generation", p.number, "revert_to", p.revertTo)
	if _, err := d.revert(p, "confirm timeout"); err != nil {
		d.log.Error("revert after confirm timeout failed", "err", err)
		return
	}
	d.confirmEvent(p.eventOf(ConfirmTimeout))
}

func (d *Datastore) revert(p *pendingConfirm, why string) (*Generation, error) {
	d.mu.Lock()
	target := d.findGen(p.revertTo)
	base := d.gen
	if d.pending == p {
		d.pending = nil
	}
	d.mu.Unlock()
	if target == nil {
		return nil, fmt.Errorf("%w: revert target %d", ErrNoSuchGen, p.revertTo)
	}
	return d.commitTree(target.tree.Clone(), CommitRequest{Principal: "system", Frontend: "datastore",
		Message: fmt.Sprintf("%s: revert generation %d to %d", why, p.number, p.revertTo)}, base, true)
}
