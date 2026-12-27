package integration_test

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// longLog adds n routed Events to scope's log, in the store at path: those
// given, accepted and marked routed as the daemon does it, then copies of
// them in turn. n is a multiple of how many are given.
func longLog(t testing.TB, store storage.Store, path string, g storage.Guard, scope domain.ID, n int, given ...domain.Event) {
	t.Helper()
	if n%len(given) != 0 {
		t.Fatalf("%d Events can't be copies of %d", n, len(given))
	}
	if err := store.Transact(context.Background(), g, func(tx storage.Tx) error {
		for _, ev := range given {
			ev.OccurredAt, ev.ReceivedAt = g.Now, g.Now
			if _, _, err := runtime.AcceptInTx(tx, scope, ev); err != nil {
				return err
			}
			if err := tx.MarkRouted(ev.ID, "", "test"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n > len(given) {
		repeatEvents(t, path, len(given), n/len(given)-1)
	}
}

// repeatEvents adds times more copies of the last few Events in the log of
// the store at path. Each copy has an ID and a delivery of its own, and a
// correlation key of its own if what it copies has one. SQLite makes them
// from the records the store wrote, in one statement, so 20,000 take a
// moment. Accepting and routing one writes its record four times, each time
// through the race detector and into every index (#1821). What the copies
// lack is the entry AcceptInTx keeps beside a record to refuse the same Event
// in another scope.
func repeatEvents(t testing.TB, path string, last, times int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(`INSERT INTO events(sequence,id,source,delivery_id,record)
		WITH RECURSIVE copies(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM copies WHERE n<?2),
		given AS (SELECT sequence,id,source,delivery_id,CAST(record AS TEXT) AS record FROM events ORDER BY sequence DESC LIMIT ?1)
		SELECT sequence+n*?1, id||'/'||n, source, delivery_id||'/'||n, CAST(json_replace(record,
			'$.Sequence',sequence+n*?1, '$.Event.ID',id||'/'||n, '$.Event.DeliveryID',delivery_id||'/'||n,
			'$.Event.CorrelationKey.ExternalID',id||'/'||n) AS BLOB)
		FROM copies CROSS JOIN given ORDER BY 1`, last, times)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != int64(last*times) {
		t.Fatalf("copied %d Events (%v), want %d", n, err, last*times)
	}
}

// A copied Event is what the store would have kept had it been accepted: the
// record reads back the same but for what makes it another Event, every index
// finds it, and the next Event accepted follows it.
func TestLongLogIsWhatTheStoreWouldKeep(t *testing.T) {
	const n = 12
	key := &domain.CorrelationKey{Source: "other", ExternalID: "thread"}
	given := []domain.Event{
		{ID: "a", Type: "other.keyed", Source: "other", DeliveryID: "a", CorrelationKey: key, Data: domain.Payload{Schema: "other.v1", Data: []byte(`{"n":1}`)}},
		{ID: "b", Type: "other.plain", Source: "other", DeliveryID: "b"},
	}
	copied, accepted := newExtEnv(t), newExtEnv(t)
	g := storage.Guard{Now: copied.clock.Now()}
	longLog(t, copied.store, copied.path, g, extensionScope, n, given...)
	for i := range n {
		ev := given[i%2]
		if i > 1 {
			suffix := "/" + strconv.Itoa(i/2)
			ev.ID, ev.DeliveryID = ev.ID+domain.ID(suffix), ev.DeliveryID+suffix
			if ev.CorrelationKey != nil {
				ev.CorrelationKey = &domain.CorrelationKey{Source: key.Source, ExternalID: string(ev.ID)}
			}
		}
		longLog(t, accepted.store, accepted.path, g, extensionScope, 1, ev)
	}
	for name, read := range map[string]func(storage.Tx) ([]domain.AcceptedEvent, error){
		"the log": func(tx storage.Tx) ([]domain.AcceptedEvent, error) { return tx.Events(0, 0) },
		"the scope's": func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.ScopeEvents([]domain.ID{extensionScope}, 0, 0)
		},
		"a type's": func(tx storage.Tx) ([]domain.AcceptedEvent, error) { return tx.TypeEvents("other.plain", nil, 0, 0) },
		"a key's": func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			return tx.CorrelationEvents(domain.CorrelationKey{Source: "other", ExternalID: "a/5"}, 0, 0)
		},
		"a delivery's": func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			a, err := tx.EventByDelivery("other", "b/3")
			return []domain.AcceptedEvent{a}, err
		},
		"the next": func(tx storage.Tx) ([]domain.AcceptedEvent, error) {
			a, _, err := runtime.AcceptInTx(tx, extensionScope, domain.Event{ID: "next", Type: "other.next", Source: "other", DeliveryID: "next", OccurredAt: g.Now, ReceivedAt: g.Now})
			return []domain.AcceptedEvent{a}, err
		},
	} {
		var got, want []domain.AcceptedEvent
		for e, out := range map[*extEnv]*[]domain.AcceptedEvent{copied: &got, accepted: &want} {
			if err := e.store.Transact(context.Background(), g, func(tx storage.Tx) (err error) { *out, err = read(tx); return err }); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if len(want) == 0 || !slices.EqualFunc(got, want, func(a, b domain.AcceptedEvent) bool { return asJSON(a) == asJSON(b) }) {
			t.Errorf("%s: read\n%s\nwant\n%s", name, asJSON(got), asJSON(want))
		}
	}
}
