package postgres

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// snapshotState is a snapshot's records decoded, which ReadSnapshot reads
// without a server: a restore checks a bundle with it before it writes to a
// database it couldn't take back. It is the whole state in memory (loadState).
type snapshotState struct {
	sequence   uint64
	events     []domain.AcceptedEvent // by sequence
	tombstones []domain.AcceptedEvent // by sequence
	works      map[domain.ID]domain.Work
	executions map[domain.ID]domain.Execution
	timers     map[domain.ID]domain.Timer
	waits      map[domain.ID]domain.Wait
	scopes     map[domain.ID]domain.Scope
	kv         map[string]map[string][]byte
	audit      []domain.AuditRecord
}

func decodeRecord[T any](table string, b any) (T, error) {
	var v T
	if err := json.Unmarshal(b.([]byte), &v); err != nil {
		return v, fmt.Errorf("%w: a %s record doesn't decode: %v", errSnapshot, table, err)
	}
	normalize(&v)
	return v, nil
}

func str(v any) string {
	if v == nil {
		return ""
	}
	return v.(string)
}

// loadState reads the snapshot at path, which verifySnapshot has verified,
// into memory, and checks what needs the whole of it. It holds every record
// of the state, decoded: memory on the order of the state's size, events and
// the audit ledger included. Only ReadSnapshot pays it, because it has to
// answer any read without a server; verifying, restoring and the integrity
// check stream instead.
func loadState(path string) (*snapshotState, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := &snapshotState{
		works: map[domain.ID]domain.Work{}, executions: map[domain.ID]domain.Execution{}, timers: map[domain.ID]domain.Timer{},
		waits: map[domain.ID]domain.Wait{}, scopes: map[domain.ID]domain.Scope{}, kv: map[string]map[string][]byte{},
	}
	versions := map[domain.ID]int64{}
	if _, err := scanDump(f, func(t *tableSpec, r dumpRow, record any) error {
		switch v := record.(type) {
		case domain.Scope:
			s.scopes[v.ID] = v
		case domain.Work:
			s.works[v.ID] = v
		case domain.AcceptedEvent:
			if t.name == "events" {
				s.events = append(s.events, v)
			} else {
				s.tombstones = append(s.tombstones, v)
			}
		case domain.Execution:
			s.executions[v.ID] = v
		case domain.Timer:
			s.timers[v.ID] = v
		case domain.Wait:
			s.waits[v.ID] = v
		case domain.AuditRecord:
			s.audit = append(s.audit, v)
		}
		switch t.name {
		case "event_sequence":
			s.sequence = uint64(r[1].(int64))
		case "timer_versions":
			versions[domain.ID(str(r[0]))] = r[1].(int64)
		case "kv":
			ns := str(r[0])
			if s.kv[ns] == nil {
				s.kv[ns] = map[string][]byte{}
			}
			s.kv[ns][string(r[1].([]byte))] = r[2].([]byte)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := s.check(versions); err != nil {
		return nil, err
	}
	return s, nil
}

// check holds the loaded state to what the server enforces on live state and
// a restore: foreign keys, the secondary unique keys, one live attempt per
// Work, no Event both live and retired, and each timer's revision matching
// its version.
func (s *snapshotState) check(versions map[domain.ID]int64) error {
	bad := badSnapshot
	for _, sc := range s.scopes {
		if _, ok := s.scopes[sc.ParentID]; sc.ParentID != "" && !ok {
			return bad("scope %s names a parent it lacks", sc.ID)
		}
	}
	for _, w := range s.works {
		if _, ok := s.scopes[w.ScopeID]; !ok {
			return bad("Work %s names a scope it lacks", w.ID)
		}
		if _, ok := s.works[w.ParentID]; w.ParentID != "" && !ok {
			return bad("Work %s names a parent it lacks", w.ID)
		}
	}
	ids := map[domain.ID]bool{}
	for _, list := range [][]domain.AcceptedEvent{s.events, s.tombstones} {
		seen := map[[2]string]bool{}
		for _, a := range list {
			if ids[a.Event.ID] {
				return bad("Event %s is there twice, or both live and retired", a.Event.ID)
			}
			ids[a.Event.ID] = true
			d := [2]string{a.Event.Source, a.Event.DeliveryID}
			if seen[d] {
				return bad("two Events have delivery %v", d)
			}
			seen[d] = true
		}
	}
	sequences := map[uint64]bool{}
	for _, a := range s.events {
		sequences[a.Sequence] = true
	}
	for _, a := range s.tombstones {
		if sequences[a.Sequence] {
			return bad("sequence %d is both live and retired", a.Sequence)
		}
	}
	attempts, live := map[[2]any]bool{}, map[domain.ID]bool{}
	for _, x := range s.executions {
		if _, ok := s.works[x.WorkID]; !ok {
			return bad("attempt %s names Work it lacks", x.ID)
		}
		k := [2]any{x.WorkID, x.Attempt}
		if attempts[k] {
			return bad("Work %s has two attempts numbered %d", x.WorkID, x.Attempt)
		}
		attempts[k] = true
		if !x.State.Terminal() {
			if live[x.WorkID] {
				return bad("Work %s has two live attempts", x.WorkID)
			}
			live[x.WorkID] = true
		}
	}
	for _, tm := range s.timers {
		if v, ok := versions[tm.ID]; !ok || v != int64(tm.Revision) {
			return bad("timer %s has no matching version", tm.ID)
		}
	}
	for _, w := range s.waits {
		if _, ok := s.works[w.WorkID]; !ok {
			return bad("wait %s names Work it lacks", w.ID)
		}
		if _, ok := s.executions[w.ExecutionID]; !ok {
			return bad("wait %s names an attempt it lacks", w.ID)
		}
	}
	return nil
}

// snapshotTx reads a snapshotState as storage.Tx. It is only ever handed out
// through storage.ReadOnly, which refuses every write before it reaches the
// embedded nil Tx.
type snapshotTx struct {
	storage.Tx
	s *snapshotState
}

func page[T any](in []T, keep func(T) bool, limit int) []T {
	out := []T{}
	for _, v := range in {
		if keep(v) && (limit <= 0 || len(out) < limit) {
			out = append(out, v)
		}
	}
	return out
}

func sortedByID[V any](m map[domain.ID]V) []V {
	ids := make([]domain.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]V, 0, len(ids))
	for _, id := range ids {
		out = append(out, m[id])
	}
	return out
}

func found[T any](m map[domain.ID]T, id domain.ID) (T, error) {
	v, ok := m[id]
	if !ok {
		return v, storage.ErrNotFound
	}
	return v, nil
}

func (t snapshotTx) Event(id domain.ID) (domain.AcceptedEvent, error) {
	for _, list := range [][]domain.AcceptedEvent{t.s.events, t.s.tombstones} {
		for _, a := range list {
			if a.Event.ID == id {
				return a, nil
			}
		}
	}
	return domain.AcceptedEvent{}, storage.ErrNotFound
}
func (t snapshotTx) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	for _, list := range [][]domain.AcceptedEvent{t.s.events, t.s.tombstones} {
		for _, a := range list {
			if a.Event.Source == source && a.Event.DeliveryID == deliveryID {
				return a, nil
			}
		}
	}
	return domain.AcceptedEvent{}, storage.ErrNotFound
}
func (t snapshotTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool { return a.Sequence > after }, limit), nil
}
func (t snapshotTx) Tombstones(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.tombstones, func(a domain.AcceptedEvent) bool { return a.Sequence > after }, limit), nil
}
func (t snapshotTx) UnroutedEvents(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool { return a.Sequence > after && !a.Routed }, limit), nil
}
func (t snapshotTx) UnroutedInput(target storage.InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool {
		if a.Routed || a.Sequence <= after || before != 0 && a.Sequence >= before {
			return false
		}
		e := a.Event
		if target.Work != "" && e.WorkID == target.Work {
			return true
		}
		if x, ok := t.s.executions[e.ExecutionID]; target.Work != "" && e.ExecutionID != "" && ok && x.WorkID == target.Work {
			return true
		}
		return e.CorrelationKey != nil && slices.Contains(target.Keys, *e.CorrelationKey)
	}, 0), nil
}
func (t snapshotTx) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool { return !a.Routed && slices.Contains(types, a.Event.Type) }, 0), nil
}
func (t snapshotTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool {
		return work != "" && a.Sequence > after && (a.Event.WorkID == work || a.RoutedWorkID == work)
	}, limit), nil
}
func (t snapshotTx) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool { return a.Sequence > after && slices.Contains(scopes, a.ScopeID) }, limit), nil
}
func (t snapshotTx) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return page(t.s.events, func(a domain.AcceptedEvent) bool {
		return a.Sequence > after && a.Event.Type == eventType && (scopes == nil || slices.Contains(scopes, a.ScopeID))
	}, limit), nil
}
func (t snapshotTx) LatestSequence() (uint64, error) { return t.s.sequence, nil }
func (t snapshotTx) Work(id domain.ID) (domain.Work, error) {
	return found(t.s.works, id)
}
func (t snapshotTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	for _, w := range sortedByID(t.s.works) {
		if slices.Contains(w.CorrelationKeys, k) {
			return w, nil
		}
	}
	return domain.Work{}, storage.ErrNotFound
}
func (t snapshotTx) ListWorks() ([]domain.Work, error) { return sortedByID(t.s.works), nil }
func (t snapshotTx) LiveWorks() ([]domain.Work, error) {
	return page(sortedByID(t.s.works), func(w domain.Work) bool { return !w.State.Terminal() }, 0), nil
}
func (t snapshotTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	if !q.Order.Valid() {
		return nil, storage.ErrInvalid
	}
	p, _ := storage.SelectWorks(sortedByID(t.s.works), q)
	return p, nil
}
func (t snapshotTx) CountWorks(q storage.WorkQuery) (int, error) {
	_, f := storage.SelectWorks(sortedByID(t.s.works), q)
	return f.Count, nil
}
func (t snapshotTx) WorkFacets(q storage.WorkQuery) (storage.WorkFacets, error) {
	_, f := storage.SelectWorks(sortedByID(t.s.works), q)
	return f, nil
}
func (t snapshotTx) Execution(id domain.ID) (domain.Execution, error) {
	return found(t.s.executions, id)
}
func (t snapshotTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	return page(sortedByID(t.s.executions), func(x domain.Execution) bool { return work == "" || x.WorkID == work }, 0), nil
}
func (t snapshotTx) LiveExecutions() ([]domain.Execution, error) {
	return page(sortedByID(t.s.executions), func(x domain.Execution) bool { return !x.State.Terminal() }, 0), nil
}
func (t snapshotTx) ReferencedArtifacts(ids []string) ([]string, error) {
	return storage.ReferencedIn(sortedByID(t.s.executions), ids)
}
func (t snapshotTx) ArtifactHolders(id string) ([]domain.ID, error) {
	return storage.HoldersIn(sortedByID(t.s.executions), id)
}
func (t snapshotTx) Timer(id domain.ID) (domain.Timer, error) { return found(t.s.timers, id) }
func (t snapshotTx) ListTimers() ([]domain.Timer, error)      { return sortedByID(t.s.timers), nil }
func (t snapshotTx) Wait(id domain.ID) (domain.Wait, error)   { return found(t.s.waits, id) }
func (t snapshotTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	return page(sortedByID(t.s.waits), func(w domain.Wait) bool { return work == "" || w.WorkID == work }, 0), nil
}
func (t snapshotTx) ActiveWaits() ([]domain.Wait, error) {
	return page(sortedByID(t.s.waits), func(w domain.Wait) bool { return w.State == domain.WaitActive }, 0), nil
}
func (t snapshotTx) Scope(id domain.ID) (domain.Scope, error) { return found(t.s.scopes, id) }
func (t snapshotTx) ListScopes() ([]domain.Scope, error)      { return sortedByID(t.s.scopes), nil }
func (t snapshotTx) Get(ns, key string) ([]byte, error) {
	if !kvOK(ns, key) {
		return nil, storage.ErrInvalid
	}
	v, ok := t.s.kv[ns][key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}
func (t snapshotTx) List(ns, prefix string) ([]storage.Entry, error) {
	if ns == "" {
		return nil, storage.ErrInvalid
	}
	out := []storage.Entry{}
	for k, v := range t.s.kv[ns] {
		if strings.HasPrefix(k, prefix) {
			out = append(out, storage.Entry{Key: k, Value: append([]byte(nil), v...)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
func (t snapshotTx) AuditRecords(after uint64, limit int) ([]domain.AuditRecord, error) {
	return page(t.s.audit, func(r domain.AuditRecord) bool { return r.Sequence > after }, limit), nil
}

// fence is what Restore does to the state before it publishes it: every
// Execution lease loses its owner and expiry and keeps its epoch, as
// fenceExecutions does in a database. (The tenure Restore ends is no record
// a Tx reads.)
func (s *snapshotState) fence(now time.Time) {
	for id, x := range s.executions {
		if x.Lease.Owner == "" && x.Lease.ExpiresAt.IsZero() {
			continue
		}
		x.Lease.Owner = ""
		x.Lease.ExpiresAt = time.Time{}
		x.Revision++
		x.UpdatedAt = now
		s.executions[id] = x
	}
}

// readState runs read once over s as Restore would publish it, read-only.
func readState(s *snapshotState, now time.Time, read func(storage.Tx) error) error {
	s.fence(now)
	return read(storage.ReadOnly(snapshotTx{s: s}))
}
