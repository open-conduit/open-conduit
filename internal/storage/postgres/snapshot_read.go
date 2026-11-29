package postgres

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// snapshotState is a snapshot's records decoded, which ReadSnapshot reads
// without a server: a restore checks a bundle with it before it writes to a
// database it couldn't take back. Decoding it is also how a snapshot's
// records are verified, since every record must decode as its domain type
// and agree with the columns kept beside it.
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

// decodeState decodes and cross-checks d's records.
func decodeState(d *dump) (*snapshotState, error) {
	s := &snapshotState{
		works: map[domain.ID]domain.Work{}, executions: map[domain.ID]domain.Execution{}, timers: map[domain.ID]domain.Timer{},
		waits: map[domain.ID]domain.Wait{}, scopes: map[domain.ID]domain.Scope{}, kv: map[string]map[string][]byte{},
	}
	mismatch := func(table, id string) error {
		return fmt.Errorf("%w: the %s row %q doesn't agree with its record", errSnapshot, table, id)
	}
	for _, r := range d.rows["event_sequence"] {
		s.sequence = uint64(r[1].(int64))
	}
	for _, r := range d.rows["scopes"] {
		v, err := decodeRecord[domain.Scope]("scopes", r[2])
		if err != nil {
			return nil, err
		}
		if string(v.ID) != r[0] || string(v.ParentID) != str(r[1]) {
			return nil, mismatch("scopes", str(r[0]))
		}
		s.scopes[v.ID] = v
	}
	for _, r := range d.rows["works"] {
		v, err := decodeRecord[domain.Work]("works", r[9])
		if err != nil {
			return nil, err
		}
		if string(v.ID) != r[0] || string(v.ScopeID) != r[1] || string(v.ParentID) != str(r[2]) || string(v.State) != r[3] || v.Kind != r[4] ||
			storage.WorkSource(v) != r[5] || v.LatestExecutor != r[6] || v.CreatedAt.UnixNano() != r[7] || v.UpdatedAt.UnixNano() != r[8] {
			return nil, mismatch("works", str(r[0]))
		}
		s.works[v.ID] = v
	}
	keys := 0
	for _, w := range s.works {
		keys += len(w.CorrelationKeys)
	}
	if len(d.rows["correlations"]) != keys {
		return nil, fmt.Errorf("%w: the correlations don't match the Work's keys", errSnapshot)
	}
	for _, r := range d.rows["correlations"] {
		w, ok := s.works[domain.ID(str(r[2]))]
		if !ok || !slices.Contains(w.CorrelationKeys, domain.CorrelationKey{Source: str(r[0]), ExternalID: str(r[1])}) {
			return nil, fmt.Errorf("%w: the correlations don't match the Work's keys", errSnapshot)
		}
	}
	for _, r := range d.rows["events"] {
		a, err := decodeRecord[domain.AcceptedEvent]("events", r[12])
		if err != nil {
			return nil, err
		}
		var ks, kid string
		if k := a.Event.CorrelationKey; k != nil {
			ks, kid = k.Source, k.ExternalID
		}
		if int64(a.Sequence) != r[0] || string(a.Event.ID) != r[1] || a.Event.Source != r[2] || a.Event.DeliveryID != r[3] || a.Event.Type != r[4] ||
			string(a.Event.WorkID) != r[5] || string(a.Event.ExecutionID) != r[6] || ks != str(r[7]) || kid != str(r[8]) ||
			a.Routed != r[9] || string(a.RoutedWorkID) != r[10] || string(a.ScopeID) != r[11] || a.Retired {
			return nil, mismatch("events", str(r[1]))
		}
		s.events = append(s.events, a)
	}
	for _, r := range d.rows["event_tombstones"] {
		a, err := decodeRecord[domain.AcceptedEvent]("event_tombstones", r[4])
		if err != nil {
			return nil, err
		}
		if string(a.Event.ID) != r[0] || a.Event.Source != r[1] || a.Event.DeliveryID != r[2] || int64(a.Sequence) != r[3] || !a.Retired {
			return nil, mismatch("event_tombstones", str(r[0]))
		}
		s.tombstones = append(s.tombstones, a)
	}
	refs := map[[2]string]bool{}
	for _, r := range d.rows["executions"] {
		x, err := decodeRecord[domain.Execution]("executions", r[4])
		if err != nil {
			return nil, err
		}
		if string(x.ID) != r[0] || string(x.WorkID) != r[1] || int64(x.Attempt) != r[2] || x.State.Terminal() == r[3] {
			return nil, mismatch("executions", str(r[0]))
		}
		s.executions[x.ID] = x
		for _, ref := range x.AllArtifacts() {
			if ref.ID != "" {
				refs[[2]string{ref.ID, string(x.ID)}] = true
			}
		}
	}
	if len(d.rows["execution_artifacts"]) != len(refs) {
		return nil, fmt.Errorf("%w: the artifact references don't match the attempts' records", errSnapshot)
	}
	for _, r := range d.rows["execution_artifacts"] {
		if !refs[[2]string{str(r[0]), str(r[1])}] {
			return nil, fmt.Errorf("%w: the artifact references don't match the attempts' records", errSnapshot)
		}
	}
	versions := map[string]int64{}
	for _, r := range d.rows["timer_versions"] {
		versions[str(r[0])] = r[1].(int64)
	}
	for _, r := range d.rows["timers"] {
		v, err := decodeRecord[domain.Timer]("timers", r[1])
		if err != nil {
			return nil, err
		}
		if string(v.ID) != r[0] || int64(v.Revision) != versions[str(r[0])] {
			return nil, mismatch("timers", str(r[0]))
		}
		s.timers[v.ID] = v
	}
	for _, r := range d.rows["waits"] {
		v, err := decodeRecord[domain.Wait]("waits", r[4])
		if err != nil {
			return nil, err
		}
		if string(v.ID) != r[0] || string(v.WorkID) != r[1] || string(v.ExecutionID) != r[2] || (v.State == domain.WaitActive) != r[3] {
			return nil, mismatch("waits", str(r[0]))
		}
		s.waits[v.ID] = v
	}
	for _, r := range d.rows["kv"] {
		ns := str(r[0])
		if s.kv[ns] == nil {
			s.kv[ns] = map[string][]byte{}
		}
		s.kv[ns][string(r[1].([]byte))] = r[2].([]byte)
	}
	for _, r := range d.rows["audit"] {
		v, err := decodeRecord[domain.AuditRecord]("audit", r[1])
		if err != nil {
			return nil, err
		}
		if int64(v.Sequence) != r[0] {
			return nil, mismatch("audit", fmt.Sprint(r[0]))
		}
		s.audit = append(s.audit, v)
	}
	return s, nil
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
