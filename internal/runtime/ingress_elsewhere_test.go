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

// work gives an item unfinished Work in scope_a.
func (m *movingSource) work(item string) {
	m.t.Helper()
	m.put(domain.Work{ID: domain.ID("work/" + item), ScopeID: "scope_a", Kind: "fixture.work", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: m.source.Namespace, ExternalID: item}}})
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
	m.work("going")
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
		if key := a.Event.CorrelationKey.ExternalID; a.ScopeID == "scope_b" && (key == "done" || key == "going") {
			t.Fatalf("%s's change reached the new scope: %+v", key, a)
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
	m.work("changed")
	m.work("gone")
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
	m.work("owned")
	before := len(ingressEvents(t, m.db))
	m.move("scope_b")
	m.scan("unowned@1", "owned@1")
	if got := len(ingressEvents(t, m.db)); got != before {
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
	m.work("theirs")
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
