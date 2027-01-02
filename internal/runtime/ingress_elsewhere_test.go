package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// movingSource is a source whose entry can be moved between scope_a and
// scope_b, as an apply does.
type movingSource struct {
	t       *testing.T
	db      storage.Store
	ingress *runtime.Ingress
	clock   *ingressClock
	adapter *fixtureIngress
	source  extension.Source
	entry   string
	left    []runtime.IngressLeftOut
	ended   []runtime.WorkLeftBehind
	told    []runtime.WorkLeftBehind
	records *auditObserver
	scans   int
}

func newMovingSource(t *testing.T) *movingSource {
	t.Helper()
	m := &movingSource{t: t, clock: &ingressClock{at: ingressTime}, source: extension.Source{Namespace: "fixture/moved"}, records: &auditObserver{}}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), m.clock)
	var err error
	if m.db, err = runtime.Instrument(db, runtime.TelemetryOptions{Observer: m.records}); err != nil {
		t.Fatal(err)
	}
	m.ingress, err = runtime.NewIngress(m.db, m.clock.Now, runtime.IngressOptions{
		Declared: func() map[string]string { return map[string]string{m.entry: m.source.Namespace} },
		LeftOut:  func(l runtime.IngressLeftOut) { m.left = append(m.left, l) },
		LeftBehind: func(w runtime.WorkLeftBehind) {
			if w.GoesOn {
				m.told = append(m.told, w)
				return
			}
			m.ended = append(m.ended, w)
		},
		Standing: func(kind string) bool { return kind == "fixture.job" },
	})
	if err != nil {
		t.Fatal(err)
	}
	m.move("scope_a")
	return m
}

func (m *movingSource) move(scope domain.ID) {
	m.t.Helper()
	m.ingress.Unregister(m.entry)
	m.entry, m.source.ScopeID, m.adapter = "tracker/"+string(scope)+"/items", scope, newFixtureIngress()
	registerIngress(m.t, m.ingress, m.entry, m.source, m.adapter)
}

// scan reconciles the source while it lists exactly the items, each
// "<id>@<version>", and returns what was accepted as "<id>@<version>", or
// "-<id>" for an absence.
func (m *movingSource) scan(items ...string) string {
	m.t.Helper()
	m.scans++
	m.clock.Set(m.clock.Now().Add(time.Second))
	page := extension.Snapshot{ScanID: fmt.Sprint("scan_", m.scans), Complete: true, Checkpoint: fmt.Sprint("read_", m.scans)}
	for _, item := range items {
		page.Observations = append(page.Observations, m.item(item))
	}
	m.adapter.pages[""] = page
	result, err := m.ingress.Reconcile(context.Background(), m.entry)
	if err != nil || !result.Complete {
		m.t.Fatalf("scan of %v: %+v %v", items, result, err)
	}
	return accepted(result.Accepted)
}

func (m *movingSource) item(s string) extension.Observation {
	id, version, _ := strings.Cut(s, "@")
	return fixtureObservation(m.source, id, version)
}

func (m *movingSource) push(items ...string) (string, error) {
	m.t.Helper()
	m.adapter.pushed = extension.PushResult{}
	for _, item := range items {
		m.adapter.pushed.Observations = append(m.adapter.pushed.Observations, m.item(item))
	}
	got, err := m.ingress.Push(context.Background(), m.entry, extension.Delivery{ID: "push", ReceivedAt: ingressTime})
	return accepted(got), err
}

func accepted(events []domain.AcceptedEvent) string {
	var out []string
	for _, a := range events {
		if a.Event.Type == "core.ingress.absent" {
			out = append(out, "-"+a.Event.CorrelationKey.ExternalID)
			continue
		}
		out = append(out, strings.Replace(a.Event.DeliveryID, "/", "@", 1))
	}
	return strings.Join(out, " ")
}

// work gives an item unfinished Work of its own in scope_a, as a route of
// the source's makes it.
func (m *movingSource) work(item string) {
	m.t.Helper()
	m.put(domain.Work{ID: domain.ID("work/" + item), ScopeID: "scope_a", Kind: "fixture.work", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: m.source.Namespace, ExternalID: item}}})
}

// linked gives an item to unfinished Work in scope_a that came from another
// source, as a thread whose agent opened a pull request has one. The move
// doesn't end it: its own item is still heard.
func (m *movingSource) linked(item string) { m.t.Helper(); m.linkedAs("fixture.work", item) }

func (m *movingSource) linkedAs(kind, item string) {
	m.t.Helper()
	m.put(domain.Work{ID: domain.ID("work/" + item), ScopeID: "scope_a", Kind: kind, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: "chat", ExternalID: item}, {Source: m.source.Namespace, ExternalID: item}}})
}

func (m *movingSource) state(item string) domain.WorkState {
	m.t.Helper()
	var w domain.Work
	if err := storage.View(context.Background(), m.db, m.clock.Now(), func(tx storage.Tx) (err error) {
		w, err = tx.Work(domain.ID("work/" + item))
		return err
	}); err != nil {
		m.t.Fatal(err)
	}
	return w.State
}

func (m *movingSource) finish(item string) {
	m.t.Helper()
	m.put(domain.Work{ID: domain.ID("work/" + item), State: domain.WorkCancelled})
}

// put creates w, or moves the Work that has its ID to its state.
func (m *movingSource) put(w domain.Work) {
	m.t.Helper()
	if err := m.db.Transact(context.Background(), storage.Guard{Now: m.clock.Now()}, func(tx storage.Tx) error {
		was, err := tx.Work(w.ID)
		if errors.Is(err, storage.ErrNotFound) {
			return tx.PutWork(w, 0)
		}
		if err != nil {
			return err
		}
		was.State = w.State
		return tx.PutWork(was, was.Revision)
	}); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movingSource) doctor() runtime.Check {
	m.t.Helper()
	for _, c := range runtime.Diagnose(context.Background(), m.db, m.clock.Now(), runtime.DoctorOptions{Ingress: m.ingress}) {
		if c.Name == "reconcile_lag" {
			return c
		}
	}
	m.t.Fatal("no reconcile_lag check")
	return runtime.Check{}
}

func (m *movingSource) want(what, got, want string) {
	m.t.Helper()
	if got != want {
		m.t.Fatalf("%s: accepted %q, want %q", what, got, want)
	}
}

// Work stays in the scope it was made in, and goes on owning its item's key.
// An entry moved to another scope therefore reads items it can't have: each is
// left out on its own, finished Work's or not, and the rest are accepted
// (#1289).
func TestIngressMovedEntryLeavesOutItemsOfTheOldScopesWork(t *testing.T) {
	m := newMovingSource(t)
	m.want("baseline", m.scan("done@1", "going@1", "idle@1"), "done@1 going@1 idle@1")
	m.work("done")
	m.finish("done")
	m.linked("going")
	m.move("scope_b")

	m.want("nothing changed but a new item", m.scan("done@1", "going@1", "idle@1", "new@1"), "new@1")
	if s := ingressStatus(t, m.ingress, m.entry); s.LastError != "" || s.Failures != 0 || s.Checkpoint != "read_2" || len(s.LeftOut) != 0 {
		t.Fatalf("after the first scan: %+v", s)
	}
	if c := m.doctor(); c.Status != runtime.CheckOK || c.Code != "current" || strings.Contains(strings.Join(c.Items, " "), "scope_a") {
		t.Fatalf("doctor with nothing left out: %+v", c)
	}

	// A change to an item of finished Work asks nothing of the operator.
	m.want("a finished item changed", m.scan("done@2", "going@1", "idle@2", "new@1"), "idle@2")
	if c := m.doctor(); c.Status != runtime.CheckOK || !strings.Contains(strings.Join(c.Items, " "), "1 changed item(s) left to Work in scope scope_a (0 unfinished)") {
		t.Fatalf("doctor with finished Work's item left out: %+v", c)
	}
	// Work that goes on without its news does.
	m.want("an unfinished item changed", m.scan("done@2", "going@2", "idle@2", "new@2"), "new@2")
	if got, want := ingressStatus(t, m.ingress, m.entry).LeftOut, []runtime.IngressScopeItems{{ScopeID: "scope_a", Items: 2, Unfinished: 1}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("left out %+v, want %+v", got, want)
	}
	if c := m.doctor(); c.Status != runtime.CheckWarn || c.Code != "work_in_other_scope" || !strings.Contains(strings.Join(c.Items, " "), "2 changed item(s) left to Work in scope scope_a (1 unfinished)") {
		t.Fatalf("doctor with unfinished Work's item left out: %+v", c)
	}
	// Run history has it too, on the scan that left them out.
	var scan map[string]string
	for _, r := range m.records.records {
		if r.Name == "ingress.scan_completed" {
			scan = r.Attributes
		}
	}
	if scan["ingress.left_out"] != "2" || scan["ingress.left_out_unfinished"] != "1" {
		t.Fatalf("the scan's record: %v", scan)
	}
	for _, a := range ingressEvents(t, m.db) {
		if key := a.Event.CorrelationKey; a.ScopeID == "scope_b" && (key == nil || key.ExternalID == "done" || key.ExternalID == "going") {
			t.Fatalf("an old item's change reached the new scope: %+v", a)
		}
	}
	m.finish("going")
	m.scan("done@2", "going@2", "idle@2", "new@2")
	if c := m.doctor(); c.Status != runtime.CheckOK {
		t.Fatalf("doctor once the Work finished: %+v", c)
	}
}

// What was left out isn't taken as seen, so an entry moved back gives the
// Work the news it missed, and once.
func TestIngressEntryMovedBackDeliversWhatWasLeftOut(t *testing.T) {
	m := newMovingSource(t)
	m.scan("changed@1", "gone@1", "finished@1")
	m.linked("changed")
	m.linked("gone")
	m.work("finished")
	m.finish("finished")
	m.move("scope_b")
	// An absence is left out as a change is. Of finished Work's item there is
	// nobody to tell, so it is forgotten rather than kept for good.
	m.want("a change and two absences", m.scan("changed@2"), "")
	if got, want := ingressStatus(t, m.ingress, m.entry).LeftOut, []runtime.IngressScopeItems{{ScopeID: "scope_a", Items: 2, Unfinished: 2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("left out %+v, want %+v", got, want)
	}
	m.want("the same again", m.scan("changed@2"), "")
	m.move("scope_a")
	if s := ingressStatus(t, m.ingress, m.entry); len(s.LeftOut) != 0 {
		t.Fatalf("a moved entry kept what its old scope left out: %+v", s.LeftOut)
	}
	m.want("back", m.scan("changed@2"), "changed@2 -gone")
	m.want("settled", m.scan("changed@2"), "")
	for _, a := range ingressEvents(t, m.db) {
		if a.ScopeID != "scope_a" {
			t.Fatalf("accepted into %s: %+v", a.ScopeID, a)
		}
		if a.Event.DeliveryID == "changed/2" && !a.Event.Revises {
			t.Fatal("the change isn't marked as revising its item")
		}
	}
}

// An Event a push had accepted into the old scope stays there. The scan that
// reads the item again in the new one finds it accepted, whether or not it
// has Work.
func TestIngressMovedEntryKeepsEventsPushedBeforeTheMove(t *testing.T) {
	m := newMovingSource(t)
	m.scan()
	for _, item := range []string{"unowned@1", "owned@1"} {
		if got, err := m.push(item); err != nil || got != item {
			t.Fatalf("push before the move: %q %v", got, err)
		}
	}
	m.linked("owned")
	before := len(ingressEvents(t, m.db))
	m.move("scope_b")
	m.scan("unowned@1", "owned@1")
	if got := len(ingressEvents(t, m.db)) - len(m.unheard("owned")); got != before {
		t.Fatalf("%d Events after the move, want the %d from before it", got, before)
	}
	if s := ingressStatus(t, m.ingress, m.entry); len(s.LeftOut) != 0 {
		t.Fatalf("an Event the Work has was counted as left out: %+v", s.LeftOut)
	}
	// The sender's retry of a delivery from before the move is a duplicate.
	m.adapter.pushed = extension.PushResult{Observations: []extension.Observation{m.item("unowned@1")}}
	got, added, err := m.ingress.Deliver(context.Background(), m.entry, extension.Delivery{ID: "push", ReceivedAt: ingressTime})
	if err != nil || len(got) != 1 || got[0].ScopeID != "scope_a" || !reflect.DeepEqual(added, []bool{false}) {
		t.Fatalf("retried delivery: %+v %v %v", got, added, err)
	}
	// So is one that no scan reads again, though its Work is out of reach.
	m.move("scope_a")
	receipt := m.item("receipt@1").Event
	receipt.Type = oneShotFamily
	deliver := func() ([]domain.AcceptedEvent, []bool) {
		t.Helper()
		m.adapter.pushed = extension.PushResult{Events: []domain.Event{receipt}}
		got, added, err := m.ingress.Deliver(context.Background(), m.entry, extension.Delivery{ID: "receipt", ReceivedAt: ingressTime})
		if err != nil || len(got) != 1 || got[0].ScopeID != "scope_a" {
			t.Fatalf("one-shot delivery: %+v %v", got, err)
		}
		return got, added
	}
	if _, added := deliver(); !added[0] {
		t.Fatal("the first delivery added nothing")
	}
	m.work("receipt")
	m.move("scope_b")
	if _, added := deliver(); added[0] {
		t.Fatal("a retry after the move added an Event")
	}
	m.want("the item's next change", m.scan("unowned@2", "owned@1"), "unowned@2")
}

// A pushed delivery keeps the rest of what it reports. An Event nothing can
// read again is refused instead, so its sender knows it went nowhere.
func TestIngressPushLeavesOutItemsOfAnotherScopesWork(t *testing.T) {
	m := newMovingSource(t)
	m.scan("theirs@1")
	m.linked("theirs")
	m.move("scope_b")
	got, err := m.push("theirs@2", "ours@1")
	if err != nil {
		t.Fatal(err)
	}
	m.want("push", got, "ours@1")
	want := []runtime.IngressLeftOut{{Name: m.entry, Source: m.source, EventType: changedFamily, DeliveryID: "theirs/2", WorkID: "work/theirs", WorkScopeID: "scope_a"}}
	if !reflect.DeepEqual(m.left, want) {
		t.Fatalf("left out %+v, want %+v", m.left, want)
	}
	// The scan still finds the change, since the push didn't deliver it.
	m.want("scan", m.scan("theirs@2", "ours@1"), "ours@1")
	if s := ingressStatus(t, m.ingress, m.entry); len(s.LeftOut) != 1 {
		t.Fatalf("the pushed change isn't on the source's status: %+v", s)
	}

	receipt := m.item("theirs@3").Event
	receipt.Type, receipt.DeliveryID = oneShotFamily, "receipt"
	m.adapter.pushed = extension.PushResult{Events: []domain.Event{receipt}}
	if _, err := m.ingress.Push(context.Background(), m.entry, extension.Delivery{ID: "receipt", ReceivedAt: ingressTime}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("a one-shot Event for another scope's Work: %v", err)
	}
}

// Negative control: leaving out is for Work in another scope only. An item
// that contradicts itself is still the adapter's fault, and refuses its page.
func TestIngressContradictoryItemStillRefusesItsPage(t *testing.T) {
	m := newMovingSource(t)
	m.work("one")
	m.work("two")
	m.move("scope_b")
	contradictory := m.item("one@1")
	contradictory.Event.WorkID = "work/two"
	m.adapter.pages[""] = extension.Snapshot{ScanID: "contradictory", Complete: true, Observations: []extension.Observation{contradictory, m.item("new@1")}}
	if result, err := m.ingress.Reconcile(context.Background(), m.entry); !errors.Is(err, storage.ErrConflict) || result.ErrorCode != "invalid_snapshot" {
		t.Fatalf("contradictory item: %+v %v", result, err)
	}
	if n := len(ingressEvents(t, m.db)); n != 0 {
		t.Fatalf("%d Events from a refused page", n)
	}
}

// A source that moves can't take its Work along, and the Work would wait for
// ever on an item only the new scope hears of. So the move ends it and says
// why on it, and an apply can say beforehand which Work that will be (#1408).
func TestIngressMovedEntryEndsTheWorkItLeavesBehind(t *testing.T) {
	m := newMovingSource(t)
	m.scan("waiting@1", "done@1", "thread@1")
	m.work("waiting")
	m.work("done")
	m.finish("done")
	m.linked("thread")
	m.work("unheard") // keyed by hand to an item its scope never heard of
	foresee := func(scope domain.ID) []runtime.WorkLeftBehind {
		t.Helper()
		got, err := runtime.WouldLeaveBehind(context.Background(), m.db, m.clock.Now(), []extension.Source{{Namespace: m.source.Namespace, ScopeID: scope}, {Namespace: "fixture/unknown", ScopeID: scope}})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := []runtime.WorkLeftBehind{{WorkID: "work/waiting", ScopeID: "scope_a", Source: m.source.Namespace}}
	goesOn := []runtime.WorkLeftBehind{{WorkID: "work/thread", ScopeID: "scope_a", Source: m.source.Namespace, GoesOn: true}}
	if got := foresee("scope_a"); len(got) != 0 {
		t.Fatalf("staying where it is would end %+v", got)
	}
	if got := foresee("scope_b"); !reflect.DeepEqual(got, append(want, goesOn...)) || m.state("waiting") != domain.WorkReady {
		t.Fatalf("moving would end %+v, want %+v, with the Work still %s", got, want, m.state("waiting"))
	}

	m.move("scope_b")
	if !reflect.DeepEqual(m.ended, want) {
		t.Fatalf("the move ended %+v, want %+v", m.ended, want)
	}
	if !reflect.DeepEqual(m.told, goesOn) {
		t.Fatalf("the move told %+v, want %+v", m.told, goesOn)
	}
	for item, state := range map[string]domain.WorkState{"waiting": domain.WorkCancelled, "done": domain.WorkCancelled, "thread": domain.WorkReady, "unheard": domain.WorkReady} {
		if got := m.state(item); got != state {
			t.Errorf("%s's Work is %s after the move, want %s", item, got, state)
		}
	}
	record := func(item string) (reasons []string) {
		t.Helper()
		for _, a := range ingressEvents(t, m.db) {
			if said, ok := domain.SourceMovedOf(a.Event); ok && a.Event.WorkID == domain.ID("work/"+item) {
				if a.ScopeID != "scope_a" || !a.Routed || said.Source != m.source.Namespace {
					t.Errorf("the record of %s: %+v", item, a)
				}
				reasons = append(reasons, said.Reason)
			}
		}
		return reasons
	}
	if got := record("waiting"); len(got) != 1 || !strings.Contains(got[0], "moved to another scope") {
		t.Fatalf("the ended Work says %q", got)
	}
	if got := record("done"); len(got) != 0 {
		t.Fatalf("Work that had finished says %q", got)
	}

	// Neither a scan nor a delivery gives the old scope anything after that.
	before := len(ingressEvents(t, m.db))
	m.want("a scan after the move", m.scan("waiting@2", "done@2", "thread@1", "new@1"), "new@1")
	if got, err := m.push("waiting@3", "done@3", "new@2"); err != nil || got != "new@2" {
		t.Fatalf("a delivery after the move: %q %v", got, err)
	}
	for _, a := range ingressEvents(t, m.db)[before:] {
		if a.ScopeID != "scope_b" || !strings.HasPrefix(a.Event.DeliveryID, "new/") {
			t.Errorf("accepted after the move: %+v", a)
		}
	}

	// A host that only left the Work out may have moved the entry before. The
	// next start ends that Work too, and once.
	m.ended = nil
	m.scan("waiting@3", "done@3", "thread@1", "new@2")
	m.finish("thread")
	m.work("early")
	if err := m.db.Transact(context.Background(), storage.Guard{Now: m.clock.Now()}, func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, "scope_a", m.item("early@1").Event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m.move("scope_b")
	m.move("scope_b")
	if len(m.ended) != 1 || m.ended[0].WorkID != "work/early" || m.state("early") != domain.WorkCancelled {
		t.Fatalf("a restart after an earlier move ended %+v; the Work is %s", m.ended, m.state("early"))
	}
	if got := foresee("scope_b"); len(got) != 0 {
		t.Fatalf("still to end after that: %+v", got)
	}
}

// unheard is the Events that told an item's Work that it won't hear from the
// source any more.
func (m *movingSource) unheard(item string) (out []domain.AcceptedEvent) {
	m.t.Helper()
	for _, a := range ingressEvents(m.t, m.db) {
		if u, ok := domain.SourceUnheardOf(a.Event); ok && a.Event.WorkID == domain.ID("work/"+item) {
			if a.ScopeID != "scope_a" || a.Event.CorrelationKey != nil || u.Source != m.source.Namespace || !reflect.DeepEqual(u.Items, []string{item}) || !strings.Contains(u.Reason, "moved to another scope") || strings.Contains(u.Reason, "scope_b") {
				m.t.Errorf("%s was told %+v: %s", item, a, a.Event.Data.Data)
			}
			out = append(out, a)
		}
	}
	return out
}

// Work that another source started goes on when a source it also hears from
// moves, and is told once, in its own scope, as its next input. Standing Work,
// such as a scheduled job's, isn't given another run for it. Work that heard
// from the source again, because the entry came back, is told of the next move
// too (#1662).
func TestIngressMovedEntryTellsTheWorkThatGoesOn(t *testing.T) {
	m := newMovingSource(t)
	m.scan("thread@1", "job@1", "over@1", "other@1")
	m.linked("thread")
	m.linkedAs("fixture.job", "job")
	m.linked("over")
	m.finish("over")
	m.linked("opened") // just now: nothing has been heard of it yet
	told := func(when string, want map[string]int) {
		t.Helper()
		for _, item := range []string{"thread", "job", "opened", "over"} {
			got := m.unheard(item)
			if len(got) != want[item] {
				t.Fatalf("%s, %s's Work was told %d times, want %d", when, item, len(got), want[item])
			}
			for _, a := range got {
				if a.Routed != (item == "job") {
					t.Errorf("%s, %s's Work was told with %+v", when, item, a)
				}
			}
		}
	}
	told("before the move", nil)
	m.move("scope_b")
	once := map[string]int{"thread": 1, "job": 1, "opened": 1}
	told("after the move", once)
	if len(m.told) != 3 || len(m.ended) != 0 {
		t.Fatalf("the move told %+v and ended %+v", m.told, m.ended)
	}
	m.scan("thread@2", "job@2", "other@1")
	m.move("scope_b")
	told("after a restart", once)

	m.move("scope_a")
	told("once the entry came back", once)
	m.finish("opened")
	m.move("scope_b")
	m.move("scope_b")
	told("after moving again", map[string]int{"thread": 2, "job": 2, "opened": 1})
}

// The Work of a source that only pushes, such as a webhook, loses no more than a
// later delivery, so it is told rather than ended.
func TestIngressMovedPushOnlyEntryTellsItsWork(t *testing.T) {
	m := newMovingSource(t)
	hook := func(scope domain.ID) {
		t.Helper()
		m.ingress.Unregister(m.entry)
		m.entry, m.source = "hooks/"+string(scope), extension.Source{Namespace: "fixture/hook", ScopeID: scope}
		if err := m.ingress.Register(context.Background(), m.entry, m.source, pushOnlyIngress(), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	hook("scope_a")
	m.work("ticket")
	ends, err := runtime.WouldLeaveBehind(context.Background(), m.db, m.clock.Now(), []extension.Source{{Namespace: m.source.Namespace, ScopeID: "scope_b"}})
	if err != nil || len(ends) != 1 || ends[0].WorkID != "work/ticket" || !ends[0].GoesOn {
		t.Fatalf("moving the hook is said to affect %+v, %v", ends, err)
	}
	hook("scope_b")
	if got := m.unheard("ticket"); len(got) != 1 || got[0].Routed || m.state("ticket") != domain.WorkReady || len(m.ended) != 0 {
		t.Fatalf("the hook's Work was told %+v and is %s; the move ended %+v", got, m.state("ticket"), m.ended)
	}
}

// A push-only source's Work follows no item that could be read again, and a
// job's Work stands for the job for good, so a move ends neither.
func TestIngressMovedPushOnlyEntryEndsNoWork(t *testing.T) {
	m := newMovingSource(t)
	m.scan("job@1")
	m.work("job")
	m.ingress.Unregister(m.entry)
	m.entry, m.source.ScopeID = "tracker/scope_b/items", "scope_b"
	if err := m.ingress.Register(context.Background(), m.entry, m.source, pushOnlyIngress(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(m.ended) != 0 || m.state("job") != domain.WorkReady {
		t.Fatalf("the move ended %+v; the Work is %s", m.ended, m.state("job"))
	}
}
