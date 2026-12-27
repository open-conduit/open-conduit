package postgres

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"os"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// snapshotIndex is what ReadSnapshot reads a verified snapshot through,
// without a server: a restore checks a bundle with it before it writes to a
// database it couldn't take back, and a daemon reads each backup it makes
// back through it, beside everything else it runs. So what it holds has to
// stay small however long the installation has been used.
//
// Rows are read from the file, through each table's own order in it
// (snapshotTable). What is held for each row is only what a check across
// rows needs and that order can't give: for an Event, a hash of its ID and
// one of its delivery (eventKeys), and the keys that Works, attempts, waits
// and scopes name each other by, of which there are few beside the Events.
// A read by anything but a primary key reads the whole table.
type snapshotIndex struct {
	now    time.Time
	tables map[string]*snapshotTable

	sequence   uint64
	byID       eventKeys
	byDelivery eventKeys
	scopes     map[domain.ID]domain.ID // each one's parent
	works      map[domain.ID]workEntry
	executions map[domain.ID]executionEntry
	waits      map[domain.ID]waitEntry
	// instance is what a dump reads besides what a Tx does.
	instance struct {
		owner string
		epoch uint64
	}
}

type workEntry struct {
	scope, parent domain.ID
}

type executionEntry struct {
	work    domain.ID
	attempt int64
	active  bool
}

type waitEntry struct {
	work, execution domain.ID
	active          bool
}

// eventKeys finds Events, live and retired, by a value that isn't their
// sequence: a hash of the value and the sequence, in that order once sorted.
// Values that share a hash are told apart by reading the Events.
type eventKeys []eventKey

type eventKey struct{ hash, seq uint64 }

var snapshotSeed = maphash.MakeSeed()

// hashEventKey is a seam: a test makes every value share a hash.
var hashEventKey = func(source, id string) uint64 {
	return maphash.Comparable(snapshotSeed, [2]string{source, id})
}

func (k eventKeys) sort() {
	slices.SortFunc(k, func(a, b eventKey) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.seq, b.seq))
	})
}

// at is the entries with a hash.
func (k eventKeys) at(hash uint64) eventKeys {
	i, _ := slices.BinarySearchFunc(k, hash, func(e eventKey, hash uint64) int { return cmp.Compare(e.hash, hash) })
	n := i
	for n < len(k) && k[n].hash == hash {
		n++
	}
	return k[i:n]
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

// indexSnapshot verifies the snapshot f holds as a stream, indexing it as it
// goes, refuses one newer than this binary writes, and checks what needs a
// set of keys. Nothing is read back through the index until the whole file has
// verified. f stays open: the index reads from it.
func indexSnapshot(f *os.File, now time.Time) (*snapshotIndex, error) {
	s := &snapshotIndex{
		now: now, tables: map[string]*snapshotTable{},
		scopes: map[domain.ID]domain.ID{}, works: map[domain.ID]workEntry{},
		executions: map[domain.ID]executionEntry{}, waits: map[domain.ID]waitEntry{},
	}
	for i := range snapshotTables {
		s.tables[snapshotTables[i].name] = newSnapshotTable(f, &snapshotTables[i])
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil, err
	}
	live := 0
	versions, err := scanDump(f, func(t *tableSpec, r dumpRow, record any, line rowLine) error {
		s.tables[t.name].add(r, line)
		switch t.name {
		case "event_sequence":
			s.sequence = uint64(r[1].(int64))
		case "scopes":
			s.scopes[domain.ID(str(r[0]))] = domain.ID(str(r[1]))
		case "works":
			s.works[domain.ID(str(r[0]))] = workEntry{scope: domain.ID(str(r[1])), parent: domain.ID(str(r[2]))}
		case "events", "event_tombstones":
			a := record.(domain.AcceptedEvent)
			if !a.Retired {
				live++
			}
			s.byID = append(s.byID, eventKey{hashEventKey("", string(a.Event.ID)), a.Sequence})
			s.byDelivery = append(s.byDelivery, eventKey{hashEventKey(a.Event.Source, a.Event.DeliveryID), a.Sequence})
		case "executions":
			s.executions[domain.ID(str(r[0]))] = executionEntry{work: domain.ID(str(r[1])), attempt: r[2].(int64), active: r[3].(bool)}
		case "waits":
			s.waits[domain.ID(str(r[0]))] = waitEntry{work: domain.ID(str(r[1])), execution: domain.ID(str(r[2])), active: r[3].(bool)}
		case "instance_lease":
			s.instance.owner, s.instance.epoch = str(r[1]), uint64(r[2].(int64))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := refuseNewer(versions); err != nil {
		return nil, err
	}
	for _, t := range s.tables {
		t.seal()
	}
	if err := s.checkEvents(live); err != nil {
		return nil, err
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	return s, nil
}

// checkEvents sorts the Events' keys, and checks that each sequence and each
// ID is one Event's, live or retired, and that no two live Events, and no two
// retired, have the same delivery. The first live of the keys are live
// Events', and both parts are in the file's order: by sequence.
func (s *snapshotIndex) checkEvents(live int) error {
	retired := s.byID[live:]
	for _, e := range s.byID[:live] {
		for len(retired) > 0 && retired[0].seq < e.seq {
			retired = retired[1:]
		}
		if len(retired) > 0 && retired[0].seq == e.seq {
			return badSnapshot("sequence %d is both live and retired", e.seq)
		}
	}
	s.byID.sort()
	s.byDelivery.sort()
	if err := s.byID.unique(s, func(a domain.AcceptedEvent) (any, error) {
		return a.Event.ID, badSnapshot("Event %s is there twice, or both live and retired", a.Event.ID)
	}); err != nil {
		return err
	}
	type delivery struct {
		source, id string
		retired    bool
	}
	return s.byDelivery.unique(s, func(a domain.AcceptedEvent) (any, error) {
		d := delivery{a.Event.Source, a.Event.DeliveryID, a.Retired}
		return d, badSnapshot("two Events have delivery %v", [2]string{d.source, d.id})
	})
}

// unique checks that no two Events have the value of answers with, by reading
// those whose hashes are the same. of also gives the error for two that do.
func (k eventKeys) unique(s *snapshotIndex, of func(domain.AcceptedEvent) (any, error)) error {
	for len(k) > 0 {
		same := 1
		for same < len(k) && k[same].hash == k[0].hash {
			same++
		}
		if same > 1 {
			seen := map[any]bool{}
			for _, e := range k[:same] {
				a, err := s.event(e.seq)
				if err != nil {
					return err
				}
				v, twice := of(a)
				if seen[v] {
					return twice
				}
				seen[v] = true
			}
		}
		k = k[same:]
	}
	return nil
}

// check holds the index to what the server enforces on live state and a
// restore and the scan couldn't check as it went: foreign keys, one attempt
// per number and one live attempt per Work, and each timer's version.
func (s *snapshotIndex) check() error {
	bad := badSnapshot
	for id, parent := range s.scopes {
		if _, ok := s.scopes[parent]; parent != "" && !ok {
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
	for row, err := range s.tables["timers"].from() {
		if err != nil {
			return err
		}
		tm, err := decodeRecord[domain.Timer]("timers", row[1])
		if err != nil {
			return err
		}
		version, err := s.tables["timer_versions"].find(string(tm.ID))
		if err != nil {
			return err
		}
		if version == nil || version[1].(int64) != int64(tm.Revision) {
			return bad("timer %s has no matching version", tm.ID)
		}
	}
	return nil
}

// recordOf reads the record in column col of the row of table whose primary
// key is key.
func recordOf[T any](s *snapshotIndex, table string, col int, key any) (T, error) {
	var zero T
	row, err := s.tables[table].find(key)
	if err != nil {
		return zero, err
	}
	if row == nil {
		return zero, storage.ErrNotFound
	}
	return decodeRecord[T](table, row[col])
}

// event reads the Event with a sequence, live or retired.
func (s *snapshotIndex) event(seq uint64) (domain.AcceptedEvent, error) {
	a, err := recordOf[domain.AcceptedEvent](s, "events", 12, int64(seq))
	if errors.Is(err, storage.ErrNotFound) {
		return recordOf[domain.AcceptedEvent](s, "event_tombstones", 4, int64(seq))
	}
	return a, err
}

// execution reads an attempt as Restore publishes it: its lease loses its
// owner and expiry and keeps its epoch, as fenceExecutions does in a
// database. (The tenure Restore ends is no record a Tx reads.)
func (s *snapshotIndex) execution(id domain.ID) (domain.Execution, error) {
	x, err := recordOf[domain.Execution](s, "executions", 4, string(id))
	if err != nil || x.Lease.Owner == "" && x.Lease.ExpiresAt.IsZero() {
		return x, err
	}
	x.Lease.Owner = ""
	x.Lease.ExpiresAt = time.Time{}
	x.Revision++
	x.UpdatedAt = s.now
	return x, nil
}

func (s *snapshotIndex) work(id domain.ID) (domain.Work, error) {
	return recordOf[domain.Work](s, "works", 9, string(id))
}

func (s *snapshotIndex) wait(id domain.ID) (domain.Wait, error) {
	return recordOf[domain.Wait](s, "waits", 4, string(id))
}

func (s *snapshotIndex) scope(id domain.ID) (domain.Scope, error) {
	return recordOf[domain.Scope](s, "scopes", 2, string(id))
}

func (s *snapshotIndex) timer(id domain.ID) (domain.Timer, error) {
	return recordOf[domain.Timer](s, "timers", 1, string(id))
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
func each[E, T any](m map[domain.ID]E, keep func(E) bool, read func(domain.ID) (T, error)) ([]T, error) {
	out := []T{}
	for _, id := range sortedIDs(m) {
		if keep != nil && !keep(m[id]) {
			continue
		}
		v, err := read(id)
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

// past reads the records in column col of the rows of table, whose primary
// key is a sequence, past after that keep accepts, up to limit (no limit at 0
// or below).
func past[T any](s *snapshotIndex, table string, col int, after uint64, keep func(T) bool, limit int) ([]T, error) {
	out := []T{}
	if after >= math.MaxInt64 {
		return out, nil
	}
	for row, err := range s.tables[table].from(int64(after) + 1) {
		if err != nil {
			return nil, err
		}
		v, err := decodeRecord[T](table, row[col])
		if err != nil {
			return nil, err
		}
		if keep != nil && !keep(v) {
			continue
		}
		if out = append(out, v); limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (t snapshotTx) events(after uint64, keep func(domain.AcceptedEvent) bool, limit int) ([]domain.AcceptedEvent, error) {
	return past(t.s, "events", 12, after, keep, limit)
}

func (t snapshotTx) Event(id domain.ID) (domain.AcceptedEvent, error) {
	for _, k := range t.s.byID.at(hashEventKey("", string(id))) {
		if a, err := t.s.event(k.seq); err != nil || a.Event.ID == id {
			return a, err
		}
	}
	return domain.AcceptedEvent{}, storage.ErrNotFound
}

// EventByDelivery is the live Event of a delivery, or, when there is none, the
// retired one.
func (t snapshotTx) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	found, err := domain.AcceptedEvent{}, storage.ErrNotFound
	for _, k := range t.s.byDelivery.at(hashEventKey(source, deliveryID)) {
		a, failed := t.s.event(k.seq)
		if failed != nil {
			return a, failed
		}
		if a.Event.Source != source || a.Event.DeliveryID != deliveryID {
			continue
		}
		if found, err = a, nil; !a.Retired {
			break
		}
	}
	return found, err
}
func (t snapshotTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, nil, limit)
}
func (t snapshotTx) Tombstones(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return past[domain.AcceptedEvent](t.s, "event_tombstones", 4, after, nil, limit)
}
func (t snapshotTx) UnroutedEvents(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool { return !a.Routed }, limit)
}
func (t snapshotTx) UnroutedInput(target storage.InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool {
		e := a.Event
		if a.Routed || before != 0 && a.Sequence >= before {
			return false
		}
		if target.Work != "" && e.WorkID == target.Work {
			return true
		}
		if x, ok := t.s.executions[e.ExecutionID]; target.Work != "" && e.ExecutionID != "" && ok && x.work == target.Work {
			return true
		}
		return e.CorrelationKey != nil && slices.Contains(target.Keys, *e.CorrelationKey)
	}, 0)
}
func (t snapshotTx) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	return t.events(0, func(a domain.AcceptedEvent) bool { return !a.Routed && slices.Contains(types, a.Event.Type) }, 0)
}
func (t snapshotTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool {
		return work != "" && (a.Event.WorkID == work || a.RoutedWorkID == work)
	}, limit)
}
func (t snapshotTx) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool { return slices.Contains(scopes, a.ScopeID) }, limit)
}
func (t snapshotTx) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool {
		return a.Event.Type == eventType && (scopes == nil || slices.Contains(scopes, a.ScopeID))
	}, limit)
}
func (t snapshotTx) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return t.events(after, func(a domain.AcceptedEvent) bool {
		return a.Event.CorrelationKey != nil && *a.Event.CorrelationKey == key
	}, limit)
}
func (t snapshotTx) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	found, err := t.events(q.After, func(a domain.AcceptedEvent) bool {
		e := a.Event
		return (q.Key == "" || e.CorrelationKey != nil && storage.UnderKey(e.CorrelationKey.ExternalID, q.Key)) &&
			(q.WorkID == "" || e.WorkID == q.WorkID || a.RoutedWorkID == q.WorkID) &&
			(q.Type == "" || e.Type == q.Type)
	}, 0)
	return storage.SelectEvents(found, q), err
}
func (t snapshotTx) LatestSequence() (uint64, error)        { return t.s.sequence, nil }
func (t snapshotTx) Work(id domain.ID) (domain.Work, error) { return t.s.work(id) }

// WorkByCorrelation reads the correlations table, which the scan holds to
// the Work's keys.
func (t snapshotTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	row, err := t.s.tables["correlations"].find(k.Source, k.ExternalID)
	if err != nil {
		return domain.Work{}, err
	}
	if row == nil {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.Work(domain.ID(str(row[2])))
}
func (t snapshotTx) ListWorks() ([]domain.Work, error) { return each(t.s.works, nil, t.s.work) }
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
func (t snapshotTx) Execution(id domain.ID) (domain.Execution, error) { return t.s.execution(id) }
func (t snapshotTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	return each(t.s.executions, func(x executionEntry) bool { return work == "" || x.work == work }, t.s.execution)
}
func (t snapshotTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	return storage.ScanExecutions(t, q)
}
func (t snapshotTx) LiveExecutions() ([]domain.Execution, error) {
	return each(t.s.executions, func(x executionEntry) bool { return x.active }, t.s.execution)
}

// ReferencedArtifacts and ArtifactHolders read execution_artifacts, which
// the scan holds to the attempts' records, as the server does.
func (t snapshotTx) ReferencedArtifacts(ids []string) ([]string, error) {
	if err := storage.ValidReferenceQuery(ids); err != nil {
		return nil, err
	}
	out := []string{}
	for _, id := range ids {
		row, err := t.s.tables["execution_artifacts"].find(id)
		if err != nil {
			return nil, err
		}
		if row != nil && !slices.Contains(out, id) {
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
	out := []domain.ID{}
	for row, err := range t.s.tables["execution_artifacts"].under(id) {
		if err != nil {
			return nil, err
		}
		out = append(out, domain.ID(str(row[1])))
	}
	return out, nil
}
func (t snapshotTx) Timer(id domain.ID) (domain.Timer, error) { return t.s.timer(id) }
func (t snapshotTx) ListTimers() ([]domain.Timer, error) {
	out := []domain.Timer{}
	for row, err := range t.s.tables["timers"].from() {
		if err != nil {
			return nil, err
		}
		tm, err := decodeRecord[domain.Timer]("timers", row[1])
		if err != nil {
			return nil, err
		}
		out = append(out, tm)
	}
	return out, nil
}
func (t snapshotTx) Wait(id domain.ID) (domain.Wait, error) { return t.s.wait(id) }
func (t snapshotTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	return each(t.s.waits, func(w waitEntry) bool { return work == "" || w.work == work }, t.s.wait)
}
func (t snapshotTx) ActiveWaits() ([]domain.Wait, error) {
	return each(t.s.waits, func(w waitEntry) bool { return w.active }, t.s.wait)
}
func (t snapshotTx) Scope(id domain.ID) (domain.Scope, error) { return t.s.scope(id) }
func (t snapshotTx) ListScopes() ([]domain.Scope, error)      { return each(t.s.scopes, nil, t.s.scope) }

// value is a KV row's value, which is the caller's to keep.
func value(row dumpRow) []byte { return append([]byte{}, row[2].([]byte)...) }

func (t snapshotTx) Get(ns, key string) ([]byte, error) {
	if !kvOK(ns, key) {
		return nil, storage.ErrInvalid
	}
	row, err := t.s.tables["kv"].find(ns, []byte(key))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, storage.ErrNotFound
	}
	return value(row), nil
}
func (t snapshotTx) List(ns, prefix string) ([]storage.Entry, error) {
	if ns == "" {
		return nil, storage.ErrInvalid
	}
	out := []storage.Entry{}
	for row, err := range t.s.tables["kv"].from(ns, []byte(prefix)) {
		if err != nil {
			return nil, err
		}
		if str(row[0]) != ns || !bytes.HasPrefix(row[1].([]byte), []byte(prefix)) {
			break
		}
		out = append(out, storage.Entry{Key: string(row[1].([]byte)), Value: value(row)})
	}
	return out, nil
}
func (t snapshotTx) AuditRecords(after uint64, limit int) ([]domain.AuditRecord, error) {
	return past[domain.AuditRecord](t.s, "audit", 1, after, nil, limit)
}
