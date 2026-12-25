package postgres

import (
	"crypto/sha256"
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

// snapshotIndex is what ReadSnapshot reads a verified snapshot through,
// without a server: a restore checks a bundle with it before it writes to a
// database it couldn't take back. It holds each row's keys and the columns
// reads select on, and where the row is in the file, but no record: a read
// decodes the records it returns from the file, as it returns them. Its
// memory grows with the number of rows, not with their bytes, which is what
// makes events and the audit ledger heavy.
type snapshotIndex struct {
	f   *os.File
	now time.Time

	sequence        uint64
	events          []eventEntry // by sequence
	tombstones      []eventEntry // by sequence
	eventByID       map[domain.ID]eventAt
	eventByDelivery map[[2]string]eventAt
	scopes          map[domain.ID]scopeEntry
	works           map[domain.ID]workEntry
	correlations    map[domain.CorrelationKey]domain.ID
	executions      map[domain.ID]executionEntry
	holders         map[string][]domain.ID
	timers          map[domain.ID]rowRef
	waits           map[domain.ID]waitEntry
	kv              map[string]map[string]rowRef
	audit           []auditEntry // by sequence
	// versions and instance are what a dump reads besides what a Tx does.
	versions map[domain.ID]int64
	instance struct {
		owner string
		epoch uint64
	}
}

// rowRef is where a verified row is in the snapshot, and the digest of its
// line, so a read of it later is refused if the file has changed under it.
type rowRef struct {
	at  int64
	n   int
	sum [sha256.Size]byte
}

func refOf(line rowLine) rowRef {
	return rowRef{at: line.at, n: len(line.raw), sum: sha256.Sum256(line.raw)}
}

type eventEntry struct {
	seq                                uint64
	typ, work, exec, routedWork, scope string
	key                                *domain.CorrelationKey
	routed                             bool
	rowRef
}

// eventAt is an Event's place: in events, or in tombstones when retired.
type eventAt struct {
	retired bool
	i       int
}

type scopeEntry struct {
	parent domain.ID
	rowRef
}

type workEntry struct {
	scope, parent domain.ID
	rowRef
}

type executionEntry struct {
	work    domain.ID
	attempt int64
	active  bool
	rowRef
}

type waitEntry struct {
	work, execution domain.ID
	active          bool
	rowRef
}

type auditEntry struct {
	seq uint64
	rowRef
}

func str(v any) string {
	if v == nil {
		return ""
	}
	return v.(string)
}

func decodeRecord[T any](table string, b any) (T, error) {
	var v T
	if err := json.Unmarshal(b.([]byte), &v); err != nil {
		return v, fmt.Errorf("%w: a %s record doesn't decode: %v", errSnapshot, table, err)
	}
	normalize(&v)
	return v, nil
}

// indexSnapshot verifies the snapshot f holds as a stream, indexes it, and
// checks what needs a set of keys. f stays open: the index reads from it.
func indexSnapshot(f *os.File, now time.Time) (*snapshotIndex, error) {
	s := &snapshotIndex{
		f: f, now: now,
		eventByID: map[domain.ID]eventAt{}, eventByDelivery: map[[2]string]eventAt{},
		scopes: map[domain.ID]scopeEntry{}, works: map[domain.ID]workEntry{}, correlations: map[domain.CorrelationKey]domain.ID{},
		executions: map[domain.ID]executionEntry{}, holders: map[string][]domain.ID{}, timers: map[domain.ID]rowRef{},
		waits: map[domain.ID]waitEntry{}, kv: map[string]map[string]rowRef{},
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil, err
	}
	versions := map[domain.ID]int64{}
	s.versions = versions
	delivery := map[[2]string]bool{}
	if _, err := scanDump(f, func(t *tableSpec, r dumpRow, record any, line rowLine) error {
		ref := refOf(line)
		switch t.name {
		case "event_sequence":
			s.sequence = uint64(r[1].(int64))
		case "scopes":
			s.scopes[domain.ID(str(r[0]))] = scopeEntry{parent: domain.ID(str(r[1])), rowRef: ref}
		case "works":
			s.works[domain.ID(str(r[0]))] = workEntry{scope: domain.ID(str(r[1])), parent: domain.ID(str(r[2])), rowRef: ref}
		case "correlations":
			s.correlations[domain.CorrelationKey{Source: str(r[0]), ExternalID: str(r[1])}] = domain.ID(str(r[2]))
		case "events", "event_tombstones":
			a := record.(domain.AcceptedEvent)
			retired := t.name == "event_tombstones"
			e := eventEntry{seq: a.Sequence, typ: a.Event.Type, work: string(a.Event.WorkID), exec: string(a.Event.ExecutionID),
				routedWork: string(a.RoutedWorkID), scope: string(a.ScopeID), key: a.Event.CorrelationKey, routed: a.Routed, rowRef: ref}
			list := &s.events
			if retired {
				list = &s.tombstones
				e = eventEntry{seq: a.Sequence, rowRef: ref}
			}
			if _, ok := s.eventByID[a.Event.ID]; ok {
				return badSnapshot("Event %s is there twice, or both live and retired", a.Event.ID)
			}
			at := eventAt{retired: retired, i: len(*list)}
			s.eventByID[a.Event.ID] = at
			d := [2]string{a.Event.Source, a.Event.DeliveryID}
			if retired && len(s.tombstones) == 0 {
				delivery = map[[2]string]bool{}
			}
			if delivery[d] {
				return badSnapshot("two Events have delivery %v", d)
			}
			delivery[d] = true
			if _, ok := s.eventByDelivery[d]; !ok {
				s.eventByDelivery[d] = at
			}
			if retired {
				if _, ok := s.eventAt(s.events, a.Sequence); ok {
					return badSnapshot("sequence %d is both live and retired", a.Sequence)
				}
			}
			*list = append(*list, e)
		case "executions":
			s.executions[domain.ID(str(r[0]))] = executionEntry{work: domain.ID(str(r[1])), attempt: r[2].(int64), active: r[3].(bool), rowRef: ref}
		case "execution_artifacts":
			s.holders[str(r[0])] = append(s.holders[str(r[0])], domain.ID(str(r[1])))
		case "timer_versions":
			versions[domain.ID(str(r[0]))] = r[1].(int64)
		case "timers":
			tm := record.(domain.Timer)
			if v, ok := versions[tm.ID]; !ok || v != int64(tm.Revision) {
				return badSnapshot("timer %s has no matching version", tm.ID)
			}
			s.timers[tm.ID] = ref
		case "waits":
			s.waits[domain.ID(str(r[0]))] = waitEntry{work: domain.ID(str(r[1])), execution: domain.ID(str(r[2])), active: r[3].(bool), rowRef: ref}
		case "kv":
			ns := str(r[0])
			if s.kv[ns] == nil {
				s.kv[ns] = map[string]rowRef{}
			}
			s.kv[ns][string(r[1].([]byte))] = ref
		case "audit":
			s.audit = append(s.audit, auditEntry{seq: uint64(r[0].(int64)), rowRef: ref})
		case "instance_lease":
			s.instance.owner, s.instance.epoch = str(r[1]), uint64(r[2].(int64))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, ids := range s.holders {
		slices.Sort(ids)
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	return s, nil
}

// eventAt finds the entry with sequence seq in list, which is by sequence.
func (s *snapshotIndex) eventAt(list []eventEntry, seq uint64) (int, bool) {
	return sort.Find(len(list), func(i int) int {
		switch {
		case seq < list[i].seq:
			return -1
		case seq > list[i].seq:
			return 1
		}
		return 0
	})
}

// check holds the index to what the server enforces on live state and a
// restore and the scan couldn't check as it went: foreign keys, one attempt
// per number and one live attempt per Work.
func (s *snapshotIndex) check() error {
	bad := badSnapshot
	for id, sc := range s.scopes {
		if _, ok := s.scopes[sc.parent]; sc.parent != "" && !ok {
			return bad("scope %s names a parent it lacks", id)
		}
	}
	for id, w := range s.works {
		if _, ok := s.scopes[w.scope]; !ok {
			return bad("Work %s names a scope it lacks", id)
		}
		if _, ok := s.works[w.parent]; w.parent != "" && !ok {
			return bad("Work %s names a parent it lacks", id)
		}
	}
	attempts, live := map[[2]any]bool{}, map[domain.ID]bool{}
	for id, x := range s.executions {
		if _, ok := s.works[x.work]; !ok {
			return bad("attempt %s names Work it lacks", id)
		}
		k := [2]any{x.work, x.attempt}
		if attempts[k] {
			return bad("Work %s has two attempts numbered %d", x.work, x.attempt)
		}
		attempts[k] = true
		if x.active {
			if live[x.work] {
				return bad("Work %s has two live attempts", x.work)
			}
			live[x.work] = true
		}
	}
	for id, w := range s.waits {
		if _, ok := s.works[w.work]; !ok {
			return bad("wait %s names Work it lacks", id)
		}
		if _, ok := s.executions[w.execution]; !ok {
			return bad("wait %s names an attempt it lacks", id)
		}
	}
	return nil
}

// row reads the row at ref back from the file, holding it to the digest its
// line had when it was verified.
func (s *snapshotIndex) row(table string, ref rowRef) (dumpRow, error) {
	b := make([]byte, ref.n)
	if _, err := s.f.ReadAt(b, ref.at); err != nil {
		return nil, fmt.Errorf("postgres: reading the snapshot: %w", err)
	}
	if sha256.Sum256(b) != ref.sum {
		return nil, badSnapshot("it changed after it was verified")
	}
	var raw []json.RawMessage
	if err := strict(b, &raw); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(snapshotTables, func(t tableSpec) bool { return t.name == table })
	return decodeRow(snapshotTables[i], raw)
}

// record reads the record in column col of the row at ref.
func record[T any](s *snapshotIndex, table string, col int, ref rowRef) (T, error) {
	r, err := s.row(table, ref)
	if err != nil {
		var zero T
		return zero, err
	}
	return decodeRecord[T](table, r[col])
}

func (s *snapshotIndex) event(retired bool, ref rowRef) (domain.AcceptedEvent, error) {
	if retired {
		return record[domain.AcceptedEvent](s, "event_tombstones", 4, ref)
	}
	return record[domain.AcceptedEvent](s, "events", 12, ref)
}

// execution reads an attempt as Restore publishes it: its lease loses its
// owner and expiry and keeps its epoch, as fenceExecutions does in a
// database. (The tenure Restore ends is no record a Tx reads.)
func (s *snapshotIndex) execution(ref rowRef) (domain.Execution, error) {
	x, err := record[domain.Execution](s, "executions", 4, ref)
	if err != nil || x.Lease.Owner == "" && x.Lease.ExpiresAt.IsZero() {
		return x, err
	}
	x.Lease.Owner = ""
	x.Lease.ExpiresAt = time.Time{}
	x.Revision++
	x.UpdatedAt = s.now
	return x, nil
}

func (s *snapshotIndex) work(ref rowRef) (domain.Work, error) {
	return record[domain.Work](s, "works", 9, ref)
}

func (s *snapshotIndex) wait(ref rowRef) (domain.Wait, error) {
	return record[domain.Wait](s, "waits", 4, ref)
}

func sortedIDs[V any](m map[domain.ID]V) []domain.ID {
	ids := make([]domain.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// each reads the entries of m in ID order that keep accepts, with read.
func each[E, T any](m map[domain.ID]E, keep func(E) bool, read func(E) (T, error)) ([]T, error) {
	out := []T{}
	for _, id := range sortedIDs(m) {
		e := m[id]
		if keep != nil && !keep(e) {
			continue
		}
		v, err := read(e)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// snapshotTx reads a snapshotIndex as storage.Tx. It is only ever handed out
// through storage.ReadOnly, which refuses every write before it reaches the
// embedded nil Tx.
type snapshotTx struct {
	storage.Tx
	s *snapshotIndex
}

// events reads, in sequence order, up to limit (no limit at 0 or below) of
// the entries in list past after that keep accepts.
func (t snapshotTx) events(retired bool, after uint64, keep func(eventEntry) bool, limit int) ([]domain.AcceptedEvent, error) {
	list := t.s.events
	if retired {
		list = t.s.tombstones
	}
	i := sort.Search(len(list), func(i int) bool { return list[i].seq > after })
	out := []domain.AcceptedEvent{}
	for _, e := range list[i:] {
		if limit > 0 && len(out) >= limit {
			break
		}
		if keep != nil && !keep(e) {
			continue
		}
		a, err := t.s.event(retired, e.rowRef)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (t snapshotTx) eventAt(at eventAt) (domain.AcceptedEvent, error) {
	list := t.s.events
	if at.retired {
		list = t.s.tombstones
	}
	return t.s.event(at.retired, list[at.i].rowRef)
}

func (t snapshotTx) Event(id domain.ID) (domain.AcceptedEvent, error) {
	at, ok := t.s.eventByID[id]
	if !ok {
		return domain.AcceptedEvent{}, storage.ErrNotFound
	}
	return t.eventAt(at)
}
func (t snapshotTx) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	at, ok := t.s.eventByDelivery[[2]string{source, deliveryID}]
	if !ok {
		return domain.AcceptedEvent{}, storage.ErrNotFound
	}
	return t.eventAt(at)
}
func (t snapshotTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, nil, limit)
}
func (t snapshotTx) Tombstones(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(true, after, nil, limit)
}
func (t snapshotTx) UnroutedEvents(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool { return !e.routed }, limit)
}
func (t snapshotTx) UnroutedInput(target storage.InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool {
		if e.routed || before != 0 && e.seq >= before {
			return false
		}
		if target.Work != "" && domain.ID(e.work) == target.Work {
			return true
		}
		if x, ok := t.s.executions[domain.ID(e.exec)]; target.Work != "" && e.exec != "" && ok && x.work == target.Work {
			return true
		}
		return e.key != nil && slices.Contains(target.Keys, *e.key)
	}, 0)
}
func (t snapshotTx) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	return t.events(false, 0, func(e eventEntry) bool { return !e.routed && slices.Contains(types, e.typ) }, 0)
}
func (t snapshotTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool {
		return work != "" && (domain.ID(e.work) == work || domain.ID(e.routedWork) == work)
	}, limit)
}
func (t snapshotTx) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool { return slices.Contains(scopes, domain.ID(e.scope)) }, limit)
}
func (t snapshotTx) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool {
		return e.typ == eventType && (scopes == nil || slices.Contains(scopes, domain.ID(e.scope)))
	}, limit)
}
func (t snapshotTx) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(false, after, func(e eventEntry) bool { return e.key != nil && *e.key == key }, limit)
}
func (t snapshotTx) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	found, err := t.events(false, q.After, func(e eventEntry) bool {
		return (q.Key == "" || e.key != nil && storage.UnderKey(e.key.ExternalID, q.Key)) &&
			(q.WorkID == "" || domain.ID(e.work) == q.WorkID || domain.ID(e.routedWork) == q.WorkID) &&
			(q.Type == "" || e.typ == q.Type)
	}, 0)
	return storage.SelectEvents(found, q), err
}
func (t snapshotTx) LatestSequence() (uint64, error) { return t.s.sequence, nil }
func (t snapshotTx) Work(id domain.ID) (domain.Work, error) {
	w, ok := t.s.works[id]
	if !ok {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.s.work(w.rowRef)
}

// WorkByCorrelation reads the correlations table, which the scan holds to
// the Work's keys.
func (t snapshotTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	id, ok := t.s.correlations[k]
	if !ok {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.Work(id)
}
func (t snapshotTx) ListWorks() ([]domain.Work, error) {
	return each(t.s.works, nil, func(w workEntry) (domain.Work, error) { return t.s.work(w.rowRef) })
}
func (t snapshotTx) LiveWorks() ([]domain.Work, error) {
	works, err := t.ListWorks()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(works, func(w domain.Work) bool { return w.State.Terminal() }), nil
}
func (t snapshotTx) selectWorks(q storage.WorkQuery) ([]domain.Work, storage.WorkFacets, error) {
	works, err := t.ListWorks()
	if err != nil {
		return nil, storage.WorkFacets{}, err
	}
	p, f := storage.SelectWorks(works, q)
	return p, f, nil
}
func (t snapshotTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	if !q.Order.Valid() {
		return nil, storage.ErrInvalid
	}
	p, _, err := t.selectWorks(q)
	return p, err
}
func (t snapshotTx) CountWorks(q storage.WorkQuery) (int, error) {
	_, f, err := t.selectWorks(q)
	return f.Count, err
}
func (t snapshotTx) WorkFacets(q storage.WorkQuery) (storage.WorkFacets, error) {
	_, f, err := t.selectWorks(q)
	return f, err
}
func (t snapshotTx) Execution(id domain.ID) (domain.Execution, error) {
	x, ok := t.s.executions[id]
	if !ok {
		return domain.Execution{}, storage.ErrNotFound
	}
	return t.s.execution(x.rowRef)
}
func (t snapshotTx) executions(keep func(executionEntry) bool) ([]domain.Execution, error) {
	return each(t.s.executions, keep, func(x executionEntry) (domain.Execution, error) { return t.s.execution(x.rowRef) })
}
func (t snapshotTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	return t.executions(func(x executionEntry) bool { return work == "" || x.work == work })
}
func (t snapshotTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	return storage.ScanExecutions(t, q)
}
func (t snapshotTx) LiveExecutions() ([]domain.Execution, error) {
	return t.executions(func(x executionEntry) bool { return x.active })
}

// ReferencedArtifacts and ArtifactHolders read execution_artifacts, which
// the scan holds to the attempts' records, as the server does.
func (t snapshotTx) ReferencedArtifacts(ids []string) ([]string, error) {
	if err := storage.ValidReferenceQuery(ids); err != nil {
		return nil, err
	}
	out := []string{}
	for _, id := range ids {
		if len(t.s.holders[id]) > 0 && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}
func (t snapshotTx) ArtifactHolders(id string) ([]domain.ID, error) {
	if id == "" {
		return nil, storage.ErrInvalid
	}
	return append([]domain.ID{}, t.s.holders[id]...), nil
}
func (t snapshotTx) Timer(id domain.ID) (domain.Timer, error) {
	ref, ok := t.s.timers[id]
	if !ok {
		return domain.Timer{}, storage.ErrNotFound
	}
	return record[domain.Timer](t.s, "timers", 1, ref)
}
func (t snapshotTx) ListTimers() ([]domain.Timer, error) {
	return each(t.s.timers, nil, func(ref rowRef) (domain.Timer, error) { return record[domain.Timer](t.s, "timers", 1, ref) })
}
func (t snapshotTx) Wait(id domain.ID) (domain.Wait, error) {
	w, ok := t.s.waits[id]
	if !ok {
		return domain.Wait{}, storage.ErrNotFound
	}
	return t.s.wait(w.rowRef)
}
func (t snapshotTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	return each(t.s.waits, func(w waitEntry) bool { return work == "" || w.work == work },
		func(w waitEntry) (domain.Wait, error) { return t.s.wait(w.rowRef) })
}
func (t snapshotTx) ActiveWaits() ([]domain.Wait, error) {
	return each(t.s.waits, func(w waitEntry) bool { return w.active },
		func(w waitEntry) (domain.Wait, error) { return t.s.wait(w.rowRef) })
}
func (t snapshotTx) Scope(id domain.ID) (domain.Scope, error) {
	sc, ok := t.s.scopes[id]
	if !ok {
		return domain.Scope{}, storage.ErrNotFound
	}
	return record[domain.Scope](t.s, "scopes", 2, sc.rowRef)
}
func (t snapshotTx) ListScopes() ([]domain.Scope, error) {
	return each(t.s.scopes, nil, func(sc scopeEntry) (domain.Scope, error) { return record[domain.Scope](t.s, "scopes", 2, sc.rowRef) })
}
func (t snapshotTx) value(ref rowRef) ([]byte, error) {
	r, err := t.s.row("kv", ref)
	if err != nil {
		return nil, err
	}
	return r[2].([]byte), nil
}
func (t snapshotTx) Get(ns, key string) ([]byte, error) {
	if !kvOK(ns, key) {
		return nil, storage.ErrInvalid
	}
	ref, ok := t.s.kv[ns][key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return t.value(ref)
}
func (t snapshotTx) List(ns, prefix string) ([]storage.Entry, error) {
	if ns == "" {
		return nil, storage.ErrInvalid
	}
	keys := []string{}
	for k := range t.s.kv[ns] {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := make([]storage.Entry, 0, len(keys))
	for _, k := range keys {
		v, err := t.value(t.s.kv[ns][k])
		if err != nil {
			return nil, err
		}
		out = append(out, storage.Entry{Key: k, Value: v})
	}
	return out, nil
}
func (t snapshotTx) AuditRecords(after uint64, limit int) ([]domain.AuditRecord, error) {
	i := sort.Search(len(t.s.audit), func(i int) bool { return t.s.audit[i].seq > after })
	out := []domain.AuditRecord{}
	for _, e := range t.s.audit[i:] {
		if limit > 0 && len(out) >= limit {
			break
		}
		r, err := record[domain.AuditRecord](t.s, "audit", 1, e.rowRef)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
