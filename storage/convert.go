package storage

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// Converting state from one backend to another (#948): the source backend
// reads a snapshot of its own as a stream of Records (Dumper), and the target
// backend publishes that stream at an absent location (Importer). A Record is
// the domain value exactly as the source stored it, so neither backend needs
// to know the other's tables, and any pair of backends that implement both
// can convert in either direction.
//
// Nothing a backend assigns is assigned again on the way: revisions,
// CreatedAt and UpdatedAt, Event sequences with their gaps, tombstones,
// audit records with their times and hashes, timer versions and every KV
// namespace carry across as they are. That is why the stream doesn't go
// through Tx, whose writes assign all of those afresh.

// Record is one stored record in a backend-neutral form. Exactly one field
// is set.
type Record struct {
	// Counters is what the state has allocated beyond its records. A dump
	// holds exactly one, first.
	Counters *Counters `json:",omitempty"`
	// Scope, Work, Execution, Event (live or a tombstone, Retired), Wait and
	// Timer are the records Tx reads, as stored.
	Scope     *domain.Scope         `json:",omitempty"`
	Work      *domain.Work          `json:",omitempty"`
	Execution *domain.Execution     `json:",omitempty"`
	Event     *domain.AcceptedEvent `json:",omitempty"`
	Wait      *domain.Wait          `json:",omitempty"`
	Timer     *domain.Timer         `json:",omitempty"`
	// TimerVersion is the last revision a Timer ID was given, kept after
	// the Timer is deleted or fired, so the ID recreated gets a higher one.
	TimerVersion *TimerVersion `json:",omitempty"`
	// KV is one entry of one namespace.
	KV *KVRecord `json:",omitempty"`
	// Audit is one audit record, sealed as it was appended.
	Audit *domain.AuditRecord `json:",omitempty"`
}

// Counters is what a state has allocated beyond the records it holds.
type Counters struct {
	// Sequence is the highest Event sequence ever allocated, whether its
	// Event is live, retired, or never committed, so no Event accepted
	// after the import reuses one. It is at least every Event's sequence.
	Sequence uint64
	// InstanceEpoch is the epoch of the last instance tenure, zero for
	// state no instance has held, so the first holder after the import
	// acquires above it.
	InstanceEpoch uint64 `json:",omitempty"`
	// InstanceOwner is who held that tenure, "" when InstanceEpoch is zero.
	// The import keeps it with the tenure ended.
	InstanceOwner string `json:",omitempty"`
}

// TimerVersion is the last revision a Timer ID was given.
type TimerVersion struct {
	ID       domain.ID
	Revision domain.Revision
}

// KVRecord is one KV entry.
type KVRecord struct {
	Namespace, Key string
	Value          []byte
}

// RecordKind names what a Record holds. The kinds are declared in dump
// order, which is dependency order: a record comes after every record of
// another kind it can name (a Work its Scope, a Wait its Work and Execution,
// a Timer its version), so an importer can write each one as it comes.
type RecordKind int

const (
	RecordNone RecordKind = iota
	RecordCounters
	RecordScope
	RecordWork
	RecordExecution
	RecordEvent
	RecordWait
	RecordTimerVersion
	RecordTimer
	RecordKV
	RecordAudit
)

var recordKinds = [...]string{"none", "counters", "scope", "work", "execution", "event", "wait", "timer version", "timer", "kv", "audit"}

func (k RecordKind) String() string {
	if k < 0 || int(k) >= len(recordKinds) {
		return fmt.Sprintf("kind %d", int(k))
	}
	return recordKinds[k]
}

// Kind is what r holds: RecordNone unless exactly one field is set.
func (r Record) Kind() RecordKind {
	kind, set := RecordNone, 0
	for k, ok := range [...]bool{
		RecordCounters: r.Counters != nil, RecordScope: r.Scope != nil, RecordWork: r.Work != nil,
		RecordExecution: r.Execution != nil, RecordEvent: r.Event != nil, RecordWait: r.Wait != nil,
		RecordTimer: r.Timer != nil, RecordTimerVersion: r.TimerVersion != nil, RecordKV: r.KV != nil,
		RecordAudit: r.Audit != nil,
	} {
		if ok {
			kind, set = RecordKind(k), set+1
		}
	}
	if set != 1 {
		return RecordNone
	}
	return kind
}

// String names r for an operator: its kind and its key.
func (r Record) String() string {
	switch r.Kind() {
	case RecordCounters:
		return "counters"
	case RecordScope:
		return fmt.Sprintf("scope %q", r.Scope.ID)
	case RecordWork:
		return fmt.Sprintf("work %q", r.Work.ID)
	case RecordExecution:
		return fmt.Sprintf("execution %q", r.Execution.ID)
	case RecordEvent:
		return fmt.Sprintf("event %q (sequence %d)", r.Event.Event.ID, r.Event.Sequence)
	case RecordWait:
		return fmt.Sprintf("wait %q", r.Wait.ID)
	case RecordTimer:
		return fmt.Sprintf("timer %q", r.Timer.ID)
	case RecordTimerVersion:
		return fmt.Sprintf("timer version %q", r.TimerVersion.ID)
	case RecordKV:
		return fmt.Sprintf("kv %q key %q", r.KV.Namespace, r.KV.Key)
	case RecordAudit:
		return fmt.Sprintf("audit record %d", r.Audit.Sequence)
	}
	return "a record holding no one kind"
}

// texts is the identifier text r carries, as the rule in text.go names it.
func (r Record) texts() []string {
	switch r.Kind() {
	case RecordScope:
		return scopeTexts(*r.Scope)
	case RecordWork:
		return workTexts(*r.Work)
	case RecordExecution:
		return executionTexts(*r.Execution)
	case RecordEvent:
		return append(append(eventTexts(r.Event.Event), strs(r.Event.RoutedWorkID, r.Event.ScopeID)...), r.Event.Disposition)
	case RecordWait:
		return waitTexts(*r.Wait)
	case RecordTimer:
		return timerTexts(*r.Timer)
	case RecordTimerVersion:
		return strs(r.TimerVersion.ID)
	case RecordKV:
		return []string{r.KV.Namespace}
	}
	return nil
}

// HoldsValidText reports whether every identifier r carries is valid text
// (ValidText). A backend that can't store other text, as PostgreSQL can't,
// refuses a record that doesn't before its import writes anything. A
// backend may have accepted such text before the rule existed.
func (r Record) HoldsValidText() bool { return validTexts(r.texts()) }

// parentOf is the parent a Scope or Work record names, "" for none.
func (r Record) parentOf() domain.ID {
	switch r.Kind() {
	case RecordScope:
		return r.Scope.ParentID
	case RecordWork:
		return r.Work.ParentID
	}
	return ""
}

// idOf is the ID a Scope or Work record is keyed by.
func (r Record) idOf() domain.ID {
	switch r.Kind() {
	case RecordScope:
		return r.Scope.ID
	case RecordWork:
		return r.Work.ID
	}
	return ""
}

// recordOrder is where b falls after a, both of one kind, in dump order.
// Scopes and Works are ordered by depth, then ID, in DumpChecker.Check.
func recordOrder(a, b Record) int {
	switch a.Kind() {
	case RecordExecution:
		return cmp.Compare(a.Execution.ID, b.Execution.ID)
	case RecordEvent:
		return cmp.Compare(a.Event.Sequence, b.Event.Sequence)
	case RecordWait:
		return cmp.Compare(a.Wait.ID, b.Wait.ID)
	case RecordTimer:
		return cmp.Compare(a.Timer.ID, b.Timer.ID)
	case RecordTimerVersion:
		return cmp.Compare(a.TimerVersion.ID, b.TimerVersion.ID)
	case RecordKV:
		return cmp.Or(cmp.Compare(a.KV.Namespace, b.KV.Namespace), cmp.Compare(a.KV.Key, b.KV.Key))
	case RecordAudit:
		return cmp.Compare(a.Audit.Sequence, b.Audit.Sequence)
	}
	return 0
}

// Dump is a stream of records in dump order, which is dependency order: one
// Counters; then Scopes, Works, Executions, Events (live and tombstones),
// Waits, timer versions, Timers, KV entries and audit records. A record
// never names one that comes after it, so an importer can write each record
// as it comes under the foreign keys a schema holds.
//
// Within a kind each record comes once. Scopes, and then Works, come parent
// first: by depth (a record with no parent is at depth 0, and one with a
// parent one deeper than it), then in byte order of ID. Other records keyed
// by an ID come in byte order of it, Events and audit records in sequence
// order, and KV entries by namespace and then key. A Dump calls emit with
// each record in turn and stops at emit's first error, returning it. It may
// be called more than once, and yields the same records each time.
type Dump func(emit func(Record) error) error

// DumpChecker checks a stream is in dump order as it goes: each record holds
// one kind, Counters comes first and once, no record repeats or comes before
// one it should follow, and every Scope or Work parent came before its
// children. It keeps the IDs of the Scopes and Works it has passed.
type DumpChecker struct {
	last      Record
	lastDepth int
	seen      int
	counter   uint64
	depths    map[RecordKind]map[domain.ID]int
}

// depth is the depth of r, a Scope or Work, from its parent's, which must
// have come before it.
func (c *DumpChecker) depth(r Record) (int, error) {
	parent := r.parentOf()
	if parent == "" {
		return 0, nil
	}
	d, ok := c.depths[r.Kind()][parent]
	if !ok {
		return 0, fmt.Errorf("%w: dump holds %s before its parent %q", ErrInvalid, r, parent)
	}
	return d + 1, nil
}

// Check checks r follows the records before it. An error is ErrInvalid and
// names r.
func (c *DumpChecker) Check(r Record) error {
	kind := r.Kind()
	switch {
	case kind == RecordNone:
		return fmt.Errorf("%w: dump record %d holds no one kind", ErrInvalid, c.seen+1)
	case c.seen == 0 && kind != RecordCounters:
		return fmt.Errorf("%w: dump begins with %s, not its counters", ErrInvalid, r)
	case c.seen > 0 && kind == RecordCounters:
		return fmt.Errorf("%w: dump holds its counters twice", ErrInvalid)
	case c.seen > 0 && kind < c.last.Kind():
		return fmt.Errorf("%w: dump holds %s after %s", ErrInvalid, r, c.last)
	case kind == RecordCounters:
		c.counter = r.Counters.Sequence
	case kind == RecordEvent && r.Event.Sequence > c.counter:
		return fmt.Errorf("%w: dump holds %s above its last sequence %d", ErrInvalid, r, c.counter)
	}
	depth := 0
	if kind == RecordScope || kind == RecordWork {
		d, err := c.depth(r)
		if err != nil {
			return err
		}
		depth = d
		if _, again := c.depths[kind][r.idOf()]; again {
			return fmt.Errorf("%w: dump holds %s twice", ErrInvalid, r)
		}
		if kind == c.last.Kind() && cmp.Or(cmp.Compare(c.lastDepth, depth), cmp.Compare(c.last.idOf(), r.idOf())) >= 0 {
			return fmt.Errorf("%w: dump holds %s after %s", ErrInvalid, r, c.last)
		}
		if c.depths == nil {
			c.depths = map[RecordKind]map[domain.ID]int{}
		}
		if c.depths[kind] == nil {
			c.depths[kind] = map[domain.ID]int{}
		}
		c.depths[kind][r.idOf()] = depth
	} else if c.seen > 0 && kind == c.last.Kind() && recordOrder(c.last, r) >= 0 {
		return fmt.Errorf("%w: dump holds %s after %s", ErrInvalid, r, c.last)
	}
	c.last, c.lastDepth, c.seen = r, depth, c.seen+1
	return nil
}

// Done checks the stream held its counters.
func (c *DumpChecker) Done() error {
	if c.seen == 0 {
		return fmt.Errorf("%w: dump holds no counters", ErrInvalid)
	}
	return nil
}

// Records is how many records the checker has passed.
func (c *DumpChecker) Records() int { return c.seen }

// Dumper is a Backend that can read its snapshot as a Dump, so another
// backend's Importer can publish it. It is separate from Backend so that
// adding it breaks no backend built outside this repository.
type Dumper interface {
	// Dump calls emit with each record of the state Restore would publish
	// from snapshot, raised to this binary's versions, in dump order and
	// exactly as stored: Execution leases and the instance epoch as they
	// were, not yet fenced. It publishes nothing and leaves the snapshot as
	// it was, as ReadSnapshot does, and returns emit's first error.
	Dump(ctx context.Context, snapshot string, now time.Time, emit func(Record) error) error
}

// Importer is a Backend that can publish a Dump, from itself or another
// backend, at a location. It is separate from Backend so that adding it
// breaks no backend built outside this repository.
type Importer interface {
	// Import publishes dump at a previously absent destination, as Restore
	// publishes a snapshot, never over existing state (fs.ErrExist). It
	// reads the whole dump before it writes anything, and refuses with
	// ErrInvalid, naming the record, a stream out of dump order and any
	// record it can't store as it stands, such as identifier text it can't
	// hold. It publishes all or nothing: a refusal, dump's error or a
	// cancelled ctx leaves the destination absent.
	//
	// The published state reads as the dump does: every Tx read answers as
	// it would over the source's own restore of the same snapshot, with the
	// revisions, timestamps, sequences, audit hashes and KV the dump holds.
	// An Event accepted afterwards gets a sequence above the dump's
	// Counters, a Timer created again under an ID a TimerVersion names gets
	// a higher revision, and the first instance to acquire the state gets
	// an epoch above the dump's. As Restore does, every Execution lease is
	// fenced (see Database.Fence) and no instance tenure is live, so no
	// holder of either lease from before the snapshot can commit.
	Import(ctx context.Context, destination string, now time.Time, dump Dump) error
}

// Converter finds the source's Dumper and the target's Importer, or says
// which is missing, for a host converting state between backends it knows
// only by name.
func Converter(source, target string) (Dumper, Importer, error) {
	s, err := LookupBackend(source)
	if err != nil {
		return nil, nil, err
	}
	t, err := LookupBackend(target)
	if err != nil {
		return nil, nil, err
	}
	d, ok := s.(Dumper)
	if !ok {
		return nil, nil, fmt.Errorf("%w: the %s backend can't dump its state for another backend", ErrInvalid, source)
	}
	i, ok := t.(Importer)
	if !ok {
		return nil, nil, fmt.Errorf("%w: the %s backend can't import another backend's state", ErrInvalid, target)
	}
	return d, i, nil
}
