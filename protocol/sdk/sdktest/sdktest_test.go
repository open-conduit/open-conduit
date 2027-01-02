package sdktest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
	"github.com/open-conduit/open-conduit/storage"
)

func manifest() protocol.Manifest {
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"}, Provides: protocol.Provides{
		Families: []protocol.Family{{Type: "acme.thing.changed", ReDerivable: true}},
		Tasks:    []protocol.TaskDecl{{Name: "acme-sync", IntervalSeconds: 60}},
	}}
}

// task serves one task whose body the test supplies.
func task(fn func(ctx context.Context, h *sdk.Host) error) *sdk.Extension {
	return &sdk.Extension{Manifest: manifest(), Tasks: map[string]func(context.Context, *sdk.Host) error{"acme-sync": fn}}
}

func TestKVVersionsAndConflicts(t *testing.T) {
	var conflict, foreign error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		_, version, err := h.Get(ctx, "acme.things", "a")
		if err != nil {
			return err
		}
		if err := h.Commit(ctx, protocol.KVCommitParams{Checks: []protocol.KVCheck{{Namespace: "acme.things", Key: "a", Version: version}}, Puts: []protocol.KVPut{{Namespace: "acme.things", Key: "a", Value: []byte("2")}}}); err != nil {
			return err
		}
		// The same version again is stale now.
		conflict = h.Commit(ctx, protocol.KVCommitParams{Checks: []protocol.KVCheck{{Namespace: "acme.things", Key: "a", Version: version}}, Puts: []protocol.KVPut{{Namespace: "acme.things", Key: "a", Value: []byte("3")}}})
		foreign = h.Commit(ctx, protocol.KVCommitParams{Puts: []protocol.KVPut{{Namespace: "other", Key: "a", Value: []byte("x")}}})
		return nil
	}), sdktest.WithKV("acme.things", "a", []byte("1")))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(conflict, storage.ErrConflict) {
		t.Fatalf("stale version: %v", conflict)
	}
	if protocol.ErrorCode(foreign) != protocol.CodeUnauthorized {
		t.Fatalf("foreign namespace: %v", foreign)
	}
	if got := h.KV("acme.things"); string(got["a"]) != "2" {
		t.Fatalf("kv %q", got)
	}
	if len(h.Commits()) != 1 {
		t.Fatalf("commits %+v", h.Commits())
	}
}

// A key a Store transaction read that changes before it commits applies
// nothing and is storage.ErrTransient, which storage.Retry reruns over the
// new value; a conflict rereading cannot cure stays ErrConflict.
func TestStoreReadConflictIsTransient(t *testing.T) {
	var direct, retried error
	runs, moves := 0, 1
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		bump := func(tx storage.Tx) error {
			v, err := tx.Get("acme.things", "a")
			if err != nil {
				return err
			}
			if runs++; runs == 1 {
				// Another writer moves the key after this run read it.
				moves++
				if err := h.Commit(ctx, protocol.KVCommitParams{Puts: []protocol.KVPut{{Namespace: "acme.things", Key: "a", Value: []byte(fmt.Sprint(moves))}}}); err != nil {
					return err
				}
			}
			return tx.Put("acme.things", "a", append(v, '+'))
		}
		direct = sdk.NewStore(h).Transact(ctx, storage.Guard{}, bump)
		runs = 0
		retried = storage.Retry(sdk.NewStore(h), storage.RetryPolicy{Attempts: 2}).Transact(ctx, storage.Guard{}, bump)
		return nil
	}), sdktest.WithKV("acme.things", "a", []byte("1")))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(direct, storage.ErrTransient) || errors.Is(direct, storage.ErrConflict) {
		t.Fatalf("a moved read: %v, want ErrTransient", direct)
	}
	if retried != nil || runs != 2 {
		t.Fatalf("retried: %v after %d runs", retried, runs)
	}
	if got := h.KV("acme.things"); string(got["a"]) != "3+" {
		t.Fatalf("kv %q, want the rerun's write over the new value", got)
	}
}

func TestStateIsScoped(t *testing.T) {
	clock := conformance.NewClock()
	var works []domain.Work
	var events []domain.AcceptedEvent
	var secrets map[string]string
	var outside error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		var err error
		if works, err = h.Works(ctx, ""); err != nil {
			return err
		}
		if events, err = h.Events(ctx, 0, 10); err != nil {
			return err
		}
		if secrets, err = h.Secrets(ctx, "s1", "token", "absent"); err != nil {
			return err
		}
		_, outside = h.Secrets(ctx, "elsewhere", "token")
		return nil
	}), sdktest.WithClock(clock),
		sdktest.WithWorks(domain.Work{ID: "w1", ScopeID: "s1", Kind: "acme.thing"}),
		sdktest.WithEvents("s1", domain.Event{Type: "acme.thing.changed", Source: "acme/s1", DeliveryID: "d1"}),
		sdktest.WithSecrets("s1", map[string]string{"token": "t0ken"}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if len(works) != 1 || works[0].ID != "w1" {
		t.Fatalf("works %+v", works)
	}
	if len(events) != 1 || events[0].Sequence != 1 || !events[0].Event.ReceivedAt.Equal(clock.Now()) {
		t.Fatalf("events %+v", events)
	}
	if len(secrets) != 1 || secrets["token"] != "t0ken" {
		t.Fatalf("secrets %v", secrets)
	}
	if protocol.ErrorCode(outside) != protocol.CodeUnauthorized {
		t.Fatalf("unconfigured scope: %v", outside)
	}
}

// A binding the host says one of the extension's routes binds reports its
// unresolved secrets by name and code; any other binding is refused.
func TestUnresolvedBindingSecrets(t *testing.T) {
	var got []extension.UnresolvedSecret
	var other error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		var err error
		if got, err = h.UnresolvedBindingSecrets(ctx, "s1", "session", "model"); err != nil {
			return err
		}
		_, other = h.UnresolvedBindingSecrets(ctx, "s1", "other")
		return nil
	}), sdktest.WithUnresolvedBindingSecrets("s1", "session", extension.UnresolvedSecret{Name: "openrouter", Code: "unknown_secret"}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (extension.UnresolvedSecret{Name: "openrouter", Code: "unknown_secret"}) {
		t.Fatalf("unresolved %+v", got)
	}
	if protocol.ErrorCode(other) != protocol.CodeUnauthorized {
		t.Fatalf("another binding: %v", other)
	}
}

// The host keeps an Event once, whether it is its ID or its delivery that has
// been accepted before. One without a delivery ID is only known by its ID.
func TestAcceptsAnEventOnce(t *testing.T) {
	event := func(id domain.ID, delivery string) domain.Event {
		return domain.Event{ID: id, Type: "acme.thing.changed", Source: "acme", DeliveryID: delivery}
	}
	h := sdktest.New(t, task(nil), sdktest.WithEvents("eng", event("a", "1"), event("a", "2"), event("b", "1"), event("c", ""), event("d", ""), event("e", "2")))
	var got []domain.ID
	for _, a := range h.Events() {
		got = append(got, a.Event.ID)
	}
	if want := []domain.ID{"a", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
}

func TestAcceptRequiresAParentInScope(t *testing.T) {
	var root, wrongScope, added error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		e := protocol.Event{Type: "acme.thing.changed", Source: "acme/derived", DeliveryID: "x"}
		_, _, root = h.Accept(ctx, protocol.EventAcceptParams{ScopeID: "s1", Event: e})
		_, _, wrongScope = h.Accept(ctx, protocol.EventAcceptParams{ScopeID: "s2", Parent: "p1", Event: e})
		_, _, added = h.Accept(ctx, protocol.EventAcceptParams{ScopeID: "s1", Parent: "p1", Event: e, Records: []protocol.KVPut{{Namespace: "acme", Key: "x", Value: []byte("1")}}})
		return nil
	}), sdktest.WithEvents("s1", domain.Event{ID: "p1", Type: "acme.thing.changed", Source: "acme/s1", DeliveryID: "d1"}), sdktest.WithScopes(domain.Scope{ID: "s2"}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if protocol.ErrorCode(root) != protocol.CodeUnauthorized || protocol.ErrorCode(wrongScope) != protocol.CodeUnauthorized || added != nil {
		t.Fatalf("root %v, wrong scope %v, added %v", root, wrongScope, added)
	}
	if events := h.Events(); len(events) != 2 || events[1].Event.CausationID != "p1" || string(h.KV("acme")["x"]) != "1" {
		t.Fatalf("events %+v kv %q", events, h.KV("acme"))
	}
}

func TestArtifactsAndUndeclaredMethods(t *testing.T) {
	data := bytes.Repeat([]byte("a"), protocol.MaxChunkBytes+10)
	var ref domain.ArtifactRef
	var capture error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		var err error
		if ref, err = h.Artifact(ctx, "text/plain", data); err != nil {
			return err
		}
		capture = h.Capture(ctx, "", "acme_pass", sdktest.Start, nil) // no telemetry.capture permission
		return nil
	}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	arts := h.Artifacts()
	if len(arts) != 1 || arts[0].Ref != ref || !bytes.Equal(arts[0].Data, data) || ref.Size != int64(len(data)) {
		t.Fatalf("artifacts %+v", ref)
	}
	if protocol.ErrorCode(capture) != protocol.CodeUndeclared {
		t.Fatalf("capture without permission: %v", capture)
	}
}

// scanningTx is the negative control for the WorkEvents bound: a client
// that answers one Work's events by scanning the whole log through
// state.events and filtering on its own side, as sdk.Store did before
// state.work_events (#536).
type scanningTx struct{ storage.Tx }

func (t scanningTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	all, err := t.Events(after, 0)
	if err != nil {
		return nil, err
	}
	out := []domain.AcceptedEvent{}
	for _, a := range all {
		if (a.Event.WorkID == work || a.RoutedWorkID == work) && (limit <= 0 || len(out) < limit) {
			out = append(out, a)
		}
	}
	return out, nil
}

// workEventsRead reads work's events after a sequence through wrap(sdk.Store's
// transaction) over a log of 2,500 other events with work's three among
// them, and reports what came back and how many events the host sent.
func workEventsRead(t *testing.T, wrap func(storage.Tx) storage.Tx, after uint64, limit int) ([]domain.ID, int) {
	t.Helper()
	var events []domain.Event
	for i := range 2500 {
		work := domain.ID("other")
		if i == 10 || i == 1200 || i == 2400 {
			work = "thread"
		}
		events = append(events, domain.Event{ID: domain.ID(fmt.Sprintf("e-%d", i)), Type: "acme.thing.changed", Source: "acme", DeliveryID: fmt.Sprint(i), WorkID: work})
	}
	var got []domain.ID
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			list, err := wrap(tx).WorkEvents("thread", after, limit)
			for _, a := range list {
				got = append(got, a.Event.ID)
			}
			return err
		})
	}), sdktest.WithEvents("eng", events...))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	return got, h.EventsRead()
}

// sdk.Store reads one Work's events through state.work_events, so the host
// sends that Work's events and no others: the cost follows the Work, not
// the retained log (#536). The scanning client gets the same answer but
// fails the bound.
func TestStoreWorkEventsReadsOnlyTheWorksEvents(t *testing.T) {
	direct := func(tx storage.Tx) storage.Tx { return tx }
	for _, c := range []struct {
		after uint64
		limit int
		want  []domain.ID
	}{
		{0, 0, []domain.ID{"e-10", "e-1200", "e-2400"}},
		{11, 0, []domain.ID{"e-1200", "e-2400"}},
		{0, 2, []domain.ID{"e-10", "e-1200"}},
	} {
		got, read := workEventsRead(t, direct, c.after, c.limit)
		if !slices.Equal(got, c.want) {
			t.Fatalf("WorkEvents after %d limit %d: %v, want %v", c.after, c.limit, got, c.want)
		}
		if read > len(c.want) {
			t.Fatalf("WorkEvents after %d limit %d read %d events from the host, want at most %d", c.after, c.limit, read, len(c.want))
		}
	}
	got, read := workEventsRead(t, func(tx storage.Tx) storage.Tx { return scanningTx{tx} }, 0, 0)
	if want := []domain.ID{"e-10", "e-1200", "e-2400"}; !slices.Equal(got, want) {
		t.Fatalf("negative control answered %v, want %v", got, want)
	}
	if read <= 3 {
		t.Fatalf("negative control: scanning state.events read only %d events; the bound catches nothing", read)
	}
}

// So do one key's, one type's and one scope's, through state.events with the
// key, the type or the scopes (#1688, #1698).
func TestStoreEventsByKeyTypeAndScopeReadOnlyThose(t *testing.T) {
	var events []domain.Event
	for i := range 2500 {
		typ := "acme.thing.changed"
		if i%1250 == 10 {
			typ = "acme.thing.closed"
		}
		events = append(events, domain.Event{ID: domain.ID(fmt.Sprintf("e-%d", i)), Type: typ, Source: "acme", DeliveryID: fmt.Sprint(i),
			CorrelationKey: &domain.CorrelationKey{Source: "acme", ExternalID: fmt.Sprint(i % 1250)}})
		if i == 2000 {
			events[i].Source = "acme/two"
		}
	}
	for name, c := range map[string]struct {
		read func(storage.Tx) ([]domain.AcceptedEvent, error)
		want []domain.ID
	}{
		"a key": {func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.CorrelationEvents(domain.CorrelationKey{Source: "acme", ExternalID: "10"}, 0, 0)
		}, []domain.ID{"e-10", "e-1260"}},
		"a type": {func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.TypeEvents("acme.thing.closed", nil, 0, 0)
		}, []domain.ID{"e-10", "e-1260", "ops-1"}},
		"a type and a source": {func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.QueryEvents(storage.EventQuery{Type: "acme.thing.changed", Source: "acme/two", Limit: 10})
		}, []domain.ID{"e-2000"}},
		"a scope": {func(tx storage.Tx) ([]domain.AcceptedEvent, error) { return tx.ScopeEvents([]domain.ID{"ops"}, 0, 0) }, []domain.ID{"ops-1"}},
		"a type in a scope": {func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.TypeEvents("acme.thing.closed", []domain.ID{"ops"}, 0, 0)
		}, []domain.ID{"ops-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got []domain.ID
			h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
				return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
					list, err := c.read(tx)
					for _, a := range list {
						got = append(got, a.Event.ID)
					}
					return err
				})
			}), sdktest.WithEvents("eng", events...), sdktest.WithEvents("ops", domain.Event{ID: "ops-1", Type: "acme.thing.closed", Source: "acme", DeliveryID: "ops-1"}))
			if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) || h.EventsRead() != len(c.want) {
				t.Fatalf("read %v, %d events sent, want %v", got, h.EventsRead(), c.want)
			}
		})
	}
}

// storeReads reads through sdk.Store over 2,500 finished Work in s1 with
// three live among them: the live Work, the Work changed since a time in
// updated order, one Work by its key, one attempt by ID and the facets of
// the finished. It reports what came back and how many Work and Execution
// records the host sent.
func storeReads(t *testing.T, opts ...sdktest.Option) (live, changed []domain.ID, owner domain.ID, attempt domain.ID, facets storage.WorkFacets, read int) {
	t.Helper()
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	var works []domain.Work
	for i := range 2500 {
		state := domain.WorkCompleted
		if i == 10 || i == 1200 || i == 2400 {
			state = domain.WorkRunning
		}
		works = append(works, domain.Work{ID: domain.ID(fmt.Sprintf("w-%04d", i)), Kind: "acme.job", ScopeID: "s1", State: state,
			CorrelationKeys: []domain.CorrelationKey{{Source: "acme", ExternalID: fmt.Sprint(i)}},
			CreatedAt:       at.Add(time.Duration(i) * time.Second), UpdatedAt: at.Add(time.Duration(i) * time.Second)})
	}
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			ws, err := tx.LiveWorks()
			if err != nil {
				return err
			}
			for _, w := range ws {
				live = append(live, w.ID)
			}
			if ws, err = tx.QueryWorks(storage.WorkQuery{UpdatedSince: at.Add(2497 * time.Second), Order: storage.WorkUpdated}); err != nil {
				return err
			}
			for _, w := range ws {
				changed = append(changed, w.ID)
			}
			w, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: "acme", ExternalID: "1200"})
			if err != nil {
				return err
			}
			owner = w.ID
			x, err := tx.Execution("x-1200")
			if err != nil {
				return err
			}
			attempt = x.WorkID
			facets, err = tx.WorkFacets(storage.WorkQuery{States: []domain.WorkState{domain.WorkCompleted}, Limit: 1})
			return err
		})
	}), append([]sdktest.Option{sdktest.WithScopes(domain.Scope{ID: "s1"}), sdktest.WithWorks(works...), sdktest.WithExecutions(domain.Execution{ID: "x-1200", WorkID: "w-1200", Attempt: 1, State: domain.ExecutionRunning})}, opts...)...)
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	return live, changed, owner, attempt, facets, h.RecordsRead()
}

// sdk.Store's Work and attempt reads go through state.works' query and
// state.execution, so the host sends what each selects, not every Work
// ever made (#707), and a read selecting more than a page pages. A host
// that ignores the query (one that predates it) gets the same answers,
// and is the negative control: it fails the bound.
func TestStoreWorkReadsFollowWhatTheySelect(t *testing.T) {
	check := func(name string, live, changed []domain.ID, owner, attempt domain.ID, facets storage.WorkFacets) {
		t.Helper()
		if !slices.Equal(live, []domain.ID{"w-0010", "w-1200", "w-2400"}) || !slices.Equal(changed, []domain.ID{"w-2497", "w-2498", "w-2499"}) ||
			owner != "w-1200" || attempt != "w-1200" || facets.Count != 2497 || !slices.Equal(facets.ScopeIDs, []domain.ID{"s1"}) {
			t.Fatalf("%s: live %v changed %v owner %s attempt %s facets %+v", name, live, changed, owner, attempt, facets)
		}
	}
	live, changed, owner, attempt, facets, read := storeReads(t)
	check("indexed", live, changed, owner, attempt, facets)
	// The facets read every finished Work (2,497, three pages); the
	// rest read eight records.
	if read > 2497+8 {
		t.Fatalf("the reads took %d records from the host, want at most %d", read, 2497+8)
	}
	live, changed, owner, attempt, facets, read = storeReads(t, sdktest.WithUnqueriedWorks())
	check("unqueried", live, changed, owner, attempt, facets)
	if read <= 2497+8 {
		t.Fatalf("negative control: a host ignoring the query sent only %d records; the bound catches nothing", read)
	}
}

// sdk.Store reads every Event and every Work of more than one message holds,
// as the host sends them in pages bounded by their size (#1710). An extension
// that asks without pages is refused, not sent some of them. Under the race
// detector the rows are small and fit a message: it follows every read this
// makes, but every byte of 100 MiB of JSON took it most of a minute (#1821).
// make test-rerun runs this without it, at the size that needs pages.
func TestStoreReadsMoreEventsAndWorkThanAMessageHolds(t *testing.T) {
	const rows = 18
	size, refused := protocol.MaxMessageBytes/16, true
	if raceEnabled {
		size, refused = size/64, false
	}
	large := domain.Payload{Schema: "acme.v1", Data: json.RawMessage(`"` + strings.Repeat("x", size) + `"`)}
	var events []domain.Event
	var works []domain.Work
	for i := range rows {
		events = append(events, domain.Event{ID: domain.ID(fmt.Sprintf("e-%02d", i)), Type: "acme.thing.changed", Source: "acme", DeliveryID: fmt.Sprint(i), WorkID: "w-00", Data: large})
		works = append(works, domain.Work{ID: domain.ID(fmt.Sprintf("w-%02d", i)), Kind: "acme.job", ScopeID: "eng", State: domain.WorkReady, Context: large})
	}
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		for method, p := range map[string]protocol.StateParams{"state.events": {}, "state.work_events": {ID: "w-00"}, "state.works": {}} {
			if err := h.Call(ctx, method, p, nil); (err != nil) != refused || refused && protocol.ErrorCode(err) != protocol.CodeInvalid {
				t.Errorf("%s without pages: %v, want it refused as invalid: %v", method, err, refused)
			}
		}
		return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			for name, read := range map[string]func() ([]domain.AcceptedEvent, error){
				"Events":     func() ([]domain.AcceptedEvent, error) { return tx.Events(0, 0) },
				"TypeEvents": func() ([]domain.AcceptedEvent, error) { return tx.TypeEvents("acme.thing.changed", nil, 0, 0) },
				"WorkEvents": func() ([]domain.AcceptedEvent, error) { return tx.WorkEvents("w-00", 0, 0) },
			} {
				got, err := read()
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				if !slices.EqualFunc(got, events, func(a domain.AcceptedEvent, e domain.Event) bool { return a.Event.ID == e.ID }) {
					t.Errorf("%s read %d events, want all %d in order", name, len(got), rows)
				}
			}
			got, err := tx.ListWorks()
			if err == nil && !slices.EqualFunc(got, works, func(a, b domain.Work) bool { return a.ID == b.ID }) {
				t.Errorf("ListWorks read %d Work, want all %d in order", len(got), rows)
			}
			return err
		})
	}), sdktest.WithScopes(domain.Scope{ID: "eng"}), sdktest.WithEvents("eng", events...), sdktest.WithWorks(works...))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
}

// sdk.Store pages one Work's attempts by number through state.executions, so
// the host sends those asked for, however many the Work has had, and every one
// of more than fit a message when all are (#1700). A host that predates the
// pages sends them all whatever it is asked, and gets the same answers: it is
// the negative control, and fails the bound. Only the cases that read more than
// a page have more attempts than one holds. The rest ask for a few of 50, where
// a host that sent the others would fail the bound as it would with thousands.
func TestStorePagesAttempts(t *testing.T) {
	const few, overOnePage, overTwo = 50, protocol.MaxExecutionsPage + 250, 2*protocol.MaxExecutionsPage + 250
	numbers := func(from, to uint32) (out []uint32) {
		for n := from; n <= to; n++ {
			out = append(out, n)
		}
		return out
	}
	latest := storage.ExecutionQuery{Order: storage.ExecutionAttemptDesc, Limit: 1}
	for _, c := range []struct {
		name     string
		attempts int
		q        storage.ExecutionQuery
		want     []uint32
	}{
		{"the latest", few, latest, []uint32{few}},
		{"those after one", few, storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: few - 3}}, numbers(few-2, few)},
		{"a page after one", few, storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: 7}, Limit: 5}, numbers(8, 12)},
		{"none after the last", few, storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: few}}, nil},
		{"none before the first", few, storage.ExecutionQuery{Order: storage.ExecutionAttemptDesc, After: &storage.ExecutionKey{}}, nil},
		{"more than a page of the host's", overOnePage, storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: 10}, Limit: 1200}, numbers(11, 1210)},
		{"every one", overTwo, storage.ExecutionQuery{Order: storage.ExecutionAttempt}, numbers(1, overTwo)},
	} {
		every := len(c.want) == c.attempts
		for _, unpaged := range []bool{false, true} {
			var got []uint32
			var listed int
			opts := []sdktest.Option{sdktest.WithScopes(domain.Scope{ID: "s1"}), sdktest.WithWorks(domain.Work{ID: "job", Kind: "acme.job", ScopeID: "s1", State: domain.WorkReady}, domain.Work{ID: "other", Kind: "acme.job", ScopeID: "s1", State: domain.WorkReady}),
				sdktest.WithExecutions(domain.Execution{ID: "other/1", WorkID: "other", Attempt: 1, State: domain.ExecutionPending})}
			for _, n := range numbers(1, uint32(c.attempts)) {
				opts = append(opts, sdktest.WithExecutions(domain.Execution{ID: domain.ID(fmt.Sprintf("job/%d", n)), WorkID: "job", Attempt: n, State: domain.ExecutionCompleted}))
			}
			if unpaged {
				opts = append(opts, sdktest.WithUnpagedExecutions())
			}
			q := c.q
			q.WorkID = "job"
			h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
				return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
					xs, err := tx.QueryExecutions(q)
					for _, x := range xs {
						got = append(got, x.Attempt)
					}
					if err != nil || !every {
						return err
					}
					all, err := tx.ListExecutions("job")
					listed = len(all)
					return err
				})
			}), opts...)
			if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
				t.Fatalf("%s, unpaged %v: %v", c.name, unpaged, err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s, unpaged %v: got %d attempts %v, want %d", c.name, unpaged, len(got), got, len(c.want))
			}
			if every {
				if listed != c.attempts {
					t.Errorf("unpaged %v: ListExecutions listed %d attempts, want all %d", unpaged, listed, c.attempts)
				}
				continue
			}
			if read := h.RecordsRead(); !unpaged && read != len(c.want) {
				t.Errorf("%s: the host sent %d attempts, want the %d asked for", c.name, read, len(c.want))
			} else if unpaged && read < c.attempts && c.name != "none before the first" {
				t.Errorf("negative control: %s: a host without pages sent only %d attempts; the bound catches nothing", c.name, read)
			}
		}
	}
}

// The protocol carries no filter for a key and those beneath it, so sdk.Store
// selects by one itself, over what the host sends: the Work owning it, however
// far into a long list, and the newest of one Work's Events that carry it.
func TestStoreSelectsByKey(t *testing.T) {
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	var works []domain.Work
	for i := range 2500 {
		key := fmt.Sprintf("issue/%d", 1000+i)
		if i == 2100 {
			key = "issue/12"
		} else if i == 2400 {
			key = "issue/12/generation/2"
		}
		works = append(works, domain.Work{ID: domain.ID(fmt.Sprintf("w-%04d", i)), Kind: "acme.job", ScopeID: "s1", State: domain.WorkCompleted,
			CorrelationKeys: []domain.CorrelationKey{{Source: "acme", ExternalID: key}}, CreatedAt: at.Add(time.Duration(i) * time.Second), UpdatedAt: at})
	}
	var events []domain.Event
	for i, key := range []string{"issue/12", "issue/120", "issue/12/generation/2", "issue/12", "issue/13"} {
		id := domain.ID(fmt.Sprintf("e%d", i+1))
		events = append(events, domain.Event{ID: id, Type: "acme.changed", Source: "acme", DeliveryID: string(id), WorkID: "w-2100", OccurredAt: at, ReceivedAt: at, CorrelationKey: &domain.CorrelationKey{Source: "acme", ExternalID: key}})
	}
	var owners []string
	var newest, ofWork []domain.AcceptedEvent
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		return sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			for _, limit := range []int{0, 1} {
				ws, err := tx.QueryWorks(storage.WorkQuery{Key: "issue/12", Order: storage.WorkCreatedDesc, Limit: limit})
				if err != nil {
					return err
				}
				for _, w := range ws {
					owners = append(owners, string(w.ID))
				}
			}
			var err error
			if newest, err = tx.QueryEvents(storage.EventQuery{WorkID: "w-2100", Key: "issue/12", Newest: true, Limit: 2}); err != nil {
				return err
			}
			ofWork, err = tx.QueryEvents(storage.EventQuery{WorkID: "w-2100", Before: 5, Newest: true, Limit: 1})
			return err
		})
	}), sdktest.WithScopes(domain.Scope{ID: "s1"}), sdktest.WithWorks(works...), sdktest.WithEvents("s1", events...))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(owners, []string{"w-2400", "w-2100", "w-2400"}) {
		t.Errorf("Work owning the key, all and then the latest: %v", owners)
	}
	if len(newest) != 2 || newest[0].Event.ID != "e4" || newest[1].Event.ID != "e3" {
		t.Errorf("the Work's newest two Events of the key: %+v", newest)
	}
	if len(ofWork) != 1 || ofWork[0].Event.ID != "e4" {
		t.Errorf("the Work's newest Event before the fifth: %+v", ofWork)
	}
}

// TestLeaseFencesTransactions: sdk.Store writes and reads under a guard's
// lease only while the host says it is held, refuses the guard of an
// instance, which no extension holds, and refuses a lease outright on a
// host that can't check one.
func TestLeaseFencesTransactions(t *testing.T) {
	held := domain.LeaseRef{ExecutionID: "x", Owner: "host", Epoch: 2}
	stale := held
	stale.Epoch = 1
	var ran int
	try := func(ctx context.Context, h *sdk.Host, g storage.Guard, value string) error {
		return storage.Retry(sdk.NewStore(h), storage.DefaultRetry).Transact(ctx, g, func(tx storage.Tx) error {
			ran++
			if value == "" {
				_, err := tx.Get("acme.things", "a")
				return err
			}
			return tx.Put("acme.things", "a", []byte(value))
		})
	}
	var errs []error
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		errs = []error{
			try(ctx, h, storage.Guard{Lease: &held}, "newer"),
			try(ctx, h, storage.Guard{Lease: &held}, ""),
			try(ctx, h, storage.Guard{Lease: &stale}, "stale"),
			try(ctx, h, storage.Guard{Lease: &stale}, ""),
			try(ctx, h, storage.Guard{Instance: &storage.InstanceRef{Owner: "host", Epoch: 1}}, "instance"),
		}
		return nil
	}), sdktest.WithExecutions(domain.Execution{ID: "x", WorkID: "w", State: domain.ExecutionRunning, Lease: domain.Lease{Owner: "host", Epoch: 2, ExpiresAt: sdktest.Start.Add(time.Minute)}}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []error{nil, nil, storage.ErrLeaseLost, storage.ErrLeaseLost, storage.ErrInvalid} {
		if !errors.Is(errs[i], want) {
			t.Errorf("transaction %d: %v, want %v", i, errs[i], want)
		}
	}
	if got := h.KV("acme.things"); string(got["a"]) != "newer" || len(h.Commits()) != 1 || ran != 2 {
		t.Fatalf("kv %q after %d commits and %d callbacks", got, len(h.Commits()), ran)
	}

	// A host that predates the lease drops the field it doesn't know, so
	// the batch that only asks about it is an empty one.
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	old := jsonrpc.NewConn(hr, hw, func(_ context.Context, _ string, raw json.RawMessage) (any, error) {
		var b struct{ Puts []protocol.KVPut }
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		if len(b.Puts) == 0 {
			return nil, protocol.Errorf(protocol.CodeInvalid, "empty batch")
		}
		t.Error("the old host was sent an unfenced write")
		return protocol.KVCommitResult{}, nil
	}, jsonrpc.Options{})
	conn := jsonrpc.NewConn(er, ew, nil, jsonrpc.Options{})
	t.Cleanup(func() { _ = old.Close(); _ = conn.Close() })
	if err := try(context.Background(), sdk.NewHost(conn), storage.Guard{Lease: &held}, "x"); !errors.Is(err, extension.ErrUnsupported) {
		t.Fatalf("a host that can't fence: %v, want ErrUnsupported", err)
	}
	ref := protocol.FromLeaseRef(held)
	if err := sdk.NewHost(conn).Commit(context.Background(), protocol.KVCommitParams{Lease: &ref, Puts: []protocol.KVPut{{Namespace: "acme.things", Key: "a", Value: []byte("x")}}}); !errors.Is(err, extension.ErrUnsupported) {
		t.Fatalf("a direct commit on a host that can't fence: %v, want ErrUnsupported", err)
	}
}

// A lookup marked as a check of a webhook delivery says so to the host, an
// entry's secret and a connection's alike, and no other does.
func TestDeliveryChecksSaySo(t *testing.T) {
	h := sdktest.New(t, task(func(ctx context.Context, h *sdk.Host) error {
		check := extension.WithDeliveryCheck(ctx)
		if _, err := h.Secrets(check, "s1", "hook"); err != nil {
			return err
		}
		if _, err := h.ConnectionSecrets(check, "s1", "app", "hook"); err != nil {
			return err
		}
		if _, err := h.Secrets(ctx, "s1", "token"); err != nil {
			return err
		}
		_, err := h.ConnectionSecrets(ctx, "s1", "app", "token")
		return err
	}), sdktest.WithSecrets("s1", map[string]string{"hook": "h", "token": "t"}),
		sdktest.WithConnectionSecrets("s1", "app", map[string]string{"hook": "h", "token": "t"}))
	if err := h.RunTask(context.Background(), "acme-sync"); err != nil {
		t.Fatal(err)
	}
	asked := h.SecretResolves()
	if len(asked) != 4 {
		t.Fatalf("asked %+v", asked)
	}
	for i, delivery := range []bool{true, true, false, false} {
		if asked[i].Delivery != delivery {
			t.Errorf("lookup %d: %+v, want delivery %v", i, asked[i], delivery)
		}
	}
}
