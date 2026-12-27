package runtime_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

var ingressTime = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

const changedFamily = "fixture.changed.v1"
const oneShotFamily = "fixture.receipt.v1"

// fixtureIngress emulates readable external state. Pages are selected by cursor;
// every request is recorded so restart tests can inspect the actual persisted
// generation, cursor and complete checkpoint handed back to the adapter.
type fixtureIngress struct {
	mu      sync.Mutex
	spec    extension.IngressSpec
	pushed  extension.PushResult
	pages   map[string]extension.Snapshot
	failure error
	calls   []extension.Scan
	// during, when set, runs inside a reconcile call, before it answers.
	during func()
}

func newFixtureIngress() *fixtureIngress {
	return &fixtureIngress{
		spec:  extension.IngressSpec{Families: []extension.EventFamily{{Type: changedFamily, ReDerivable: true}, {Type: oneShotFamily, Loss: "An arbitrary POST receipt has no backing history; unaccepted receipts are lost when push is unavailable."}}},
		pages: map[string]extension.Snapshot{},
	}
}
func (f *fixtureIngress) Spec() extension.IngressSpec { return f.spec }
func (f *fixtureIngress) Push(ctx context.Context, _ extension.Source, _ extension.Delivery) (extension.PushResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return extension.PushResult{}, err
	}
	return f.pushed, f.failure
}
func (f *fixtureIngress) Reconcile(ctx context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if f.during != nil {
		f.during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, scan)
	if err := ctx.Err(); err != nil {
		return extension.Snapshot{}, err
	}
	if f.failure != nil {
		return extension.Snapshot{}, f.failure
	}
	p, ok := f.pages[scan.Cursor]
	if !ok {
		return extension.Snapshot{}, fmt.Errorf("unexpected fixture cursor %q", scan.Cursor)
	}
	return p, nil
}
func (f *fixtureIngress) lastScan(t *testing.T) extension.Scan {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("adapter never reconciled")
	}
	return f.calls[len(f.calls)-1]
}
func fixtureObservation(source extension.Source, id, version string) extension.Observation {
	return extension.Observation{ID: id, Version: version, Event: domain.Event{ID: domain.ID(source.Namespace + ":" + id + ":" + version), Source: source.Namespace, Type: changedFamily, DeliveryID: id + "/" + version, OccurredAt: ingressTime, ReceivedAt: ingressTime, CorrelationKey: &domain.CorrelationKey{Source: source.Namespace, ExternalID: id}, Data: domain.Payload{Schema: "fixture.item.v1", Data: []byte(`{"opaque":true}`)}}}
}

// Keep fixture errors stable and inspectable without service/network behavior.
var errIngressFailure = errors.New("fixture scan unavailable")

type ingressClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *ingressClock) Now() time.Time   { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *ingressClock) Set(at time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = at }
func openIngress(t *testing.T, path string, clock *ingressClock) (*sqlite.Store, *runtime.Ingress) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	err = db.Transact(context.Background(), storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		for _, id := range []domain.ID{"scope_a", "scope_b"} {
			if _, e := tx.Scope(id); errors.Is(e, storage.ErrNotFound) {
				if e = tx.PutScope(domain.Scope{ID: id, Name: string(id)}, 0); e != nil {
					return e
				}
			} else if e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return db, ingress
}
func registerIngress(t *testing.T, r *runtime.Ingress, name string, source extension.Source, f *fixtureIngress) {
	t.Helper()
	if err := r.Register(context.Background(), name, source, f, time.Minute); err != nil {
		t.Fatal(err)
	}
}
func ingressEvents(t *testing.T, db storage.Store) []domain.AcceptedEvent {
	t.Helper()
	var events []domain.AcceptedEvent
	if err := db.Transact(context.Background(), storage.Guard{Now: ingressTime}, func(tx storage.Tx) error { var err error; events, err = tx.Events(0, 0); return err }); err != nil {
		t.Fatal(err)
	}
	return events
}
func ingressStatus(t *testing.T, r *runtime.Ingress, name string) runtime.IngressStatus {
	t.Helper()
	statuses, err := r.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range statuses {
		if s.Name == name {
			return s
		}
	}
	t.Fatal("missing ingress status", name)
	return runtime.IngressStatus{}
}
func reconcilePage(t *testing.T, r *runtime.Ingress, name string) runtime.ReconcileResult {
	t.Helper()
	result, err := r.Reconcile(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestDurableIngressReconcileOnlyAndGenerationRecovery(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	a1, b1 := fixtureObservation(source, "a", "v1"), fixtureObservation(source, "b", "v1")
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline_checkpoint", Observations: []extension.Observation{a1, b1}}
	result := reconcilePage(t, r, "source_a")
	if !result.Complete || len(result.Accepted) != 2 {
		t.Fatalf("reconcile-only failed: %+v", result)
	}
	initial := ingressEvents(t, db)
	if len(initial) != 2 {
		t.Fatalf("reconcile-only events: %+v", initial)
	}
	// Pages stage separately from authoritative observations. The old complete
	// checkpoint remains intact until every page commits successfully.
	a2 := fixtureObservation(source, "a", "v2")
	f.pages[""] = extension.Snapshot{ScanID: "generation_two", NextCursor: "page_two", Checkpoint: "page_one_checkpoint", Observations: []extension.Observation{a2}}
	result = reconcilePage(t, r, "source_a")
	if result.Complete || len(result.Accepted) != 0 {
		t.Fatalf("partial page published prematurely: %+v", result)
	}
	status := ingressStatus(t, r, "source_a")
	if status.Checkpoint != "baseline_checkpoint" || status.Cursor != "page_two" || status.ScanID != "generation_two" {
		t.Fatalf("unsafe staged checkpoint: %+v", status)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, r = openIngress(t, path, clock)
	registerIngress(t, r, "source_a", source, f)
	f.failure = errIngressFailure
	if _, err := r.Reconcile(ctx, "source_a"); err == nil {
		t.Fatalf("failed page ignored: %v", err)
	}
	f.failure = nil
	status = ingressStatus(t, r, "source_a")
	if status.Checkpoint != "baseline_checkpoint" || status.Cursor != "page_two" {
		t.Fatalf("failed page advanced checkpoint: %+v", status)
	}
	scan := f.lastScan(t)
	if scan.ScanID != "generation_two" || scan.Cursor != "page_two" {
		t.Fatalf("restart lost staged generation: %+v", scan)
	}
	// A provider switching snapshot tokens midway cannot mix generations.
	f.pages["page_two"] = extension.Snapshot{ScanID: "wrong_generation", Complete: true, Checkpoint: "wrong"}
	if _, err := r.Reconcile(ctx, "source_a"); err == nil {
		t.Fatal("mixed generation accepted")
	}
	if got := len(ingressEvents(t, db)); got != 2 {
		t.Fatalf("failed page emitted %d events", got)
	}
	f.pages["page_two"] = extension.Snapshot{ScanID: "generation_two", Complete: true, Checkpoint: "complete_two"}
	result = reconcilePage(t, r, "source_a")
	if !result.Complete || len(result.Accepted) != 2 {
		t.Fatalf("complete diff should emit changed a and absent b: %+v", result)
	}
	events := ingressEvents(t, db)
	changed, absent := 0, 0
	for _, e := range events {
		if e.Event.Type == changedFamily {
			changed++
		}
		if e.Event.Type == "core.ingress.absent" {
			absent++
		}
	}
	if changed != 3 || absent != 1 {
		t.Fatalf("diff counts changed=%d absent=%d", changed, absent)
	}
	status = ingressStatus(t, r, "source_a")
	if status.Checkpoint != "complete_two" || status.ScanID != "" || status.Cursor != "" {
		t.Fatalf("generation did not publish atomically: %+v", status)
	}
	f.pages[""] = extension.Snapshot{ScanID: "same_state", Complete: true, Checkpoint: "complete_same", Observations: []extension.Observation{a2}}
	result = reconcilePage(t, r, "source_a")
	if len(result.Accepted) != 0 || len(ingressEvents(t, db)) != 4 {
		t.Fatalf("unchanged snapshot repeated actions: %+v", result)
	}
	// Truncated empty output is not proof that the sole authoritative item vanished.
	f.pages[""] = extension.Snapshot{ScanID: "truncated", Complete: false}
	result = reconcilePage(t, r, "source_a")
	if !result.Partial || len(result.Accepted) != 0 || len(ingressEvents(t, db)) != 4 {
		t.Fatalf("truncation inferred deletion: %+v", result)
	}
}

func TestDurableIngressOverlapLatePushAndIsolation(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	sourceA := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	sourceB := extension.Source{Namespace: "fixture/account-b", ScopeID: "scope_b"}
	a, b := newFixtureIngress(), newFixtureIngress()
	registerIngress(t, r, "source_a", sourceA, a)
	registerIngress(t, r, "source_b", sourceB, b)
	a1 := fixtureObservation(sourceA, "shared_item", "v1")
	a.pushed = extension.PushResult{Observations: []extension.Observation{a1}}
	accepted, err := r.Push(ctx, "source_a", extension.Delivery{ID: "push_v1", ReceivedAt: ingressTime})
	if err != nil || len(accepted) != 1 {
		t.Fatalf("push: %+v %v", accepted, err)
	}
	original := accepted[0]
	a.pages[""] = extension.Snapshot{ScanID: "overlap", Complete: true, Observations: []extension.Observation{a1}}
	reconcilePage(t, r, "source_a")
	if len(ingressEvents(t, db)) != 1 {
		t.Fatal("push/reconcile overlap duplicated domain input")
	}
	a2 := fixtureObservation(sourceA, "shared_item", "v2")
	a.pages[""] = extension.Snapshot{ScanID: "newer", Complete: true, Observations: []extension.Observation{a2}}
	reconcilePage(t, r, "source_a")
	// Receipt/internal IDs are not delivery identity; late v1 keeps the original
	// immutable accepted envelope and cannot rewind the complete v2 observation.
	a1.Event.ID = "alternate_internal_id"
	a1.Event.ReceivedAt = ingressTime.Add(time.Hour)
	a.pushed = extension.PushResult{Observations: []extension.Observation{a1}}
	accepted, err = r.Push(ctx, "source_a", extension.Delivery{ID: "late_v1", ReceivedAt: ingressTime.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(accepted) != 1 || !reflect.DeepEqual(accepted[0], original) {
		t.Fatalf("late duplicate rewrote original: %+v", accepted)
	}
	a.pages[""] = extension.Snapshot{ScanID: "after_late", Complete: true, Observations: []extension.Observation{a2}}
	result := reconcilePage(t, r, "source_a")
	if len(result.Accepted) != 0 || len(ingressEvents(t, db)) != 2 {
		t.Fatalf("late push rewound authoritative observation: %+v", result)
	}
	b1 := fixtureObservation(sourceB, "shared_item", "v1")
	b.pages[""] = extension.Snapshot{ScanID: "other_account", Complete: true, Observations: []extension.Observation{b1}}
	reconcilePage(t, r, "source_b")
	if len(ingressEvents(t, db)) != 3 {
		t.Fatal("source-local item/version collided across accounts")
	}
	a.pushed = extension.PushResult{Observations: []extension.Observation{b1}}
	if _, err = r.Push(ctx, "source_a", extension.Delivery{ID: "forged_source", ReceivedAt: ingressTime}); err == nil {
		t.Fatal("cross-source push accepted")
	}
	status := ingressStatus(t, r, "source_a")
	foundLoss := false
	for _, family := range status.Families {
		if family.Type == oneShotFamily {
			foundLoss = !family.ReDerivable && family.Loss != ""
		}
	}
	if !foundLoss {
		t.Fatalf("health/config inspection hides non-recoverable ingress: %+v", status)
	}
}

func TestDurableIngressReconcileDueSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	f.pages[""] = extension.Snapshot{ScanID: "first", Complete: true, Checkpoint: "complete_one", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	registerIngress(t, r, "source_a", source, f)
	initial := ingressStatus(t, r, "source_a")
	clock.Set(initial.NextDue)
	results, err := r.ReconcileDue(ctx, 1)
	if err != nil || len(results) != 1 || !results[0].Complete {
		t.Fatalf("due scan: %+v %v", results, err)
	}
	complete := ingressStatus(t, r, "source_a")
	if !complete.NextDue.After(clock.Now()) {
		t.Fatalf("reconcile did not schedule next occurrence: %+v", complete)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, r = openIngress(t, path, clock)
	registerIngress(t, r, "source_a", source, f)
	reopened := ingressStatus(t, r, "source_a")
	if !reopened.NextDue.Equal(complete.NextDue) || reopened.Checkpoint != "complete_one" {
		t.Fatalf("restart reset reconcile cadence/checkpoint: %+v", reopened)
	}
	results, err = r.ReconcileDue(ctx, 1)
	if err != nil || len(results) != 0 {
		t.Fatalf("restart scanned before durable due time: %+v %v", results, err)
	}
	clock.Set(reopened.NextDue)
	f.pages[""] = extension.Snapshot{ScanID: "second", Complete: true, Checkpoint: "complete_two", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	results, err = r.ReconcileDue(ctx, 1)
	if err != nil || len(results) != 1 || len(results[0].Accepted) != 0 {
		t.Fatalf("scheduled unchanged state emitted events: %+v %v", results, err)
	}
	if scan := f.lastScan(t); scan.Checkpoint != "complete_one" {
		t.Fatalf("adapter missed last complete checkpoint: %+v", scan)
	}
	if got := len(ingressEvents(t, db)); got != 1 {
		t.Fatalf("scheduled replay events=%d", got)
	}
}

func TestIngressCommitBeforeAcknowledgementAndPendingRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conduit.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestIngressCrashHelper$")
	cmd.Env = append(os.Environ(), "CONDUIT_INGRESS_HELPER=1", "CONDUIT_INGRESS_DB="+path)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	// This private pipe is the durable-commit barrier. No transport ack has been
	// sent: the helper waits for an explicit input that the parent never sends.
	scanner := bufio.NewScanner(output)
	if !scanner.Scan() {
		t.Fatalf("missing commit barrier: %s", stderr.String())
	}
	var committed domain.AcceptedEvent
	if err = json.Unmarshal(scanner.Bytes(), &committed); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, path, clock)
	retry := committed.Event
	retry.ID = "retried_internal_id"
	retry.ReceivedAt = ingressTime.Add(time.Hour)
	accepted, added, err := r.Accept(ctx, "scope_a", retry)
	if err != nil || added || !reflect.DeepEqual(accepted, committed) {
		t.Fatalf("lost response duplicate unsafe: %+v %v %v", accepted, added, err)
	}
	pending, err := r.Pending(ctx, 0, 10)
	if err != nil || len(pending.Items) != 1 || pending.Items[0].Event.Event.ID != committed.Event.ID || pending.Items[0].ScopeID != "scope_a" {
		t.Fatalf("restart lost accepted-unrouted input: %+v %v", pending, err)
	}
	if err = db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error { return tx.MarkRouted(committed.Event.ID, "", "drop") }); err != nil {
		t.Fatal(err)
	}
	pending, err = r.Pending(ctx, 0, 10)
	if err != nil || len(pending.Items) != 0 {
		t.Fatalf("committed processing checkpoint replayed: %+v %v", pending, err)
	}
}
func TestIngressCrashHelper(t *testing.T) {
	if os.Getenv("CONDUIT_INGRESS_HELPER") == "" {
		return
	}
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, os.Getenv("CONDUIT_INGRESS_DB"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	event := fixtureObservation(source, "crash_item", "v1").Event
	accepted, added, err := r.Accept(context.Background(), source.ScopeID, event)
	if err != nil || !added {
		t.Fatal(accepted, added, err)
	}
	data, err := json.Marshal(accepted)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(data))
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestDurableIngressRejectsIdentityAndOwnershipDrift(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	observation := fixtureObservation(source, "a", "v1")
	f.pushed = extension.PushResult{Observations: []extension.Observation{observation}}
	if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "first", ReceivedAt: ingressTime}); err != nil {
		t.Fatal(err)
	}
	forged := observation
	forged.Event.ID = "different_delivery_event"
	forged.Event.DeliveryID = "different_canonical_delivery"
	f.pushed = extension.PushResult{Observations: []extension.Observation{forged}}
	if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "drift", ReceivedAt: ingressTime}); err == nil {
		t.Fatal("same item/version acquired another canonical delivery identity")
	}
	// Namespace ownership survives a fresh runtime registration map and cannot
	// silently move to another scope after a process restart/configuration reload.
	_, other := openIngress(t, path, clock)
	foreign := source
	foreign.ScopeID = "scope_b"
	if err := other.Register(ctx, "other_owner", foreign, newFixtureIngress(), time.Minute); err == nil {
		t.Fatal("source namespace registered with another scope")
	}
	reserved := newFixtureIngress()
	reserved.spec = extension.IngressSpec{Families: []extension.EventFamily{{Type: "core.ingress.forged", ReDerivable: true}}}
	if err := r.Register(ctx, "reserved", extension.Source{Namespace: "fixture/reserved", ScopeID: "scope_a"}, reserved, time.Minute); err == nil {
		t.Fatal("extension registered reserved core family")
	}
	if got := len(ingressEvents(t, db)); got != 1 {
		t.Fatalf("rejected identity/owner changed accepted events: %d", got)
	}
}

func TestDurableIngressInvalidPagesDoNotPoisonStage(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	a1, a2, a3 := fixtureObservation(source, "a", "v1"), fixtureObservation(source, "a", "v2"), fixtureObservation(source, "a", "v3")
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline", Observations: []extension.Observation{a1}}
	reconcilePage(t, r, "source_a")
	f.pages[""] = extension.Snapshot{ScanID: "next", NextCursor: "second", Checkpoint: "staged", Observations: []extension.Observation{a2}}
	reconcilePage(t, r, "source_a")
	for _, bad := range []extension.Snapshot{
		{ScanID: "next", NextCursor: "second", Checkpoint: "bad_repeat"},
		{ScanID: "next", Complete: true, Checkpoint: "bad_conflict", Observations: []extension.Observation{a2, a3}},
	} {
		f.pages["second"] = bad
		if _, err := r.Reconcile(ctx, "source_a"); err == nil {
			t.Fatal("malformed page accepted", bad)
		}
		status := ingressStatus(t, r, "source_a")
		if status.Cursor != "second" || status.ScanID != "next" || status.Checkpoint != "baseline" {
			t.Fatalf("bad page poisoned durable stage: %+v", status)
		}
		if len(ingressEvents(t, db)) != 1 {
			t.Fatal("bad page leaked domain input")
		}
	}
	f.pages["second"] = extension.Snapshot{ScanID: "next", Complete: true, Checkpoint: "complete"}
	result := reconcilePage(t, r, "source_a")
	if len(result.Accepted) != 1 || result.Accepted[0].Event.DeliveryID != "a/v2" {
		t.Fatalf("valid retry did not preserve original staged version: %+v", result)
	}
}

type blockedIngress struct {
	*fixtureIngress
	entered, release chan struct{}
	page             extension.Snapshot
}

func (f *blockedIngress) Reconcile(ctx context.Context, _ extension.Scan) (extension.Snapshot, error) {
	close(f.entered)
	select {
	case <-f.release:
		return f.page, nil
	case <-ctx.Done():
		return extension.Snapshot{}, ctx.Err()
	}
}
func TestDurableIngressStaleScanLeaseCannotPublish(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, first := openIngress(t, path, clock)
	_, second := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	held := &blockedIngress{fixtureIngress: newFixtureIngress(), entered: make(chan struct{}), release: make(chan struct{}), page: extension.Snapshot{ScanID: "old_scan", Complete: true, Observations: []extension.Observation{fixtureObservation(source, "a", "old")}}}
	if err := first.Register(ctx, "source_a", source, held, time.Minute); err != nil {
		t.Fatal(err)
	}
	newer := newFixtureIngress()
	newer.pages[""] = extension.Snapshot{ScanID: "new_scan", Complete: true, Checkpoint: "new_complete", Observations: []extension.Observation{fixtureObservation(source, "a", "new")}}
	registerIngress(t, second, "source_a", source, newer)
	var release sync.Once
	defer release.Do(func() { close(held.release) })
	done := make(chan error, 1)
	go func() { _, err := first.Reconcile(ctx, "source_a"); done <- err }()
	<-held.entered
	if err := second.RestartScan(ctx, "source_a", ""); !errors.Is(err, runtime.ErrIngressBusy) {
		t.Fatalf("live scan lease was reset: %v", err)
	}
	clock.Set(ingressTime.Add(2 * time.Minute))
	result := reconcilePage(t, second, "source_a")
	if !result.Complete {
		t.Fatal(result)
	}
	release.Do(func() { close(held.release) })
	if err := <-done; !errors.Is(err, runtime.ErrScanLeaseLost) {
		t.Fatalf("superseded provider committed: %v", err)
	}
	events := ingressEvents(t, db)
	if len(events) != 1 || events[0].Event.DeliveryID != "a/new" {
		t.Fatalf("stale scan leaked old event/state: %+v", events)
	}
	status := ingressStatus(t, second, "source_a")
	if status.Checkpoint != "new_complete" {
		t.Fatalf("stale callback changed completed checkpoint: %+v", status)
	}
}

// TestIngressDropsTheLeaseOfAHostThatIsGone: a host that stops or is killed
// with a scan in flight leaves the scan's lease in the store. The next host
// scans the source at once, and doesn't take the scan cut off for a failure of
// the provider (#1510).
func TestIngressDropsTheLeaseOfAHostThatIsGone(t *testing.T) {
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	for _, how := range []string{"stopped", "killed"} {
		t.Run(how, func(t *testing.T) {
			clock := &ingressClock{at: ingressTime}
			path := filepath.Join(t.TempDir(), "conduit.db")
			db, last := openIngress(t, path, clock)
			held := &blockedIngress{fixtureIngress: newFixtureIngress(), entered: make(chan struct{}), release: make(chan struct{}), page: extension.Snapshot{ScanID: "cut_off", Complete: true, Checkpoint: "late", Observations: []extension.Observation{fixtureObservation(source, "a", "old")}}}
			if err := last.Register(context.Background(), "source_a", source, held, time.Minute); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			done := make(chan error, 1)
			go func() { _, err := last.ReconcileSource(ctx, "source_a"); done <- err }()
			<-held.entered
			if how == "stopped" {
				stop()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("the scan the stop cut off: %v", err)
				}
			}

			_, next := openIngress(t, path, clock)
			f := newFixtureIngress()
			f.pages[""] = extension.Snapshot{ScanID: "next", Complete: true, Checkpoint: "next_complete", Observations: []extension.Observation{fixtureObservation(source, "a", "new")}}
			registerIngress(t, next, "source_a", source, f)
			if s := ingressStatus(t, next, "source_a"); s.LastError != "" || s.Failure != nil || s.NextDue.After(clock.Now()) {
				t.Fatalf("the scan cut off counts as a failure: %+v", s)
			}
			if result, err := next.ReconcileSource(context.Background(), "source_a"); err != nil || !result.Complete {
				t.Fatalf("the next host's scan: %+v, %v", result, err)
			}

			if how == "killed" { // its page, were it still to come, is refused
				close(held.release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if events := ingressEvents(t, db); len(events) != 1 || events[0].Event.DeliveryID != "a/new" || ingressStatus(t, next, "source_a").Checkpoint != "next_complete" {
				t.Fatalf("the scan cut off published: %+v", events)
			}
		})
	}
}

// TestIngressKeepsItsOwnScansLeaseOverAReload: a source registered again, as
// when its package restarts, may still have this host's own scan in flight.
func TestIngressKeepsItsOwnScansLeaseOverAReload(t *testing.T) {
	ctx := context.Background()
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), &ingressClock{at: ingressTime})
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	f.pages[""] = extension.Snapshot{ScanID: "own", Complete: true, Checkpoint: "own_complete"}
	registerIngress(t, r, "source_a", source, f)
	f.during = func() {
		r.Unregister("source_a")
		registerIngress(t, r, "source_a", source, newFixtureIngress())
		if _, err := r.ReconcileSource(ctx, "source_a"); !errors.Is(err, runtime.ErrIngressBusy) {
			t.Errorf("a second scan beside the first: %v", err)
		}
	}
	if result := reconcilePage(t, r, "source_a"); !result.Complete {
		t.Fatalf("the scan in flight over the reload: %+v", result)
	}
}

func TestIngressRawUnboundPendingRemainsVisible(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	event := domain.Event{ID: "unbound", Source: "fixture/unbound", Type: changedFamily, DeliveryID: "unbound", OccurredAt: ingressTime, ReceivedAt: ingressTime}
	if err := db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error { _, _, err := tx.AcceptEvent(event); return err }); err != nil {
		t.Fatal(err)
	}
	pending, err := r.Pending(ctx, 0, 10)
	if err != nil || len(pending.Items) != 1 {
		t.Fatal(pending, err)
	}
	if pending.Items[0].ScopeID != "" || pending.Items[0].Diagnostic != "unbound_scope" {
		t.Fatalf("unbound event acquired arbitrary scope: %+v", pending.Items[0])
	}
}

func TestIngressPendingIdentityConflictDoesNotHideIndependentWork(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	conflicted := fixtureObservation(source, "later_owned_elsewhere", "v1").Event
	if _, _, err := r.Accept(ctx, source.ScopeID, conflicted); err != nil {
		t.Fatal(err)
	}
	if err := db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "other_scope_owner", ScopeID: "scope_b", Kind: "fixture.work", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{*conflicted.CorrelationKey}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	independent := fixtureObservation(source, "independent", "v1").Event
	if _, _, err := r.Accept(ctx, source.ScopeID, independent); err != nil {
		t.Fatal(err)
	}
	pending, err := r.Pending(ctx, 0, 10)
	if err != nil {
		t.Fatalf("one identity conflict blocked independent pending enumeration: %v", err)
	}
	if len(pending.Items) != 2 {
		t.Fatalf("pending items disappeared: %+v", pending)
	}
	if pending.Items[0].Event.Event.ID != conflicted.ID || pending.Items[0].Diagnostic != "identity_conflict" {
		t.Fatalf("conflicting identity not surfaced safely: %+v", pending.Items[0])
	}
	if pending.Items[1].Event.Event.ID != independent.ID || pending.Items[1].ScopeID != source.ScopeID || pending.Items[1].Diagnostic != "" {
		t.Fatalf("independent pending event blocked/changed: %+v", pending.Items[1])
	}
}

func TestIngressPushBatchValidationRollsBackEveryEvent(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	valid := fixtureObservation(source, "valid", "v1")
	invalid := fixtureObservation(source, "invalid", "v1")
	invalid.Event.Source = "fixture/wrong_source"
	f.pushed = extension.PushResult{Observations: []extension.Observation{valid, invalid}}
	if accepted, err := r.Push(ctx, "source_a", extension.Delivery{ID: "bad_batch", ReceivedAt: ingressTime}); err == nil || len(accepted) != 0 {
		t.Fatalf("partially acknowledged invalid delivery: %+v %v", accepted, err)
	}
	if len(ingressEvents(t, db)) != 0 {
		t.Fatal("valid prefix leaked from rolled-back delivery")
	}
	f.pushed = extension.PushResult{Observations: []extension.Observation{valid}}
	accepted, err := r.Push(ctx, "source_a", extension.Delivery{ID: "retry_valid", ReceivedAt: ingressTime})
	if err != nil || len(accepted) != 1 || len(ingressEvents(t, db)) != 1 {
		t.Fatalf("rolled-back canonical checkpoint poisoned retry: %+v %v", accepted, err)
	}
}

func TestIngressAbsenceRetainsCanonicalCorrelationAndWork(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	key := domain.CorrelationKey{Source: source.Namespace, ExternalID: "thread_identity_not_item_id"}
	if err := db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "existing_work", ScopeID: source.ScopeID, Kind: "fixture.work", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{key}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	observation := fixtureObservation(source, "provider_row_42", "v1")
	observation.Event.CorrelationKey = &key
	observation.Event.WorkID = "existing_work"
	f.pages[""] = extension.Snapshot{ScanID: "with_item", Complete: true, Observations: []extension.Observation{observation}}
	reconcilePage(t, r, "source_a")
	f.pages[""] = extension.Snapshot{ScanID: "without_item", Complete: true}
	result := reconcilePage(t, r, "source_a")
	if len(result.Accepted) != 1 || result.Accepted[0].Event.Type != "core.ingress.absent" {
		t.Fatalf("absence not accepted: %+v", result)
	}
	absent := result.Accepted[0].Event
	if !reflect.DeepEqual(absent.CorrelationKey, &key) || absent.WorkID != "existing_work" {
		t.Fatalf("absence guessed provider item identity instead of canonical routing target: %+v", absent)
	}
	pending, err := r.Pending(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range pending.Items {
		if p.Event.Event.ID == absent.ID {
			found = true
			if p.ScopeID != source.ScopeID || p.Diagnostic != "" {
				t.Fatalf("absence lost authoritative scope: %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("absence missing from durable routing backlog")
	}
	if err := db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		work, err := tx.Work("existing_work")
		if err != nil {
			return err
		}
		if work.State != domain.WorkReady || !reflect.DeepEqual(work.CorrelationKeys, []domain.CorrelationKey{key}) {
			t.Fatalf("absence mutated Work outside route processing: %+v", work)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIngressExpiredGenerationRestartPreservesAuthoritativeState(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	a1, b1, a2 := fixtureObservation(source, "a", "v1"), fixtureObservation(source, "b", "v1"), fixtureObservation(source, "a", "v2")
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "last_complete", Observations: []extension.Observation{a1, b1}}
	reconcilePage(t, r, "source_a")
	f.pages[""] = extension.Snapshot{ScanID: "expired_generation", NextCursor: "expired_cursor", Checkpoint: "page_only", Observations: []extension.Observation{a2}}
	reconcilePage(t, r, "source_a")
	f.failure = errIngressFailure
	if _, err := r.Reconcile(ctx, "source_a"); err == nil {
		t.Fatal("expired provider generation did not fail")
	}
	f.failure = nil
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, r = openIngress(t, path, clock)
	registerIngress(t, r, "source_a", source, f)
	if err := r.RestartScan(ctx, "source_a", "wrong_generation"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale generation reset accepted: %v", err)
	}
	before := ingressStatus(t, r, "source_a")
	if before.ScanID != "expired_generation" || before.Cursor != "expired_cursor" || before.Checkpoint != "last_complete" {
		t.Fatalf("failed reset changed stage: %+v", before)
	}
	if err := r.RestartScan(ctx, "source_a", "expired_generation"); err != nil {
		t.Fatal(err)
	}
	after := ingressStatus(t, r, "source_a")
	if after.ScanID != "" || after.Cursor != "" || after.Checkpoint != "last_complete" || after.NextDue.After(clock.Now()) {
		t.Fatalf("reset discarded complete authority or cadence: %+v", after)
	}
	// Discarding a staged generation cannot erase its known canonical identity.
	drift := a2
	drift.Event.ID = "drift_after_reset"
	drift.Event.DeliveryID = "drift_after_reset"
	f.pushed = extension.PushResult{Observations: []extension.Observation{drift}}
	if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "drift_after_reset", ReceivedAt: ingressTime}); err == nil {
		t.Fatal("reset forgot canonical item/version identity")
	}
	f.pages[""] = extension.Snapshot{ScanID: "replacement", Complete: true, Checkpoint: "new_complete", Observations: []extension.Observation{a1, b1}}
	result := reconcilePage(t, r, "source_a")
	if !result.Complete || len(result.Accepted) != 0 || len(ingressEvents(t, db)) != 2 {
		t.Fatalf("restart lost previous snapshot and repeated/missed changes: %+v", result)
	}
}

func TestIngressMalformedPartialDoesNotPoisonCanonicalLedger(t *testing.T) {
	for _, invalid := range []string{"timestamp", "schema", "explicit_null"} {
		t.Run(invalid, func(t *testing.T) {
			ctx := context.Background()
			clock := &ingressClock{at: ingressTime}
			db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
			source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
			f := newFixtureIngress()
			registerIngress(t, r, "source_a", source, f)
			valid := fixtureObservation(source, "a", "v1")
			bad := valid
			switch invalid {
			case "timestamp":
				bad.Event.OccurredAt = time.Time{}
			case "schema":
				bad.Event.Data.Schema = "invalid"
			case "explicit_null":
				bad.Event.Data = domain.Payload{Data: []byte("null")}
				valid.Event.Data = domain.Payload{}
			}
			f.pages[""] = extension.Snapshot{ScanID: "retryable", NextCursor: "second", Checkpoint: "bad_page", Observations: []extension.Observation{bad}}
			if _, err := r.Reconcile(ctx, "source_a"); err == nil {
				t.Fatal("malformed incomplete page accepted")
			}
			status := ingressStatus(t, r, "source_a")
			if status.ScanID != "" || status.Cursor != "" || status.Checkpoint != "" {
				t.Fatalf("invalid page persisted staging/checkpoint: %+v", status)
			}
			f.pages[""] = extension.Snapshot{ScanID: "retryable", Complete: true, Checkpoint: "corrected", Observations: []extension.Observation{valid}}
			result := reconcilePage(t, r, "source_a")
			if !result.Complete || len(result.Accepted) != 1 || len(ingressEvents(t, db)) != 1 {
				t.Fatalf("invalid page poisoned corrected same item/version: %+v", result)
			}
		})
	}
}

func TestIngressDurableRegistrationNameCannotChangeNamespace(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	registerIngress(t, r, "same_name", extension.Source{Namespace: "fixture/original", ScopeID: "scope_a"}, newFixtureIngress())
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, fresh := openIngress(t, path, clock)
	if err := fresh.Register(ctx, "same_name", extension.Source{Namespace: "fixture/replacement", ScopeID: "scope_a"}, newFixtureIngress(), time.Minute); !errors.Is(err, runtime.ErrIngressNameTaken) || !errors.Is(err, extension.ErrConflict) {
		t.Fatalf("durable registration name changed namespace: %v", err)
	}
}

// A renamed configuration entry keeps its namespace and Scope; its stored
// source and checkpoint move to the new name instead of failing to register.
func TestIngressRenamedEntryKeepsStoredSource(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/renamed", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "slack/scope_a/support", source, f)
	f.pushed = extension.PushResult{Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	if _, err := r.Push(ctx, "slack/scope_a/support", extension.Delivery{ID: "first", ReceivedAt: ingressTime}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, renamed := openIngress(t, path, clock)
	registerIngress(t, renamed, "slack/scope_a/slack", source, newFixtureIngress())
	if got := ingressStatus(t, renamed, "slack/scope_a/slack"); got.Source != source {
		t.Fatalf("renamed source = %+v", got.Source)
	}
	if got := len(ingressEvents(t, db)); got != 1 {
		t.Fatalf("rename changed accepted events: %d", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// The old name is released: it may now name another source.
	_, again := openIngress(t, path, clock)
	registerIngress(t, again, "slack/scope_a/support", extension.Source{Namespace: "fixture/other", ScopeID: "scope_a"}, newFixtureIngress())
}

// An entry moved to another Scope keeps its namespace: once the entry the
// store names is gone from the generation, the namespace, its checkpoint
// and history pass to the moved entry, and its Events go to the new Scope
// (#1090). A registration that still holds the namespace refuses another.
func TestIngressMovedEntryTakesItsNamespaceToTheNewScope(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	source := extension.Source{Namespace: "fixture/moved", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "github/scope_a/repo", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "before_move", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	if result := reconcilePage(t, r, "github/scope_a/repo"); !result.Complete || len(result.Accepted) != 1 {
		t.Fatalf("baseline: %+v", result)
	}
	moved := source
	moved.ScopeID = "scope_b"
	// Negative control: while the old entry is registered, the namespace
	// stays its own.
	if err := r.Register(ctx, "github/scope_b/repo", moved, newFixtureIngress(), time.Minute); !errors.Is(err, runtime.ErrIngressNamespaceOwned) || !errors.Is(err, extension.ErrConflict) {
		t.Fatalf("namespace taken from a live registration: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, _ = openIngress(t, path, clock)
	var moves []runtime.IngressMove
	// Negative control: a generation that still declares the old entry
	// keeps the namespace its own.
	held, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: func() map[string]string {
		return map[string]string{"github/scope_a/repo": source.Namespace, "github/scope_b/repo": source.Namespace}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := held.Register(ctx, "github/scope_b/repo", moved, newFixtureIngress(), time.Minute); !errors.Is(err, runtime.ErrIngressNamespaceOwned) {
		t.Fatalf("namespace taken from a declared entry: %v", err)
	}
	declared := func() map[string]string { return map[string]string{"github/scope_b/repo": source.Namespace} }
	after, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: declared, Moved: func(m runtime.IngressMove) { moves = append(moves, m) }})
	if err != nil {
		t.Fatal(err)
	}
	g := newFixtureIngress()
	registerIngress(t, after, "github/scope_b/repo", moved, g)
	want := runtime.IngressMove{Namespace: "fixture/moved", From: "github/scope_a/repo", To: "github/scope_b/repo", FromScope: "scope_a", ToScope: "scope_b"}
	if len(moves) != 1 || moves[0] != want {
		t.Fatalf("moves = %+v", moves)
	}
	status := ingressStatus(t, after, "github/scope_b/repo")
	if status.Source != moved || status.Checkpoint != "before_move" {
		t.Fatalf("moved source = %+v", status)
	}
	g.pushed = extension.PushResult{Observations: []extension.Observation{fixtureObservation(moved, "a", "v2")}}
	accepted, err := after.Push(ctx, "github/scope_b/repo", extension.Delivery{ID: "after_move", ReceivedAt: ingressTime})
	if err != nil || len(accepted) != 1 || accepted[0].ScopeID != "scope_b" {
		t.Fatalf("delivery after the move = %+v, %v", accepted, err)
	}
	// The old name is released, and registering the moved entry again is
	// no further move.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, _ = openIngress(t, path, clock)
	again, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: declared, Moved: func(m runtime.IngressMove) { moves = append(moves, m) }})
	if err != nil {
		t.Fatal(err)
	}
	registerIngress(t, again, "github/scope_b/repo", moved, newFixtureIngress())
	registerIngress(t, again, "github/scope_a/repo", extension.Source{Namespace: "fixture/other", ScopeID: "scope_a"}, newFixtureIngress())
	if len(moves) != 1 {
		t.Fatalf("moves after re-registering = %+v", moves)
	}
}

// A scan the old entry had in flight loses its lease when its namespace
// moves, so none of its pages is accepted into the old Scope.
func TestIngressMoveFencesTheOldEntrysScan(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: func() map[string]string { return map[string]string{"new": "fixture/fenced"} }})
	if err != nil {
		t.Fatal(err)
	}
	source := extension.Source{Namespace: "fixture/fenced", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "old", source, f)
	moved := source
	moved.ScopeID = "scope_b"
	f.pages[""] = extension.Snapshot{ScanID: "in_flight", Complete: true, Checkpoint: "old_page", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	f.during = func() {
		r.Unregister("old")
		if err := r.Register(ctx, "new", moved, newFixtureIngress(), time.Minute); err != nil {
			t.Error(err)
		}
	}
	result, _ := r.Reconcile(ctx, "old")
	if len(result.Accepted) != 0 || len(ingressEvents(t, db)) != 0 {
		t.Fatalf("old entry's page accepted after the move: %+v", result)
	}
	if status := ingressStatus(t, r, "new"); status.Checkpoint == "old_page" {
		t.Fatalf("old entry's page advanced the checkpoint: %+v", status)
	}
}

// An entry pointed at another account keeps its name: once nothing declares
// the old namespace, the name passes to the new source, across restarts,
// and each account keeps its own checkpoint and history (#1194).
func TestIngressNamePassesToAnotherNamespace(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	a := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	b := extension.Source{Namespace: "fixture/account-b", ScopeID: "scope_a"}
	var db *sqlite.Store
	var reassigned []runtime.IngressReassignment
	// start opens the store as a daemon started on a generation does.
	start := func(declared map[string]string) *runtime.Ingress {
		t.Helper()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		db, _ = openIngress(t, path, clock)
		r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{
			Declared:   func() map[string]string { return declared },
			Reassigned: func(x runtime.IngressReassignment) { reassigned = append(reassigned, x) },
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// read registers the source and accepts one more item of it.
	read := func(r *runtime.Ingress, name string, source extension.Source, version, before string) {
		t.Helper()
		f := newFixtureIngress()
		registerIngress(t, r, name, source, f)
		if got := ingressStatus(t, r, name); got.Source != source || got.Checkpoint != before {
			t.Fatalf("%s registered as %+v, want checkpoint %q", name, got, before)
		}
		f.pages[""] = extension.Snapshot{ScanID: version, Complete: true, Checkpoint: version, Observations: []extension.Observation{fixtureObservation(source, "item", version)}}
		if result := reconcilePage(t, r, name); !result.Complete || len(result.Accepted) != 1 || result.Accepted[0].Event.Source != source.Namespace {
			t.Fatalf("%s read %+v", name, result)
		}
	}
	read(start(map[string]string{"chat": a.Namespace}), "chat", a, "a1", "")

	// Negative control: an entry still declares the old namespace.
	r := start(map[string]string{"chat": b.Namespace, "other": a.Namespace})
	if err := r.Register(ctx, "chat", b, newFixtureIngress(), time.Minute); !errors.Is(err, runtime.ErrIngressNameTaken) {
		t.Fatalf("name taken from a declared namespace: %v", err)
	}
	if len(reassigned) != 0 {
		t.Fatalf("reassigned by a refusal: %+v", reassigned)
	}

	read(start(map[string]string{"chat": b.Namespace}), "chat", b, "b1", "")
	if len(reassigned) != 1 || reassigned[0] != (runtime.IngressReassignment{Name: "chat", From: a, To: b}) {
		t.Fatalf("reassigned = %+v", reassigned)
	}

	// a comes back under another name. Its stored state still says "chat",
	// which is b's now and stays so.
	both := map[string]string{"chat": b.Namespace, "other": a.Namespace}
	r = start(both)
	read(r, "other", a, "a2", "a1")
	read(r, "chat", b, "b2", "b1")
	third := extension.Source{Namespace: "fixture/account-c", ScopeID: "scope_a"}
	r = start(both)
	if err := r.Register(ctx, "chat", third, newFixtureIngress(), time.Minute); !errors.Is(err, runtime.ErrIngressNameTaken) {
		t.Fatalf("a's return released the name b holds: %v", err)
	}

	// And under its first name.
	read(start(map[string]string{"chat": a.Namespace}), "chat", a, "a3", "a2")
}

// An account that returns in another Scope, under another name, takes its
// namespace back although its old name is declared: for another account.
func TestIngressReturnsToAnotherScopeAfterItsNamePassed(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	declared := map[string]string{"chat": "fixture/account-a"}
	r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: func() map[string]string { return declared }})
	if err != nil {
		t.Fatal(err)
	}
	registerIngress(t, r, "chat", extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}, newFixtureIngress())
	r.Unregister("chat")
	declared = map[string]string{"chat": "fixture/account-b"}
	registerIngress(t, r, "chat", extension.Source{Namespace: "fixture/account-b", ScopeID: "scope_a"}, newFixtureIngress())
	declared = map[string]string{"chat": "fixture/account-b", "other": "fixture/account-a"}
	registerIngress(t, r, "other", extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_b"}, newFixtureIngress())
	if got := ingressStatus(t, r, "other"); got.Source.ScopeID != "scope_b" {
		t.Fatalf("returned source = %+v", got)
	}
}

// A scan the old account had in flight loses its lease when its name passes
// on, so its page is neither accepted nor moves the checkpoint.
func TestIngressReassignmentFencesTheOldAccountsScan(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	declared := map[string]string{"chat": "fixture/account-a"}
	r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{Declared: func() map[string]string { return declared }})
	if err != nil {
		t.Fatal(err)
	}
	a := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "chat", a, f)
	f.pages[""] = extension.Snapshot{ScanID: "in_flight", Complete: true, Checkpoint: "late", Observations: []extension.Observation{fixtureObservation(a, "item", "v1")}}
	f.during = func() {
		r.Unregister("chat")
		declared = map[string]string{"chat": "fixture/account-b"}
		if err := r.Register(context.Background(), "chat", extension.Source{Namespace: "fixture/account-b", ScopeID: "scope_a"}, newFixtureIngress(), time.Minute); err != nil {
			t.Error(err)
		}
	}
	if _, err := r.Reconcile(context.Background(), "chat"); !errors.Is(err, runtime.ErrScanLeaseLost) || len(ingressEvents(t, db)) != 0 {
		t.Fatalf("old account's page after the name passed on: %v", err)
	}
	r.Unregister("chat")
	declared = map[string]string{"chat": a.Namespace}
	registerIngress(t, r, "chat", a, newFixtureIngress())
	if got := ingressStatus(t, r, "chat"); got.Checkpoint != "" {
		t.Fatalf("late page moved the checkpoint: %+v", got)
	}
}

func TestIngressReconcileDueFairnessPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	path := filepath.Join(t.TempDir(), "conduit.db")
	db, r := openIngress(t, path, clock)
	sourceA := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	sourceB := extension.Source{Namespace: "fixture/account-b", ScopeID: "scope_b"}
	a, b := newFixtureIngress(), newFixtureIngress()
	a.pages[""] = extension.Snapshot{ScanID: "long_scan", NextCursor: "second", Observations: []extension.Observation{fixtureObservation(sourceA, "a", "v1")}}
	a.pages["second"] = extension.Snapshot{ScanID: "long_scan", NextCursor: "third"}
	b.pages[""] = extension.Snapshot{ScanID: "short_scan", Complete: true, Checkpoint: "peer_complete", Observations: []extension.Observation{fixtureObservation(sourceB, "b", "v1")}}
	registerIngress(t, r, "a_first", sourceA, a)
	registerIngress(t, r, "b_second", sourceB, b)
	first, err := r.ReconcileDue(ctx, 1)
	if err != nil || len(first) != 1 {
		t.Fatal(first, err)
	}
	if ingressStatus(t, r, "a_first").Cursor != "second" {
		t.Fatal("first bounded poll did not stage first source")
	}
	if len(b.calls) != 0 {
		t.Fatal("poll exceeded page limit")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, r = openIngress(t, path, clock)
	registerIngress(t, r, "a_first", sourceA, a)
	registerIngress(t, r, "b_second", sourceB, b)
	second, err := r.ReconcileDue(ctx, 1)
	if err != nil || len(second) != 1 {
		t.Fatal(second, err)
	}
	if ingressStatus(t, r, "b_second").Checkpoint != "peer_complete" {
		t.Fatal("restarted fixed-clock poll starved due peer behind paginated source")
	}
	if ingressStatus(t, r, "a_first").Cursor != "second" {
		t.Fatal("second poll selected first source again instead of due peer")
	}
}

func TestIngressAbsentPayloadSurvivesCompleteAndStagedReopen(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged_%v", staged), func(t *testing.T) {
			clock := &ingressClock{at: ingressTime}
			path := filepath.Join(t.TempDir(), "conduit.db")
			db, r := openIngress(t, path, clock)
			source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
			f := newFixtureIngress()
			registerIngress(t, r, "source_a", source, f)
			observation := fixtureObservation(source, "no_payload", "v1")
			observation.Event.Data = domain.Payload{}
			if staged {
				f.pages[""] = extension.Snapshot{ScanID: "no_payload", NextCursor: "second", Observations: []extension.Observation{observation}}
				result := reconcilePage(t, r, "source_a")
				if len(result.Accepted) != 0 {
					t.Fatal("partial page published")
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, r = openIngress(t, path, clock)
				registerIngress(t, r, "source_a", source, f)
				f.pages["second"] = extension.Snapshot{ScanID: "no_payload", Complete: true}
			} else {
				f.pages[""] = extension.Snapshot{ScanID: "no_payload", Complete: true, Observations: []extension.Observation{observation}}
			}
			result := reconcilePage(t, r, "source_a")
			if !result.Complete || len(result.Accepted) != 1 {
				t.Fatalf("absent payload rejected after persistence: %+v", result)
			}
			event := ingressEvents(t, db)[0].Event
			if event.Data.Schema != "" || len(event.Data.Data) != 0 {
				t.Fatalf("absent payload became literal null: %+v", event.Data)
			}
		})
	}
}

// A failed page keeps what the provider reported: its class, its code and
// a bounded message, in ingress state and in doctor. Only authored errors
// are quoted; an unauthored error's own text is never recorded.
func TestIngressProviderFailureKeepsItsCause(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		timeout time.Duration
		want    runtime.IngressFailure
	}{
		// An already-expired page deadline: the fixture sees ctx done at once.
		{"timeout", nil, time.Nanosecond, runtime.IngressFailure{Class: "timeout", Code: "timeout", Message: "no answer within 1ns"}},
		{"cancelled", context.Canceled, 0, runtime.IngressFailure{Class: "cancelled", Code: "cancelled"}},
		{"transport", fmt.Errorf("call: %w", protocol.ErrTransport), 0, runtime.IngressFailure{Class: "transport", Code: "transport_closed", Message: "the package's connection closed during the call"}},
		{"protocol", protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight"), 0, runtime.IngressFailure{Class: "protocol", Code: "overloaded", Message: "too many requests in flight"}},
		{"provider's own, spelled as the protocol's", &extension.OperationError{Code: protocol.CodeNotFound, Message: "no such project"}, 0, runtime.IngressFailure{Class: "provider", Code: "not_found", Message: "no such project"}},
		{"provider", &extension.OperationError{Code: "github_http_502", Message: "GitHub answered 502\nBad Gateway"}, 0, runtime.IngressFailure{Class: "provider", Code: "github_http_502", Message: "GitHub answered 502 Bad Gateway"}},
		{"long", &extension.OperationError{Code: "upstream", Message: strings.Repeat("x", 1000)}, 0, runtime.IngressFailure{Class: "provider", Code: "upstream", Message: strings.Repeat("x", 256)}},
		{"unauthored", errors.New("fixture scan unavailable: token=abc"), 0, runtime.IngressFailure{Class: "unauthored", Code: "internal", Message: "unauthored error; the extension's log has its detail"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clock := &ingressClock{at: ingressTime}
			db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
			r, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{PageTimeout: tc.timeout})
			if err != nil {
				t.Fatal(err)
			}
			f := newFixtureIngress()
			f.failure = tc.err
			registerIngress(t, r, "source_a", extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}, f)
			result, err := r.Reconcile(ctx, "source_a")
			if !errors.Is(err, runtime.ErrIngressProvider) || result.ErrorCode != "provider_failed" || result.Failure == nil || *result.Failure != tc.want {
				t.Fatalf("result %+v (failure %+v), err %v; want %+v", result, result.Failure, err, tc.want)
			}
			// A pushed delivery's failure says the same.
			if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "pushed", ReceivedAt: ingressTime}); !errors.Is(err, runtime.ErrIngressProvider) || !strings.HasSuffix(err.Error(), ": "+tc.want.String()) || strings.Contains(err.Error(), "token=abc") {
				t.Fatalf("push: %v; want its cause, %s", err, tc.want)
			}
			status := ingressStatus(t, r, "source_a")
			if status.LastError != "provider_failed" || status.Failure == nil || *status.Failure != tc.want {
				t.Fatalf("status %+v (failure %+v); want %+v", status, status.Failure, tc.want)
			}
			var lag runtime.Check
			for _, c := range runtime.Diagnose(ctx, db, clock.Now(), runtime.DoctorOptions{Ingress: r}) {
				if c.Name == "reconcile_lag" {
					lag = c
				}
			}
			if lag.Code != "scan_failing" || len(lag.Items) != 1 || !strings.Contains(lag.Items[0], "provider_failed: "+tc.want.String()) || strings.Contains(lag.Items[0], "token=abc") {
				t.Fatalf("doctor reconcile_lag: %+v", lag)
			}

			// A page that succeeds clears the cause with the code.
			f.failure = nil
			f.pages[""] = extension.Snapshot{ScanID: "scan", Complete: true, Checkpoint: "done"}
			clock.Set(clock.Now().Add(time.Hour))
			r2, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{})
			if err != nil {
				t.Fatal(err)
			}
			registerIngress(t, r2, "source_a", extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}, f)
			reconcilePage(t, r2, "source_a")
			if s := ingressStatus(t, r2, "source_a"); s.LastError != "" || s.Failure != nil {
				t.Fatalf("recovered source kept its failure: %+v", s)
			}
		})
	}
}

// A source its package stopped is unregistered: the runtime no longer
// reconciles it, and registering the name again (the package started once
// more) resumes from the checkpoint the store kept. The negative control:
// registering a name still registered is a conflict.
func TestIngressUnregisterResumesOnRegister(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline_checkpoint", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	reconcilePage(t, r, "source_a")
	if err := r.Register(ctx, "source_a", source, f, time.Minute); !errors.Is(err, extension.ErrConflict) {
		t.Fatalf("registering a registered name: %v", err)
	}
	r.Unregister("source_a")
	r.Unregister("never_registered")
	if _, err := r.Reconcile(ctx, "source_a"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("reconciled an unregistered source: %v", err)
	}
	registerIngress(t, r, "source_a", source, f)
	if status := ingressStatus(t, r, "source_a"); status.Checkpoint != "baseline_checkpoint" {
		t.Fatalf("re-registered source lost its checkpoint: %+v", status)
	}
}

// deadlineStore records whether each transaction ran under a deadline.
type deadlineStore struct {
	storage.Store
	deadlines []bool
}

func (s *deadlineStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	_, ok := ctx.Deadline()
	s.deadlines = append(s.deadlines, ok)
	return s.Store.Transact(ctx, g, fn)
}

// deadlineIngress records whether its push ran under a deadline.
type deadlineIngress struct {
	*fixtureIngress
	deadline bool
}

func (d *deadlineIngress) Push(ctx context.Context, src extension.Source, del extension.Delivery) (extension.PushResult, error) {
	_, d.deadline = ctx.Deadline()
	return d.fixtureIngress.Push(ctx, src, del)
}

// The page timeout bounds the adapter's push, not the acceptance after it:
// a large delivery the provider has answered is accepted under the
// caller's context, so a slow store write is never cut off by the
// provider's budget and answered as a failure the sender would retry.
func TestIngressPageTimeoutBoundsOnlyThePush(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	store := &deadlineStore{Store: db}
	r, err := runtime.NewIngress(store, clock.Now, runtime.IngressOptions{PageTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := &deadlineIngress{fixtureIngress: newFixtureIngress()}
	if err := r.Register(context.Background(), "source_a", source, f, time.Minute); err != nil {
		t.Fatal(err)
	}
	f.pushed = extension.PushResult{Observations: []extension.Observation{fixtureObservation(source, "item", "v1")}}
	store.deadlines = nil
	if _, err := r.Push(context.Background(), "source_a", extension.Delivery{ID: "push_v1", ReceivedAt: ingressTime}); err != nil {
		t.Fatal(err)
	}
	if !f.deadline {
		t.Fatal("the push ran without the page timeout")
	}
	if len(store.deadlines) == 0 || slices.Contains(store.deadlines, true) {
		t.Fatalf("acceptance ran under the page timeout: %v", store.deadlines)
	}
}

// TestIngressMarksARevisedItem: an Event says whether another version of its
// item was accepted before, by either transport and across an absence; the
// source's own word for it is not taken.
func TestIngressMarksARevisedItem(t *testing.T) {
	ctx := context.Background()
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), &ingressClock{at: ingressTime})
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	scan := 0
	reconcile := func(os ...extension.Observation) []domain.AcceptedEvent {
		t.Helper()
		scan++
		f.pages[""] = extension.Snapshot{ScanID: fmt.Sprint("scan_", scan), Complete: true, Observations: os}
		var changed []domain.AcceptedEvent
		for _, a := range reconcilePage(t, r, "source_a").Accepted {
			if a.Event.Type == changedFamily {
				changed = append(changed, a)
			}
		}
		return changed
	}
	push := func(o extension.Observation) []domain.AcceptedEvent {
		t.Helper()
		f.pushed = extension.PushResult{Observations: []extension.Observation{o}}
		got, err := r.Push(ctx, "source_a", extension.Delivery{ID: "d", ReceivedAt: ingressTime})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(what string, got []domain.AcceptedEvent, want bool) {
		t.Helper()
		if len(got) != 1 || got[0].Event.Revises != want {
			t.Fatalf("%s: want one Event with Revises %v: %+v", what, want, got)
		}
	}
	version := func(item, v string) extension.Observation { return fixtureObservation(source, item, v) }
	claims := version("a", "v1")
	claims.Event.Revises = true
	check("first seen by a scan, whatever the source says", reconcile(claims), false)
	check("changed", reconcile(version("a", "v2")), true)
	check("the first version again", push(version("a", "v1")), false)
	check("first seen by a push", push(version("b", "v1")), false)
	check("changed since the push", reconcile(version("a", "v2"), version("b", "v2")), true)
	reconcile(version("a", "v2")) // b is absent
	check("listed again, changed", reconcile(version("a", "v2"), version("b", "v3")), true)

	// An item whose key changed is new to the new key's owner, once.
	rekeyed := func(v string) extension.Observation {
		o := version("a", v)
		o.Event.CorrelationKey = &domain.CorrelationKey{Source: source.Namespace, ExternalID: "elsewhere"}
		return o
	}
	check("first seen under another key", push(rekeyed("v4")), false)
	check("changed under that key", push(rekeyed("v5")), true)
	check("changed under its own", push(version("a", "v6")), true)

	// An item accepted before first versions were kept is known by its head.
	reconcile(version("a", "v2"), version("b", "v3"), version("c", "v1"))
	ns := fmt.Sprintf("core.ingress.%x", sha256.Sum256(fmt.Appendf(nil, "%d:%s", len(source.Namespace), source.Namespace)))
	if err := db.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		rows, err := tx.List(ns, "item/")
		if err != nil {
			return err
		}
		if len(rows) != 4 {
			return fmt.Errorf("%d first versions kept, want 4", len(rows))
		}
		for _, row := range rows {
			if err := tx.Delete(ns, row.Key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check("changed since the upgrade", push(version("c", "v2")), true)
	check("rekeyed since the upgrade", push(rekeyed("v7")), false)

	// Only an observation revises an item.
	e := version("z", "v1").Event
	e.Revises = true
	if a, _, err := r.Accept(ctx, "scope_a", e); err != nil || a.Event.Revises {
		t.Fatalf("a claimed revision was kept: %+v %v", a, err)
	}
}

// An Event keeps the RouteOnly its item's version was first accepted with. The
// source says it by its config as that stands, so another answer about a version
// already accepted is no other observation of it, by either transport.
func TestIngressKeepsWhetherOnlyARouteMayTakeAnEvent(t *testing.T) {
	ctx := context.Background()
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), &ingressClock{at: ingressTime})
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	version := func(item, v string, only bool) extension.Observation {
		o := fixtureObservation(source, item, v)
		o.Event.RouteOnly = only
		return o
	}
	push := func(o extension.Observation) (domain.AcceptedEvent, bool) {
		t.Helper()
		f.pushed = extension.PushResult{Observations: []extension.Observation{o}}
		got, err := r.Push(ctx, "source_a", extension.Delivery{ID: "d", ReceivedAt: ingressTime})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			return domain.AcceptedEvent{}, false
		}
		return got[0], true
	}
	for item, first := range map[string]bool{"a": true, "b": false} {
		if a, ok := push(version(item, "v1", first)); !ok || a.Event.RouteOnly != first {
			t.Fatalf("%s: accepted %v as %+v, want RouteOnly %v", item, ok, a.Event, first)
		}
	}
	f.pages[""] = extension.Snapshot{ScanID: "scan", Complete: true, Observations: []extension.Observation{version("a", "v1", false), version("b", "v1", true)}}
	for _, a := range reconcilePage(t, r, "source_a").Accepted {
		if a.Event.Type == changedFamily && a.Event.RouteOnly != strings.HasPrefix(a.Event.DeliveryID, "a/") {
			t.Fatalf("a scan changed what was accepted: %+v", a.Event)
		}
	}
	push(version("a", "v1", false))
	page, err := r.Pending(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, p := range page.Items {
		if e := p.Event.Event; e.Type == changedFamily {
			kept[e.DeliveryID] = e.RouteOnly
		}
	}
	a, b := version("a", "v1", true).Event.DeliveryID, version("b", "v1", false).Event.DeliveryID
	if len(kept) != 2 || !kept[a] || kept[b] {
		t.Fatalf("kept %v, want %s alone marked", kept, a)
	}
	if got, ok := push(version("a", "v2", false)); !ok || got.Event.RouteOnly {
		t.Fatalf("another version was accepted %v as %+v", ok, got.Event)
	}
}
