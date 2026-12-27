package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// The conversion suite proves a pair of backends convert state (#948): the
// source's storage.Dumper reads a snapshot, the target's storage.Importer
// publishes it, and the target then reads as the source's own restore of the
// same snapshot does. Revisions, timestamps, sequences with their gaps,
// tombstones, audit hashes, timer versions and every KV namespace carry
// across; every Execution lease is fenced and no instance tenure is live;
// the target refuses existing state, a stream out of order, and leaves
// nothing behind when an import fails.
//
// Run it over every pair a host may convert between, a backend to itself
// included: a pair passes only when each side keeps what the other wrote.

// ConversionSide is one backend of a conversion and how to name its state.
type ConversionSide struct {
	Backend storage.Backend
	// Location names fresh, absent state for the backend, using dir (a
	// private temporary directory) for any files.
	Location func(t *testing.T, dir string) string
}

// ConversionHarness converts from Source to Target. Source must be a
// storage.Dumper and Target both a storage.Dumper and a storage.Importer:
// the suite dumps what the target imported to compare it with what the
// source dumped.
type ConversionHarness struct {
	Source, Target ConversionSide
}

// ConversionCase is one conversion guarantee.
type ConversionCase struct {
	Name  string
	Check func(*testing.T, ConversionHarness) error
}

// ConversionCases are the cases a pair of backends must pass.
func ConversionCases() []ConversionCase {
	return []ConversionCase{
		{"every_storage_case_converts_as_it_restores", convertsStorageCases},
		{"converted_state_reads_and_dumps_as_the_source", convertsAllocated},
		{"converted_state_allocates_above_the_source", allocatesAbove},
		{"import_refuses_existing_state", importRefusesExisting},
		{"failed_import_leaves_nothing", importFailsWhole},
		{"import_refuses_a_dump_out_of_order", importRefusesDisorder},
		{"import_refuses_text_it_cannot_store_before_writing", importRefusesText},
	}
}

// RunConversion runs every conversion case against h.
func RunConversion(t *testing.T, h ConversionHarness) {
	t.Helper()
	for _, c := range ConversionCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(t, h); err != nil {
				t.Fatal(err)
			}
		})
	}
}

var conversionNow = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func (h ConversionHarness) sides() (storage.Dumper, storage.Importer, storage.Dumper, error) {
	source, ok := h.Source.Backend.(storage.Dumper)
	if !ok {
		return nil, nil, nil, errors.New("the source backend is not a storage.Dumper")
	}
	target, ok := h.Target.Backend.(storage.Importer)
	if !ok {
		return nil, nil, nil, errors.New("the target backend is not a storage.Importer")
	}
	again, ok := h.Target.Backend.(storage.Dumper)
	if !ok {
		return nil, nil, nil, errors.New("the target backend is not a storage.Dumper, so what it imported can't be compared")
	}
	return source, target, again, nil
}

// dumpOf is the source's dump of snapshot, as a storage.Dump.
func dumpOf(d storage.Dumper, snapshot string) storage.Dump {
	return func(emit func(storage.Record) error) error {
		return d.Dump(context.Background(), snapshot, conversionNow, emit)
	}
}

// collect reads a dump whole, checking its order as it goes.
func collect(dump storage.Dump) ([]storage.Record, error) {
	var out []storage.Record
	var check storage.DumpChecker
	err := dump(func(r storage.Record) error {
		if err := check.Check(r); err != nil {
			return err
		}
		out = append(out, r)
		return nil
	})
	if err == nil {
		err = check.Done()
	}
	return out, err
}

// snapshotOf snapshots open state into a fresh file.
func snapshotOf(t *testing.T, db storage.Database) (string, error) {
	path := filepath.Join(t.TempDir(), "snapshot")
	if err := db.Snapshot(context.Background(), path, nil); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	return path, nil
}

// converted is one conversion of a snapshot, beside the source's own
// restore of it.
type converted struct {
	// restored is the source's restore of the snapshot, and imported the
	// target's import of its dump, both open.
	restored, imported storage.Database
	// want is the restore's dump, got the import's.
	want, got []storage.Record
}

func (c converted) Close() error {
	var errs []error
	if c.restored != nil {
		errs = append(errs, c.restored.Close())
	}
	if c.imported != nil {
		errs = append(errs, c.imported.Close())
	}
	return errors.Join(errs...)
}

// convert snapshots db, restores the snapshot with the source and imports
// its dump into the target, then dumps both.
func convert(t *testing.T, h ConversionHarness, db storage.Database) (converted, error) {
	var c converted
	ctx := context.Background()
	source, target, again, err := h.sides()
	if err != nil {
		return c, err
	}
	snapshot, err := snapshotOf(t, db)
	if err != nil {
		return c, err
	}
	restoredAt := h.Source.Location(t, t.TempDir())
	if err := h.Source.Backend.Restore(ctx, snapshot, restoredAt, conversionNow); err != nil {
		return c, fmt.Errorf("source restore: %w", err)
	}
	importedAt := h.Target.Location(t, t.TempDir())
	if err := target.Import(ctx, importedAt, conversionNow, dumpOf(source, snapshot)); err != nil {
		return c, fmt.Errorf("import: %w", err)
	}
	restored, err := h.Source.Backend.Open(ctx, restoredAt)
	if err != nil {
		return c, fmt.Errorf("open the source's restore: %w", err)
	}
	c.restored = restored
	imported, err := h.Target.Backend.Open(ctx, importedAt)
	if err != nil {
		return c, errors.Join(fmt.Errorf("open the import: %w", err), c.Close())
	}
	c.imported = imported
	for _, side := range []struct {
		db     storage.Database
		dumper storage.Dumper
		into   *[]storage.Record
		name   string
	}{{c.restored, source, &c.want, "the source's restore"}, {c.imported, again, &c.got, "the import"}} {
		path, err := snapshotOf(t, side.db)
		if err != nil {
			return c, errors.Join(fmt.Errorf("%s: %w", side.name, err), c.Close())
		}
		if *side.into, err = collect(dumpOf(side.dumper, path)); err != nil {
			return c, errors.Join(fmt.Errorf("dump %s: %w", side.name, err), c.Close())
		}
	}
	return c, nil
}

// compare holds the import to the source's restore: the same dump, record
// for record, and the same answer to every read.
func (c converted) compare() error {
	if err := sameRecords(c.want, c.got); err != nil {
		return err
	}
	var namespaces []string
	for _, r := range c.want {
		if r.KV != nil && (len(namespaces) == 0 || namespaces[len(namespaces)-1] != r.KV.Namespace) {
			namespaces = append(namespaces, r.KV.Namespace)
		}
	}
	var want, got string
	if err := c.restored.View(context.Background(), func(tx storage.Tx) (err error) { want, err = everyRead(tx, namespaces); return err }); err != nil {
		return fmt.Errorf("read the source's restore: %w", err)
	}
	if err := c.imported.View(context.Background(), func(tx storage.Tx) (err error) { got, err = everyRead(tx, namespaces); return err }); err != nil {
		return fmt.Errorf("read the import: %w", err)
	}
	if want != got {
		return fmt.Errorf("the import reads differently from the source's restore:\nrestore: %s\nimport: %s", want, got)
	}
	return nil
}

func sameRecords(want, got []storage.Record) error {
	for i := range max(len(want), len(got)) {
		var w, g []byte
		if i < len(want) {
			w, _ = json.Marshal(want[i])
		}
		if i < len(got) {
			g, _ = json.Marshal(got[i])
		}
		if string(w) != string(g) {
			return fmt.Errorf("dumped again, the import differs from the source's restore at record %d:\nrestore: %s\nimport: %s", i+1, w, g)
		}
	}
	return nil
}

// readError names err by the contract's sentinel, so two backends that
// word an error differently still compare.
func readError(err error) string {
	for _, s := range []error{storage.ErrNotFound, storage.ErrInvalid, storage.ErrConflict, storage.ErrReadOnly} {
		if errors.Is(err, s) {
			return "error: " + s.Error()
		}
	}
	return "error: " + err.Error()
}

// everyRead is every read the storage contract offers, over the Work,
// scopes, Event types and KV namespaces the state holds, as JSON.
func everyRead(tx storage.Tx, namespaces []string) (string, error) {
	out := map[string]any{}
	put := func(name string, v any, err error) {
		if err != nil {
			out[name] = readError(err)
			return
		}
		out[name] = v
	}
	works, err := tx.ListWorks()
	if err != nil {
		return "", err
	}
	scopes, err := tx.ListScopes()
	if err != nil {
		return "", err
	}
	events, err := tx.Events(0, 0)
	if err != nil {
		return "", err
	}
	tomb, err := tx.Tombstones(0, 0)
	if err != nil {
		return "", err
	}
	xs, err := tx.ListExecutions("")
	if err != nil {
		return "", err
	}
	put("works", works, nil)
	put("scopes", scopes, nil)
	put("events", events, nil)
	put("tombstones", tomb, nil)
	put("executions", xs, nil)
	v, err := tx.LiveWorks()
	put("live_works", v, err)
	un, err := tx.UnroutedEvents(0, 0)
	put("unrouted", un, err)
	seq, err := tx.LatestSequence()
	put("sequence", seq, err)
	live, err := tx.LiveExecutions()
	put("live_executions", live, err)
	timers, err := tx.ListTimers()
	put("timers", timers, err)
	waits, err := tx.ListWaits("")
	put("waits", waits, err)
	active, err := tx.ActiveWaits()
	put("active_waits", active, err)
	audit, err := tx.AuditRecords(0, 0)
	put("audit", audit, err)
	for _, tm := range timers {
		got, err := tx.Timer(tm.ID)
		put("timer/"+string(tm.ID), got, err)
	}
	for _, w := range waits {
		got, err := tx.Wait(w.ID)
		put("wait/"+string(w.ID), got, err)
	}
	var ids []string
	for _, x := range xs {
		got, err := tx.Execution(x.ID)
		put("execution/"+string(x.ID), got, err)
		for _, r := range x.AllArtifacts() {
			ids = append(ids, r.ID)
			h, err := tx.ArtifactHolders(r.ID)
			put("holders/"+r.ID, h, err)
		}
	}
	if len(ids) > 0 && len(ids) <= storage.MaxReferenceQuery {
		r, err := tx.ReferencedArtifacts(ids)
		put("referenced", r, err)
	}
	for _, s := range scopes {
		got, err := tx.Scope(s.ID)
		put("scope/"+string(s.ID), got, err)
		e, err := tx.ScopeEvents([]domain.ID{s.ID}, 0, 0)
		put("scope_events/"+string(s.ID), e, err)
	}
	for _, w := range works {
		got, err := tx.Work(w.ID)
		put("work/"+string(w.ID), got, err)
		e, err := tx.WorkEvents(w.ID, 0, 0)
		put("work_events/"+string(w.ID), e, err)
		x, err := tx.ListExecutions(w.ID)
		put("work_executions/"+string(w.ID), x, err)
		ws, err := tx.ListWaits(w.ID)
		put("work_waits/"+string(w.ID), ws, err)
		in, err := tx.UnroutedInput(storage.InputTarget{Work: w.ID, Keys: w.CorrelationKeys}, 0, 0)
		put("input/"+string(w.ID), in, err)
		for _, k := range w.CorrelationKeys {
			c, err := tx.WorkByCorrelation(k)
			put("correlation/"+k.Source+"/"+k.ExternalID, c, err)
		}
		for _, order := range []storage.WorkOrder{storage.WorkCreated, storage.WorkCreatedDesc, storage.WorkUpdated, storage.WorkUpdatedDesc} {
			q := storage.WorkQuery{Order: order, States: []domain.WorkState{w.State}, ScopeID: w.ScopeID, Limit: 3}
			page, err := tx.QueryWorks(q)
			put(fmt.Sprintf("query/%s/%s", w.ID, order), page, err)
		}
	}
	for _, x := range xs {
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return "", err
		}
		byID, err := tx.QueryExecutions(storage.ExecutionQuery{Order: storage.ExecutionByID, ScopeID: w.ScopeID, Limit: 3})
		put(fmt.Sprintf("execution_query/%s/id", x.ID), byID, err)
		for _, order := range []storage.ExecutionOrder{storage.ExecutionCreated, storage.ExecutionCreatedDesc} {
			page, err := tx.QueryExecutions(storage.ExecutionQuery{Order: order, States: []domain.ExecutionState{x.State}, ScopeID: w.ScopeID, Limit: 3})
			put(fmt.Sprintf("execution_query/%s/%s", x.ID, order), page, err)
		}
	}
	all := storage.WorkQuery{}
	n, err := tx.CountWorks(all)
	put("count", n, err)
	f, err := tx.WorkFacets(all)
	put("facets", f, err)
	for _, e := range append(events, tomb...) {
		got, err := tx.Event(e.Event.ID)
		put("event/"+string(e.Event.ID), got, err)
		got, err = tx.EventByDelivery(e.Event.Source, e.Event.DeliveryID)
		put("delivery/"+string(e.Event.ID), got, err)
		typed, err := tx.TypeEvents(e.Event.Type, nil, 0, 0)
		put("type/"+e.Event.Type, typed, err)
		ofType, err := tx.UnroutedOfType([]string{e.Event.Type})
		put("unrouted_type/"+e.Event.Type, ofType, err)
	}
	for _, ns := range namespaces {
		l, err := tx.List(ns, "")
		put("kv/"+ns, l, err)
		for _, e := range l {
			g, err := tx.Get(ns, e.Key)
			put("kv/"+ns+"/"+e.Key, g, err)
		}
	}
	b, err := json.MarshalIndent(out, "", " ")
	return string(b), err
}

// openSource opens fresh source state.
func openSource(t *testing.T, h ConversionHarness) (storage.Database, error) {
	db, err := h.Source.Backend.Open(context.Background(), h.Source.Location(t, t.TempDir()))
	if err != nil {
		return nil, fmt.Errorf("open the source: %w", err)
	}
	return db, nil
}

// convertsStorageCases: whatever state each storage case leaves converts,
// and reads as the source's restore of it does.
func convertsStorageCases(t *testing.T, h ConversionHarness) error {
	for _, sc := range StorageCases() {
		err := func() error {
			db, err := openSource(t, h)
			if err != nil {
				return err
			}
			defer db.Close()
			// The case's own verdict is the storage suite's; here it only
			// leaves state behind.
			_ = sc.Check(db)
			c, err := convert(t, h, db)
			if err != nil {
				return err
			}
			defer c.Close()
			return c.compare()
		}()
		if err != nil {
			return fmt.Errorf("after %s: %w", sc.Name, err)
		}
	}
	return nil
}

// allocated is what the conversion seed leaves the source holding, to
// check the target keeps it.
type allocated struct {
	lease    domain.LeaseRef
	timer    domain.Revision
	instance uint64
	leaser   bool
	clock    *Clock
}

const (
	conversionNS     = "conversion.a"
	conversionOtherN = "conversion.b"
)

// allocate seeds db with everything a backend allocates beyond the records
// a Tx write names: Event sequences with gaps in the middle and at the top,
// tombstones, a deleted Timer's version, two KV namespaces, a chained audit
// ledger, a live Execution lease and, on a backend with one, a live
// instance tenure.
func allocate(db storage.Database) (allocated, error) {
	c := NewClock()
	a := allocated{clock: c}
	if err := seed(db, c); err != nil {
		return a, err
	}
	err := transact(db, c, func(tx storage.Tx) error {
		// Each child's ID sorts before its parent's, so only a dump that
		// puts parents first can be written a record at a time.
		if err := tx.PutScope(domain.Scope{ID: "z-parent", Name: "parent"}, 0); err != nil {
			return err
		}
		if err := tx.PutScope(domain.Scope{ID: "a-child", Name: "child", ParentID: "z-parent"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "z-parent", Kind: "test.objective", ScopeID: "a-child", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "a-child", Kind: "test.objective", ScopeID: "a-child", ParentID: "z-parent", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		for _, id := range []domain.ID{"e1", "e2", "e3", "e4"} {
			if _, _, err := tx.AcceptEvent(event(id, c.Now())); err != nil {
				return err
			}
		}
		for _, id := range []domain.ID{"e1", "e2", "e4"} {
			if err := tx.MarkRouted(id, "work", "routed"); err != nil {
				return err
			}
		}
		// e2 leaves a gap in the middle of the live log, e4 one at its top.
		for _, id := range []domain.ID{"e2", "e4"} {
			if err := tx.RetireEvent(id); err != nil {
				return err
			}
		}
		for ns, keys := range map[string][]string{conversionNS: {"k1", "k2"}, conversionOtherN: {"k"}} {
			for _, k := range keys {
				if err := tx.Put(ns, k, []byte(ns+"/"+k)); err != nil {
					return err
				}
			}
		}
		return tx.PutTimer(domain.Timer{ID: "gone", FireAt: c.Now().Add(time.Hour), Event: event("gone-fired", c.Now())}, 0)
	})
	if err != nil {
		return a, fmt.Errorf("seed: %w", err)
	}
	c.Advance(time.Second)
	if err := transact(db, c, func(tx storage.Tx) error {
		t, err := tx.Timer("gone")
		if err != nil {
			return err
		}
		if err := tx.PutTimer(domain.Timer{ID: "gone", FireAt: t.FireAt.Add(time.Hour), Event: event("gone-fired-later", c.Now())}, t.Revision); err != nil {
			return err
		}
		a.timer = t.Revision + 1
		if err := tx.DeleteTimer("gone", a.timer); err != nil {
			return err
		}
		return tx.PutTimer(domain.Timer{ID: "kept", FireAt: c.Now().Add(time.Hour), Event: event("kept-fired", c.Now())}, 0)
	}); err != nil {
		return a, fmt.Errorf("seed timers: %w", err)
	}
	for i, action := range []string{"POST /v1/a", "POST /v1/b", "POST /v1/c"} {
		c.Advance(time.Duration(i+1) * time.Millisecond)
		if err := transact(db, c, func(tx storage.Tx) error {
			_, err := tx.AppendAudit(domain.AuditRecord{Actor: "operator:a", Action: action, Outcome: domain.AuditOK, Detail: map[string]string{"n": action}})
			return err
		}); err != nil {
			return a, fmt.Errorf("seed audit: %w", err)
		}
	}
	ref, err := claim(db, c)
	if err != nil {
		return a, fmt.Errorf("claim: %w", err)
	}
	a.lease = ref
	if leaser, ok := db.(storage.InstanceLeaser); ok {
		got, err := leaser.AcquireInstance(context.Background(), "conversion-source", time.Hour)
		if err != nil {
			return a, fmt.Errorf("acquire the instance: %w", err)
		}
		a.instance, a.leaser = got.Epoch, true
	}
	return a, nil
}

// convertedAllocation converts state allocate seeded.
func convertedAllocation(t *testing.T, h ConversionHarness) (converted, allocated, error) {
	db, err := openSource(t, h)
	if err != nil {
		return converted{}, allocated{}, err
	}
	defer db.Close()
	a, err := allocate(db)
	if err != nil {
		return converted{}, a, err
	}
	c, err := convert(t, h, db)
	return c, a, err
}

// convertsAllocated: state holding everything a backend allocates reads,
// and dumps again, as the source's restore of it does.
func convertsAllocated(t *testing.T, h ConversionHarness) error {
	c, _, err := convertedAllocation(t, h)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.compare()
}

// allocatesAbove: what a backend allocates carries across, so the target
// goes on from it. The audit ledger chains to the same head, every KV
// namespace is there, the next Event's sequence is above every one the
// source allocated, a Timer made again under a deleted one's ID gets a
// higher revision, the live Execution lease is fenced, and the first
// instance acquires above the source's tenure.
func allocatesAbove(t *testing.T, h ConversionHarness) error {
	c, a, err := convertedAllocation(t, h)
	if err != nil {
		return err
	}
	defer c.Close()
	counters := *c.want[0].Counters
	var head domain.AuditRecord
	for _, r := range c.want {
		if r.Audit != nil {
			head = *r.Audit
		}
	}
	if head.Sequence == 0 {
		return errors.New("the source's dump holds no audit records")
	}
	namespaces := map[string]bool{}
	for _, r := range c.got {
		if r.KV != nil {
			namespaces[r.KV.Namespace] = true
		}
	}
	if !namespaces[conversionNS] || !namespaces[conversionOtherN] {
		return fmt.Errorf("the import holds KV namespaces %v; want %s and %s", namespaces, conversionNS, conversionOtherN)
	}
	target := c.imported
	clock := a.clock
	if err := storage.View(context.Background(), target, clock.Now(), func(tx storage.Tx) error {
		records, err := tx.AuditRecords(0, 0)
		if err != nil {
			return err
		}
		last, hash, err := domain.VerifyAuditChain(0, "", records)
		if err != nil {
			return fmt.Errorf("the imported audit ledger: %w", err)
		}
		if last != head.Sequence || hash != head.Hash {
			return fmt.Errorf("the imported audit ledger ends at %d %s; the source's at %d %s", last, hash, head.Sequence, head.Hash)
		}
		return nil
	}); err != nil {
		return err
	}
	clock.Advance(time.Second)
	if err := transact(target, clock, func(tx storage.Tx) error {
		accepted, added, err := tx.AcceptEvent(event("after-import", clock.Now()))
		if err != nil || !added {
			return fmt.Errorf("accept an Event after the import: added %t, %v", added, err)
		}
		if accepted.Sequence <= counters.Sequence {
			return fmt.Errorf("an Event accepted after the import got sequence %d; the source had allocated %d", accepted.Sequence, counters.Sequence)
		}
		if err := tx.PutTimer(domain.Timer{ID: "gone", FireAt: clock.Now().Add(time.Hour), Event: event("gone-again", clock.Now())}, 0); err != nil {
			return fmt.Errorf("make the deleted Timer again: %w", err)
		}
		again, err := tx.Timer("gone")
		if err != nil {
			return err
		}
		if again.Revision <= a.timer {
			return fmt.Errorf("a Timer made again after the import got revision %d; its ID had reached %d", again.Revision, a.timer)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := fenced(target, a.lease, clock); err != nil {
		return fmt.Errorf("the imported Execution lease: %w", err)
	}
	if a.leaser && counters.InstanceEpoch < a.instance {
		return fmt.Errorf("the source dumped instance epoch %d; its tenure had %d", counters.InstanceEpoch, a.instance)
	}
	if leaser, ok := target.(storage.InstanceLeaser); ok {
		got, err := leaser.AcquireInstance(context.Background(), "conversion-target", time.Hour)
		if err != nil {
			return fmt.Errorf("acquire the imported state's instance: %w", err)
		}
		if got.Epoch <= counters.InstanceEpoch {
			return fmt.Errorf("the first instance on the import got epoch %d; the source's tenure had %d", got.Epoch, counters.InstanceEpoch)
		}
	}
	return nil
}

// sourceDump is a snapshot of seeded source state and its dump.
func sourceDump(t *testing.T, h ConversionHarness) (storage.Dump, []storage.Record, error) {
	source, _, _, err := h.sides()
	if err != nil {
		return nil, nil, err
	}
	db, err := openSource(t, h)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	if _, err := allocate(db); err != nil {
		return nil, nil, err
	}
	snapshot, err := snapshotOf(t, db)
	if err != nil {
		return nil, nil, err
	}
	dump := dumpOf(source, snapshot)
	records, err := collect(dump)
	if err != nil {
		return nil, nil, fmt.Errorf("source dump: %w", err)
	}
	return dump, records, nil
}

func stream(records []storage.Record) storage.Dump {
	return func(emit func(storage.Record) error) error {
		for _, r := range records {
			if err := emit(r); err != nil {
				return err
			}
		}
		return nil
	}
}

// absent: nothing is at location.
func absent(h ConversionHarness, location string) error {
	present, err := h.Target.Backend.Present(context.Background(), location)
	if err != nil {
		return err
	}
	if present {
		return errors.New("the refused import left state at the destination")
	}
	return nil
}

// importRefusesExisting: an import never lands on state that is already
// there, and leaves it as it was.
func importRefusesExisting(t *testing.T, h ConversionHarness) error {
	_, target, _, err := h.sides()
	if err != nil {
		return err
	}
	dump, _, err := sourceDump(t, h)
	if err != nil {
		return err
	}
	ctx := context.Background()
	location := h.Target.Location(t, t.TempDir())
	db, err := h.Target.Backend.Open(ctx, location)
	if err != nil {
		return err
	}
	c := NewClock()
	if err := transact(db, c, func(tx storage.Tx) error { return tx.Put("existing", "k", []byte("v")) }); err != nil {
		db.Close()
		return err
	}
	var before string
	if err := db.View(ctx, func(tx storage.Tx) (err error) {
		before, err = everyRead(tx, []string{"existing", conversionNS})
		return err
	}); err != nil {
		db.Close()
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if err := wantError(target.Import(ctx, location, conversionNow, dump), fs.ErrExist); err != nil {
		return fmt.Errorf("import over existing state: %w", err)
	}
	db, err = h.Target.Backend.Open(ctx, location)
	if err != nil {
		return err
	}
	defer db.Close()
	var after string
	if err := db.View(ctx, func(tx storage.Tx) (err error) {
		after, err = everyRead(tx, []string{"existing", conversionNS})
		return err
	}); err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("a refused import changed the existing state:\nbefore: %s\nafter: %s", before, after)
	}
	return nil
}

// importFailsWhole: a dump that fails part way, or a cancelled import,
// leaves nothing at the destination, which a whole import can then use.
func importFailsWhole(t *testing.T, h ConversionHarness) error {
	_, target, _, err := h.sides()
	if err != nil {
		return err
	}
	dump, records, err := sourceDump(t, h)
	if err != nil {
		return err
	}
	ctx := context.Background()
	location := h.Target.Location(t, t.TempDir())
	broke := errors.New("conformance: the dump failed part way")
	half := len(records) / 2
	failing := func(emit func(storage.Record) error) error {
		if err := stream(records[:half])(emit); err != nil {
			return err
		}
		return broke
	}
	if err := wantError(target.Import(ctx, location, conversionNow, failing), broke); err != nil {
		return fmt.Errorf("import of a dump that failed after %d of %d records: %w", half, len(records), err)
	}
	if err := absent(h, location); err != nil {
		return fmt.Errorf("after a dump failed part way: %w", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := target.Import(cancelled, location, conversionNow, dump); err == nil {
		return errors.New("a cancelled import succeeded")
	}
	if err := absent(h, location); err != nil {
		return fmt.Errorf("after a cancelled import: %w", err)
	}
	if err := target.Import(ctx, location, conversionNow, dump); err != nil {
		return fmt.Errorf("a whole import where one failed: %w", err)
	}
	return nil
}

// importRefusesDisorder: a stream out of dump order (a record twice,
// records reversed, no counters, an Event above the counters) is refused
// before anything is written.
func importRefusesDisorder(t *testing.T, h ConversionHarness) error {
	_, target, _, err := h.sides()
	if err != nil {
		return err
	}
	_, records, err := sourceDump(t, h)
	if err != nil {
		return err
	}
	reversed := append([]storage.Record{records[0]}, records[1:]...)
	for i, j := 1, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	// swapped is records with the first record matching a moved to just
	// after the first matching b, so it comes after a record it must
	// precede.
	swapped := func(a, b func(storage.Record) bool) []storage.Record {
		var moved *storage.Record
		var out []storage.Record
		for _, r := range records {
			switch {
			case moved == nil && a(r):
				moved = &r
				continue
			case moved != nil && b(r):
				out = append(out, r, *moved)
				moved = nil
				continue
			}
			out = append(out, r)
		}
		return out
	}
	low := *records[0].Counters
	low.Sequence = 1
	bad := map[string][]storage.Record{
		"a record twice":                  append(append([]storage.Record{}, records...), records[len(records)-1]),
		"records reversed":                reversed,
		"a child scope before its parent": swapped(func(r storage.Record) bool { return r.Scope != nil && r.Scope.ID == "z-parent" }, func(r storage.Record) bool { return r.Scope != nil && r.Scope.ID == "a-child" }),
		"a child work before its parent":  swapped(func(r storage.Record) bool { return r.Work != nil && r.Work.ID == "z-parent" }, func(r storage.Record) bool { return r.Work != nil && r.Work.ID == "a-child" }),
		"a timer before its version":      swapped(func(r storage.Record) bool { return r.TimerVersion != nil && r.TimerVersion.ID == "kept" }, func(r storage.Record) bool { return r.Timer != nil && r.Timer.ID == "kept" }),
		"no counters":                     records[1:],
		"an event above its counters":     append([]storage.Record{{Counters: &low}}, records[1:]...),
		"a record holding two kinds":      append(append([]storage.Record{}, records...), storage.Record{KV: &storage.KVRecord{Namespace: "zz", Key: "k"}, Audit: &domain.AuditRecord{}}),
		"a record holding no kind at all": append(append([]storage.Record{}, records...), storage.Record{}),
	}
	for name, rs := range bad {
		location := h.Target.Location(t, t.TempDir())
		if err := wantError(target.Import(context.Background(), location, conversionNow, stream(rs)), storage.ErrInvalid); err != nil {
			return fmt.Errorf("import of a dump with %s: %w", name, err)
		}
		if err := absent(h, location); err != nil {
			return fmt.Errorf("import of a dump with %s: %w", name, err)
		}
	}
	return nil
}

// importRefusesText: a record carrying identifier text that isn't UTF-8
// or holds a NUL byte, as a backend may have stored before it checked, is
// either kept as it stands or, by a backend that can't store it, refused
// before anything is written.
func importRefusesText(t *testing.T, h ConversionHarness) error {
	_, target, _, err := h.sides()
	if err != nil {
		return err
	}
	_, records, err := sourceDump(t, h)
	if err != nil {
		return err
	}
	var rs []storage.Record
	for _, r := range records {
		rs = append(rs, r)
		if r.Work != nil && r.Work.ID == "work" {
			w := *r.Work
			w.ID, w.CorrelationKeys = "work\x00\xff", nil
			rs = append(rs, storage.Record{Work: &w})
		}
	}
	ctx := context.Background()
	location := h.Target.Location(t, t.TempDir())
	err = target.Import(ctx, location, conversionNow, stream(rs))
	if err != nil {
		if !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("import of a Work whose ID holds a NUL byte: got %v; want it kept or ErrInvalid", err)
		}
		return absent(h, location)
	}
	db, err := h.Target.Backend.Open(ctx, location)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.View(ctx, func(tx storage.Tx) error {
		w, err := tx.Work("work\x00\xff")
		if err != nil {
			return fmt.Errorf("the import kept a Work whose ID holds a NUL byte, but reading it: %w", err)
		}
		if w.ID != "work\x00\xff" {
			return fmt.Errorf("the import kept a Work whose ID holds a NUL byte as %q", w.ID)
		}
		return nil
	})
}
