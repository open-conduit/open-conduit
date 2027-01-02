package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// ErrReadOnly refuses a core-record write through Store: over the protocol
// an extension writes only its own KV namespaces (and reaches Events,
// timers and Work control through event.accept, timer.arm and work.cancel).
var ErrReadOnly = errors.New("sdk: core records are read-only over the protocol")

// Store is storage.Store over the host (07-03), so extension code written
// against the in-process contract (a projector, a toolbelt handler) runs in
// a subprocess unchanged:
//
//   - KV Get, List, Put and Delete reach the extension's own namespaces.
//     Reads carry version tokens; the writes of one Transact commit as a
//     single kv.commit batch whose preconditions are the versions (or
//     absence) of every key the callback read, so a concurrent change to a
//     key it read applies nothing and is storage.ErrTransient: running the
//     whole transaction again rereads the keys, which storage.Retry does
//     (wrap the Store in it; the in-process bridge does). Conflict
//     detection covers keys read, not prefix ranges: a key added under a
//     listed prefix by another writer is not detected (weaker than the
//     host's serializable transactions; documented in the SDK guide).
//   - Work, ListWorks, ListExecutions, Event, Events, Scope, ListScopes,
//     ListTimers and their derived lookups are the scoped state reads: only
//     scopes configured for the extension are visible, and they are not
//     part of the KV preconditions.
//   - Guard.Lease fences the transaction as storage.Store says: the host
//     checks it before the callback runs and again in the commit's own
//     transaction, and one no longer held is storage.ErrLeaseLost. A host
//     that can't check it is extension.ErrUnsupported, and Guard.Instance,
//     which no extension holds, is storage.ErrInvalid: a guard is never
//     silently dropped. Guard.Now is not sent; the host uses its own clock.
//   - An event read costs the Events it returns, as storage.Tx promises. One
//     the host has no indexed call for is refused with storage.ErrUnsupported
//     rather than answered from the whole log: the unrouted reads, and
//     QueryEvents by Key or for the Newest up to a Limit, without a WorkID.
//   - Every core write (AcceptEvent, PutWork, Claim, PutTimer, PutWait …)
//     returns ErrReadOnly.
type Store struct{ h *Host }

// NewStore returns the Store of a connection's Host.
func NewStore(h *Host) *Store { return &Store{h: h} }

type kvKey struct{ ns, key string }

type kvRead struct {
	found   bool
	version string
}

type storeTx struct {
	ctx    context.Context
	h      *Host
	reads  map[kvKey]kvRead
	writes map[kvKey][]byte // nil value: delete
	order  []kvKey
	emits  []protocol.Emission
	opened []protocol.Opened
}

// ErrNotBuffered refuses EmitInTx on a transaction Store.Transact did not
// open.
var ErrNotBuffered = errors.New("sdk: not a transaction of sdk.Store")

// EmitInTx returns an Event of one of the extension's own families from tx,
// a transaction of Store.Transact, for the host to accept in the same
// transaction as tx's writes when it commits (a kv.commit Emission): a
// root Event of scope when parent is empty, else one derived from parent.
//
// It answers as an in-process acceptance does, as far as the wire allows.
// An Event already accepted (the same source and delivery ID, read through
// state.event, or emitted earlier in tx) is answered as it stands with
// added false and is not emitted again. A new one is answered with added
// true, its ID the host's (EmittedEventID) and Sequence 0: its sequence is
// assigned only at commit, so a record must not be keyed by it. The host's
// answer at commit stays authoritative for a race. The host's refusal of
// the Event refuses the commit, except a causal bound: the rest of the
// batch commits and Transact returns an error wrapping
// inproc.ErrCausalLimit.
func EmitInTx(tx storage.Tx, scope, parent domain.ID, e domain.Event) (domain.AcceptedEvent, bool, error) {
	t, ok := tx.(*storeTx)
	if !ok {
		return domain.AcceptedEvent{}, false, ErrNotBuffered
	}
	if e.Source == "" || e.DeliveryID == "" {
		return domain.AcceptedEvent{}, false, storage.ErrInvalid
	}
	id := protocol.EmittedEventID(e.Source, e.DeliveryID)
	for _, em := range t.emits {
		if protocol.EmittedEventID(em.Event.Source, em.Event.DeliveryID) == id {
			e.ID = domain.ID(id)
			return domain.AcceptedEvent{Event: e}, false, nil
		}
	}
	var existing protocol.AcceptedEvent
	switch err := t.h.Call(t.ctx, "state.event", protocol.StateParams{ID: id}, &existing); {
	case err == nil:
		return existing.Domain(), false, nil
	case !errors.Is(err, storage.ErrNotFound):
		return domain.AcceptedEvent{}, false, err
	}
	t.emits = append(t.emits, protocol.Emission{ScopeID: string(scope), Parent: string(parent), Event: protocol.FromEvent(e)})
	e.ID = domain.ID(id)
	return domain.AcceptedEvent{Event: e}, true, nil
}

// OpenedInTx declares an item one of the extension's operations made for a Work
// (extension.Opened) from tx, a transaction of Store.Transact, for the host to
// record in the same transaction as tx's writes (a kv.commit's Opened). See
// inproc.Host.OpenedInTx.
func OpenedInTx(tx storage.Tx, o extension.Opened) error {
	t, ok := tx.(*storeTx)
	if !ok {
		return ErrNotBuffered
	}
	if err := o.Validate(); err != nil {
		return err
	}
	t.opened = append(t.opened, protocol.FromOpened(o))
	return nil
}

// EventScopeInTx is the scope an accepted Event was accepted into, read
// through state.event (only the extension's configured scopes are visible).
func EventScopeInTx(tx storage.Tx, a domain.AcceptedEvent) (domain.ID, error) {
	t, ok := tx.(*storeTx)
	if !ok {
		return "", ErrNotBuffered
	}
	var out protocol.AcceptedEvent
	if err := t.h.Call(t.ctx, "state.event", protocol.StateParams{ID: string(a.Event.ID)}, &out); err != nil {
		return "", err
	}
	return domain.ID(out.ScopeID), nil
}

// Transact runs fn once over a buffered transaction and commits its KV
// writes atomically with preconditions on what it read, under the guard's
// lease when it has one. It never retries.
func (s *Store) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) (err error) {
	if g.Instance != nil || !storage.ValidGuard(g) {
		return storage.ErrInvalid
	}
	var lease *protocol.LeaseRef
	if g.Lease != nil {
		ref := protocol.FromLeaseRef(*g.Lease)
		lease = &ref
		if err := s.h.leased(ctx, ref); err != nil {
			return err
		}
	}
	tx := &storeTx{ctx: ctx, h: s.h, reads: map[kvKey]kvRead{}, writes: map[kvKey][]byte{}}
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(tx.writes) == 0 && len(tx.emits) == 0 && len(tx.opened) == 0 {
		return nil
	}
	b := protocol.KVCommitParams{Lease: lease, Emissions: tx.emits, Opened: tx.opened}
	for k, r := range tx.reads {
		b.Checks = append(b.Checks, protocol.KVCheck{Namespace: k.ns, Key: k.key, Version: r.version, Absent: !r.found})
	}
	sort.Slice(b.Checks, func(i, j int) bool {
		return b.Checks[i].Namespace+"\x00"+b.Checks[i].Key < b.Checks[j].Namespace+"\x00"+b.Checks[j].Key
	})
	for _, k := range tx.order {
		v, ok := tx.writes[k]
		if !ok {
			continue
		}
		if v == nil {
			b.Deletes = append(b.Deletes, protocol.KVDelete{Namespace: k.ns, Key: k.key})
		} else {
			b.Puts = append(b.Puts, protocol.KVPut{Namespace: k.ns, Key: k.key, Value: v})
		}
	}
	r, err := s.h.commitBatch(ctx, b)
	if errors.Is(err, storage.ErrConflict) && tx.moved(b.Checks) {
		return fmt.Errorf("%w: a key the transaction read changed before it committed", storage.ErrTransient)
	}
	if err != nil {
		return err
	}
	if refused := refusedEmissions(r); refused > 0 {
		return fmt.Errorf("%w: the batch committed, and the host refused %d of its Events", inproc.ErrCausalLimit, refused)
	}
	return nil
}

// refusedEmissions counts the Emissions the host refused over a causal
// bound while the rest of the batch committed.
func refusedEmissions(r protocol.KVCommitResult) int {
	n := 0
	for _, em := range r.Emissions {
		if em.Refused == protocol.CodeCausalLimit {
			n++
		}
	}
	return n
}

// moved reports whether a key a refused commit checked has changed since
// the callback read it: kv.commit answers conflict for a failed check and
// for other clashes (an Emission's identity) alike, and only the first is
// cured by rereading.
func (t *storeTx) moved(checks []protocol.KVCheck) bool {
	for _, c := range checks {
		_, version, err := t.h.Get(t.ctx, c.Namespace, c.Key)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			if !c.Absent {
				return true
			}
		case err != nil:
			return false
		case c.Absent || version != c.Version:
			return true
		}
	}
	return false
}

func (t *storeTx) read(k kvKey) ([]byte, bool, error) {
	if v, ok := t.writes[k]; ok {
		return v, v != nil, nil
	}
	v, version, err := t.h.Get(t.ctx, k.ns, k.key)
	if errors.Is(err, storage.ErrNotFound) {
		if _, seen := t.reads[k]; !seen {
			t.reads[k] = kvRead{}
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if _, seen := t.reads[k]; !seen {
		t.reads[k] = kvRead{found: true, version: version}
	}
	return v, true, nil
}

func (t *storeTx) Get(namespace, key string) ([]byte, error) {
	v, found, err := t.read(kvKey{namespace, key})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, storage.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (t *storeTx) write(k kvKey, v []byte) {
	if _, ok := t.writes[k]; !ok {
		t.order = append(t.order, k)
	}
	t.writes[k] = v
}

func (t *storeTx) Put(namespace, key string, value []byte) error {
	if namespace == "" || key == "" || value == nil {
		return storage.ErrInvalid
	}
	t.write(kvKey{namespace, key}, append([]byte(nil), value...))
	return nil
}

func (t *storeTx) Delete(namespace, key string) error {
	if namespace == "" || key == "" {
		return storage.ErrInvalid
	}
	t.write(kvKey{namespace, key}, nil)
	return nil
}

func (t *storeTx) List(namespace, prefix string) ([]storage.Entry, error) {
	entries, err := t.h.List(t.ctx, namespace, prefix)
	if err != nil {
		return nil, err
	}
	merged := map[string][]byte{}
	for _, e := range entries {
		k := kvKey{namespace, e.Key}
		if _, seen := t.reads[k]; !seen {
			t.reads[k] = kvRead{found: true, version: e.Version}
		}
		merged[e.Key] = e.Value
	}
	for k, v := range t.writes {
		if k.ns != namespace || !strings.HasPrefix(k.key, prefix) {
			continue
		}
		if v == nil {
			delete(merged, k.key)
		} else {
			merged[k.key] = v
		}
	}
	out := make([]storage.Entry, 0, len(merged))
	for k, v := range merged {
		out = append(out, storage.Entry{Key: k, Value: append([]byte(nil), v...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Scoped state reads.

func (t *storeTx) Work(id domain.ID) (domain.Work, error) {
	var out protocol.Work
	if err := t.h.Call(t.ctx, "state.work", protocol.StateParams{ID: string(id)}, &out); err != nil {
		return domain.Work{}, err
	}
	return out.Domain(), nil
}

func (t *storeTx) ListWorks() ([]domain.Work, error) { return t.h.Works(t.ctx, "") }

// LiveWorks reads the Work not finished through state.works, which the host
// serves from its index: the cost follows the live set.
func (t *storeTx) LiveWorks() ([]domain.Work, error) {
	works, err := t.h.QueryWorks(t.ctx, storage.WorkQuery{States: storage.LiveWorkStates}, nil)
	if err != nil {
		return nil, err
	}
	sort.Slice(works, func(i, j int) bool { return works[i].ID < works[j].ID })
	return works, nil
}

// QueryWorks reads through state.works, which the host serves from its
// indexes. CountWorks and WorkFacets read every Work q selects, so their
// cost follows those Work, not every Work ever made.
func (t *storeTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	return t.h.QueryWorks(t.ctx, q, nil)
}
func (t *storeTx) CountWorks(q storage.WorkQuery) (int, error) {
	f, err := t.WorkFacets(q)
	return f.Count, err
}
func (t *storeTx) WorkFacets(q storage.WorkQuery) (storage.WorkFacets, error) {
	q.After, q.Limit = nil, 0
	works, err := t.h.QueryWorks(t.ctx, q, nil)
	if err != nil {
		return storage.WorkFacets{}, err
	}
	_, f := storage.SelectWorks(works, q)
	return f, nil
}

// ReferencedArtifacts answers from the attempts the extension can see.
func (t *storeTx) ReferencedArtifacts(ids []string) ([]string, error) {
	if err := storage.ValidReferenceQuery(ids); err != nil {
		return nil, err
	}
	xs, err := t.ListExecutions("")
	if err != nil {
		return nil, err
	}
	return storage.ReferencedIn(xs, ids)
}

// ArtifactHolders answers from the attempts the extension can see.
func (t *storeTx) ArtifactHolders(id string) ([]domain.ID, error) {
	if id == "" {
		return nil, storage.ErrInvalid
	}
	xs, err := t.ListExecutions("")
	if err != nil {
		return nil, err
	}
	return storage.HoldersIn(xs, id)
}

// LiveExecutions filters ListExecutions: the host serves no narrower read.
func (t *storeTx) LiveExecutions() ([]domain.Execution, error) {
	xs, err := t.ListExecutions("")
	if err != nil {
		return nil, err
	}
	out := []domain.Execution{}
	for _, x := range xs {
		if !x.State.Terminal() {
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// WorkByCorrelation reads the Work owning k through state.works, which the
// host answers from its correlation index.
func (t *storeTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	works, err := t.h.QueryWorks(t.ctx, storage.WorkQuery{}, &k)
	if err != nil {
		return domain.Work{}, err
	}
	if len(works) == 0 {
		return domain.Work{}, storage.ErrNotFound
	}
	return works[0], nil
}

func (t *storeTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	if work == "" {
		works, err := t.ListWorks()
		if err != nil {
			return nil, err
		}
		var all []domain.Execution
		for _, w := range works {
			xs, err := t.ListExecutions(w.ID)
			if err != nil {
				return nil, err
			}
			all = append(all, xs...)
		}
		return all, nil
	}
	xs, err := t.h.Attempts(t.ctx, storage.ExecutionQuery{WorkID: work, Order: storage.ExecutionAttempt})
	if err != nil {
		return nil, err
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].ID < xs[j].ID })
	return xs, nil
}

// QueryExecutions pages one Work's attempts by number through
// state.executions, which the host serves from its index: the cost follows
// the attempts it returns. Any other query is answered from ListExecutions,
// as LiveExecutions is.
func (t *storeTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	if q.ByAttemptAlone() {
		return t.h.Attempts(t.ctx, q)
	}
	return storage.ScanExecutions(t, q)
}

// Execution reads one attempt through state.execution.
func (t *storeTx) Execution(id domain.ID) (domain.Execution, error) {
	return t.h.Execution(t.ctx, id)
}

func (t *storeTx) Event(id domain.ID) (domain.AcceptedEvent, error) {
	var out protocol.AcceptedEvent
	if err := t.h.Call(t.ctx, "state.event", protocol.StateParams{ID: string(id)}, &out); err != nil {
		return domain.AcceptedEvent{}, err
	}
	return out.Domain(), nil
}

func (t *storeTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return pages(after, limit, func(after uint64, page int) ([]domain.AcceptedEvent, error) { return t.h.Events(t.ctx, after, page) })
}

// pages reads read's pages of at most 1000 after a sequence until limit
// (zero = all) or a short page, which Host.Events and Host.WorkEvents answer
// only at the end.
func pages(after uint64, limit int, read func(after uint64, page int) ([]domain.AcceptedEvent, error)) ([]domain.AcceptedEvent, error) {
	var all []domain.AcceptedEvent
	for {
		page := protocol.MaxEventsPage
		if limit > 0 && limit-len(all) < page {
			page = limit - len(all)
		}
		events, err := read(after, page)
		if err != nil {
			return nil, err
		}
		all = append(all, events...)
		if len(events) < page || limit > 0 && len(all) >= limit {
			return all, nil
		}
		after = events[len(events)-1].Sequence
	}
}

// notOffered refuses an event read the protocol has no indexed call for. Its
// contract promises a cost that follows what it returns (storage.Tx), which
// only fetching the whole log could answer here.
func notOffered(read string) error {
	return fmt.Errorf("sdk: %s isn't offered over the protocol, where it would read the whole event log: %w", read, storage.ErrUnsupported)
}

// The routing backlog is the runtime's own.

func (t *storeTx) UnroutedEvents(uint64, int) ([]domain.AcceptedEvent, error) {
	return nil, notOffered("UnroutedEvents")
}
func (t *storeTx) UnroutedInput(storage.InputTarget, uint64, uint64) ([]domain.AcceptedEvent, error) {
	return nil, notOffered("UnroutedInput")
}
func (t *storeTx) UnroutedOfType([]string) ([]domain.AcceptedEvent, error) {
	return nil, notOffered("UnroutedOfType")
}

// WorkEvents reads one Work's events through state.work_events, which the
// host serves from its index: the cost follows the Work's own events, not
// the retained log.
func (t *storeTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if work == "" {
		return []domain.AcceptedEvent{}, nil
	}
	out, err := pages(after, limit, func(after uint64, page int) ([]domain.AcceptedEvent, error) {
		return t.h.WorkEvents(t.ctx, work, after, page)
	})
	if out == nil && err == nil {
		out = []domain.AcceptedEvent{}
	}
	return out, err
}

// selected reads the Events q selects, those carrying key when it is set, in
// sequence order through state.events. The host picks them by its indexes and
// sends no others, so the cost follows the answer, not the retained log. A
// host that predates a filter ignores it and sends more, so only what q
// matches is kept, a page at a time. q.Key and q.Newest aren't carried.
func (t *storeTx) selected(q storage.EventQuery, key *domain.CorrelationKey) ([]domain.AcceptedEvent, error) {
	out := []domain.AcceptedEvent{}
	if q.Within != nil && len(q.Within) == 0 {
		return out, nil
	}
	p := protocol.StateParams{After: q.After, Type: q.Type, Source: q.Source}
	for _, id := range q.Within {
		p.Scopes = append(p.Scopes, string(id))
	}
	if key != nil {
		p.Correlation = &protocol.Key{Source: key.Source, ExternalID: key.ExternalID}
	}
	for unfiltered := false; ; {
		// What is left to find, unless the host has shown that it sends
		// others too: then whole pages, for fewer calls.
		p.Limit = protocol.MaxEventsPage
		if q.Limit > 0 && !unfiltered {
			p.Limit = min(p.Limit, q.Limit-len(out))
		}
		page, err := t.h.eventsPage(t.ctx, "state.events", p)
		if err != nil {
			return nil, err
		}
		for _, w := range page.Events {
			p.After = w.Sequence
			if q.Before != 0 && w.Sequence >= q.Before {
				return out, nil
			}
			a := w.Domain()
			if !q.Matches(a) || key != nil && (a.Event.CorrelationKey == nil || *a.Event.CorrelationKey != *key) {
				unfiltered = true
				continue
			}
			if out = append(out, a); len(out) == q.Limit {
				return out, nil
			}
		}
		if page.Next == 0 && len(page.Events) < p.Limit {
			return out, nil
		}
	}
}

// ScopeEvents is answered by the host's scope index. Every event the host
// returns carries its scope, so none is unrecorded here and "" in scopes
// matches nothing.
func (t *storeTx) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if len(scopes) == 0 {
		return []domain.AcceptedEvent{}, nil
	}
	return t.selected(storage.EventQuery{Within: scopes, After: after, Limit: limit}, nil)
}

// TypeEvents is answered by the host's type index, in scopes as ScopeEvents.
func (t *storeTx) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if eventType == "" { // no Event's, and any type's to a query
		return []domain.AcceptedEvent{}, nil
	}
	return t.selected(storage.EventQuery{Type: eventType, Within: scopes, After: after, Limit: limit}, nil)
}

// CorrelationEvents is answered by the host's index of keys.
func (t *storeTx) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.selected(storage.EventQuery{After: after, Limit: limit}, &key)
}

// QueryEvents of one Work reads that Work's events (WorkEvents) and selects
// among them. Any other is answered by the host's indexes, except by q.Key,
// which names no source, and the newest few (q.Newest with a q.Limit): the
// host has no call for those, so they are refused.
func (t *storeTx) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	if q.WorkID != "" {
		all, err := t.WorkEvents(q.WorkID, q.After, 0)
		if err != nil {
			return nil, err
		}
		return storage.SelectEvents(all, q), nil
	}
	if q.Key != "" {
		return nil, notOffered("QueryEvents by Key without a WorkID")
	}
	if q.Newest && q.Limit > 0 {
		return nil, notOffered("QueryEvents for the Newest up to a Limit without a WorkID")
	}
	out, err := t.selected(q, nil)
	if q.Newest {
		slices.Reverse(out)
	}
	return out, err
}

// LatestSequence is the log's latest sequence, through state.sequence: a
// cursor for Events, which may lie past the last Event of the extension's
// own scopes.
func (t *storeTx) LatestSequence() (uint64, error) {
	var out protocol.StateSequenceResult
	if err := t.h.Call(t.ctx, "state.sequence", protocol.StateParams{}, &out); err != nil {
		return 0, err
	}
	return out.Sequence, nil
}

// EventByDelivery reads one Event through state.delivery, which the host
// answers from its delivery index.
func (t *storeTx) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	return t.h.EventByDelivery(t.ctx, source, deliveryID)
}

func (t *storeTx) ListScopes() ([]domain.Scope, error) {
	var out []protocol.Scope
	if err := t.h.Call(t.ctx, "state.scopes", protocol.StateParams{}, &out); err != nil {
		return nil, err
	}
	scopes := make([]domain.Scope, len(out))
	for i, s := range out {
		scopes[i] = s.Domain()
	}
	return scopes, nil
}

func (t *storeTx) Scope(id domain.ID) (domain.Scope, error) {
	var out protocol.Scope
	if err := t.h.Call(t.ctx, "state.scopes", protocol.StateParams{ID: string(id)}, &out); err != nil {
		return domain.Scope{}, err
	}
	return out.Domain(), nil
}

func (t *storeTx) ListTimers() ([]domain.Timer, error) {
	var out []protocol.Timer
	if err := t.h.Call(t.ctx, "state.timers", protocol.StateParams{}, &out); err != nil {
		return nil, err
	}
	timers := make([]domain.Timer, len(out))
	for i, x := range out {
		timers[i] = x.Domain()
	}
	return timers, nil
}

func (t *storeTx) Timer(id domain.ID) (domain.Timer, error) {
	timers, err := t.ListTimers()
	if err != nil {
		return domain.Timer{}, err
	}
	for _, x := range timers {
		if x.ID == id {
			return x, nil
		}
	}
	return domain.Timer{}, storage.ErrNotFound
}

// Core writes and unexported reads are not offered.

func (t *storeTx) AcceptEvent(domain.Event) (domain.AcceptedEvent, bool, error) {
	return domain.AcceptedEvent{}, false, ErrReadOnly
}
func (t *storeTx) MarkRouted(domain.ID, domain.ID, string) error        { return ErrReadOnly }
func (t *storeTx) SetAside(domain.ID, domain.ID) error                  { return ErrReadOnly }
func (t *storeTx) SetEventScope(domain.ID, domain.ID) error             { return ErrReadOnly }
func (t *storeTx) PutWork(domain.Work, domain.Revision) error           { return ErrReadOnly }
func (t *storeTx) PutExecution(domain.Execution, domain.Revision) error { return ErrReadOnly }
func (t *storeTx) SetExecutionExecutor(domain.ID, string) error         { return ErrReadOnly }
func (t *storeTx) RetireEvent(domain.ID) error                          { return ErrReadOnly }
func (t *storeTx) EraseEvent(domain.ID, domain.Erasure) error           { return ErrReadOnly }
func (t *storeTx) EraseWork(domain.ID, domain.Erasure) error            { return ErrReadOnly }
func (t *storeTx) EraseExecution(domain.ID, domain.Erasure) error       { return ErrReadOnly }
func (t *storeTx) EraseWait(domain.ID, domain.Erasure) error            { return ErrReadOnly }
func (t *storeTx) Tombstones(uint64, int) ([]domain.AcceptedEvent, error) {
	return nil, ErrReadOnly
}
func (t *storeTx) PublishFinishedArtifacts(domain.ID, []domain.ArtifactRef) error {
	return ErrReadOnly
}
func (t *storeTx) Claim(domain.ID, string, time.Duration) (domain.LeaseRef, error) {
	return domain.LeaseRef{}, ErrReadOnly
}
func (t *storeTx) Renew(domain.LeaseRef, time.Duration) error                { return ErrReadOnly }
func (t *storeTx) Release(domain.LeaseRef) error                             { return ErrReadOnly }
func (t *storeTx) DeleteTimer(domain.ID, domain.Revision) error              { return ErrReadOnly }
func (t *storeTx) PutTimer(domain.Timer, domain.Revision) error              { return ErrReadOnly }
func (t *storeTx) FireTimer(domain.ID, domain.Revision, *domain.Timer) error { return ErrReadOnly }

// ListWaits is a Work's Waits, through state.waits (a Work outside the
// extension's scopes is not found).
func (t *storeTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	var out []protocol.Wait
	if err := t.h.Call(t.ctx, "state.waits", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, err
	}
	waits := make([]domain.Wait, 0, len(out))
	for _, w := range out {
		waits = append(waits, w.Domain())
	}
	return waits, nil
}
func (t *storeTx) ActiveWaits() ([]domain.Wait, error)          { return nil, ErrReadOnly }
func (t *storeTx) Wait(domain.ID) (domain.Wait, error)          { return domain.Wait{}, ErrReadOnly }
func (t *storeTx) PutWait(domain.Wait, domain.Revision) error   { return ErrReadOnly }
func (t *storeTx) PutScope(domain.Scope, domain.Revision) error { return ErrReadOnly }

// The audit ledger is the host's: an extension reads it through the
// management API's GET /v1/audit, with an operator credential.
func (t *storeTx) AppendAudit(domain.AuditRecord) (domain.AuditRecord, error) {
	return domain.AuditRecord{}, ErrReadOnly
}
func (t *storeTx) AuditRecords(uint64, int) ([]domain.AuditRecord, error) { return nil, ErrReadOnly }

var _ storage.Store = (*Store)(nil)

// Artifacts is storage.Artifacts over the host's artifact.* methods: Create
// writes in acknowledged chunks of at most protocol.MaxChunkBytes and Commit
// publishes the immutable artifact. A host with no artifact store refuses
// Create with storage.ErrUnsupported. Open reads content the host lets the
// extension read (artifact.read): a file a toolbelt call it is serving
// names (extension.CallFiles), while it serves that call; the host refuses
// any other. Delete is host-only.
type Artifacts struct{ h *Host }

// NewArtifacts returns the Artifacts of a connection's Host.
func NewArtifacts(h *Host) *Artifacts { return &Artifacts{h: h} }

func (a *Artifacts) Create(ctx context.Context, mediaType string) (storage.ArtifactWriter, error) {
	var created protocol.ArtifactCreateResult
	if err := a.h.Call(ctx, "artifact.create", protocol.ArtifactCreateParams{MediaType: mediaType}, &created); err != nil {
		if errors.Is(err, extension.ErrUnsupported) {
			return nil, fmt.Errorf("%w: %w", storage.ErrUnsupported, err)
		}
		return nil, err
	}
	return &artifactWriter{h: a.h, ctx: ctx, id: created.Writer}, nil
}
func (a *Artifacts) Open(ctx context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	r := &artifactReader{h: a.h, ctx: ctx, ref: protocol.FromArtifact(ref)}
	// The first chunk is read now, so a refusal is Open's error.
	if err := r.fill(); err != nil {
		return nil, err
	}
	return r, nil
}

// artifactReader reads committed content in chunks of at most
// protocol.MaxChunkBytes. The host checks the content against its digest
// as it serves it, so a read to io.EOF proves it.
type artifactReader struct {
	h      *Host
	ctx    context.Context
	ref    protocol.ArtifactRef
	buf    []byte
	offset int64
	eof    bool
	err    error
}

func (r *artifactReader) fill() error {
	var out protocol.ArtifactReadResult
	if err := r.h.Call(r.ctx, "artifact.read", protocol.ArtifactReadParams{Artifact: r.ref, Offset: r.offset, Length: protocol.MaxChunkBytes}, &out); err != nil {
		r.err = err
		return err
	}
	if len(out.Chunk) == 0 && !out.EOF {
		r.err = storage.ErrCorrupt
		return r.err
	}
	r.buf, r.eof = out.Chunk, out.EOF
	r.offset += int64(len(out.Chunk))
	return nil
}

func (r *artifactReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.eof {
			return 0, io.EOF
		}
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *artifactReader) Close() error {
	r.buf, r.eof, r.err = nil, true, nil
	return nil
}
func (a *Artifacts) Delete(context.Context, storage.ArtifactRef) error { return ErrReadOnly }

type artifactWriter struct {
	h    *Host
	ctx  context.Context
	id   string
	done bool
}

func (w *artifactWriter) Write(b []byte) (int, error) {
	if w.done {
		return 0, storage.ErrInvalid
	}
	n := 0
	for len(b) > 0 {
		c := min(len(b), protocol.MaxChunkBytes)
		if err := w.h.Call(w.ctx, "artifact.write", protocol.ArtifactWriteParams{Writer: w.id, Chunk: b[:c]}, nil); err != nil {
			return n, err
		}
		n += c
		b = b[c:]
	}
	return n, nil
}
func (w *artifactWriter) Close() error {
	if w.done {
		return nil
	}
	w.done = true
	return w.h.Call(context.Background(), "artifact.abort", protocol.ArtifactTarget{Writer: w.id}, nil)
}
func (w *artifactWriter) Commit(ctx context.Context) (storage.ArtifactRef, error) {
	if w.done {
		return storage.ArtifactRef{}, storage.ErrInvalid
	}
	w.done = true
	var ref protocol.ArtifactRef
	if err := w.h.Call(ctx, "artifact.commit", protocol.ArtifactTarget{Writer: w.id}, &ref); err != nil {
		return storage.ArtifactRef{}, err
	}
	return ref.Domain(), nil
}

var _ storage.Artifacts = (*Artifacts)(nil)
