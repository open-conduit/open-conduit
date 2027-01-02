package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// sentEvents counts, by type, the Events a host sends an extension.
type sentEvents map[string]int

func (s sentEvents) total() int {
	n := 0
	for _, c := range s {
		n += c
	}
	return n
}

func (s sentEvents) count(handle jsonrpc.Handler) jsonrpc.Handler {
	return func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		out, err := handle(ctx, method, raw)
		switch got := out.(type) {
		case []protocol.AcceptedEvent:
			for _, a := range got {
				s[a.Event.Type]++
			}
		case protocol.EventsPage:
			for _, a := range got.Events {
				s[a.Event.Type]++
			}
		case protocol.AcceptedEvent:
			s[got.Event.Type]++
		}
		return out, err
	}
}

// olderHost answers as a host that predates state.events' filters, and its
// pages (#1710): it ignores them.
func olderHost(handle jsonrpc.Handler) jsonrpc.Handler {
	return func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		var p map[string]json.RawMessage
		if json.Unmarshal(raw, &p) == nil && method == "state.events" {
			delete(p, "correlation")
			delete(p, "type")
			delete(p, "source")
			delete(p, "scopes")
			delete(p, "paged")
			raw, _ = json.Marshal(p)
		}
		return handle(ctx, method, raw)
	}
}

// Every event read of storage.Tx costs an extension the Events it returns
// and at most a page more, or is refused: none is answered from the whole
// log (#1698). A read added to storage.Tx fails here until it has a case.
func TestSDKStoreEventReadsCostWhatTheyReturn(t *testing.T) {
	const page, small = 1000, domain.ID("small-scope")
	e := newExtEnv(t)
	ctx, g := context.Background(), storage.Guard{Now: e.clock.Now()}
	key := domain.CorrelationKey{Source: "test", ExternalID: "thread"}
	if err := e.store.Transact(ctx, g, func(tx storage.Tx) error {
		accept := func(scope domain.ID, id, typ string, work domain.ID) error {
			ev := domain.Event{ID: domain.ID(id), Type: typ, Source: "test", DeliveryID: id, OccurredAt: g.Now, ReceivedAt: g.Now}
			if typ == "test.wanted" {
				ev.CorrelationKey = &key
			}
			if id == "unrelated-2000" {
				ev.Source = "test.away"
			}
			_, _, err := runtime.AcceptInTx(tx, scope, ev)
			if err != nil || work == "" {
				return err
			}
			return tx.MarkRouted(ev.ID, work, "test")
		}
		if err := errors.Join(
			tx.PutScope(domain.Scope{ID: small, Name: "small"}, 0),
			tx.PutWork(domain.Work{ID: "work", ScopeID: extensionScope, Kind: "fixture.item", State: domain.WorkReady}, 0),
			accept(extensionScope, "first", "test.wanted", "work"),
			accept("other-scope", "foreign", "test.wanted", ""),
			accept(small, "small", "test.wanted", ""),
			accept(extensionScope, "note", "test.note", "work")); err != nil {
			return err
		}
		for i := range 3 * page {
			if err := accept(extensionScope, fmt.Sprintf("unrelated-%d", i), "test.unrelated", ""); err != nil {
				return err
			}
		}
		return accept(extensionScope, "last", "test.wanted", "work")
	}); err != nil {
		t.Fatal(err)
	}
	var last uint64
	if err := e.store.Transact(ctx, g, func(tx storage.Tx) (err error) { last, err = tx.LatestSequence(); return err }); err != nil {
		t.Fatal(err)
	}

	type events = []domain.AcceptedEvent
	one := func(a domain.AcceptedEvent, err error) (events, error) { return events{a}, err }
	query := func(q storage.EventQuery) func(storage.Tx) (events, error) {
		return func(tx storage.Tx) (events, error) { return tx.QueryEvents(q) }
	}
	own := []domain.ID{extensionScope}
	cases := []struct {
		method, name string
		read         func(storage.Tx) (events, error)
		want         []string // nil: refused
	}{
		{"Event", "", func(tx storage.Tx) (events, error) { return one(tx.Event("last")) }, []string{"last"}},
		{"EventByDelivery", "", func(tx storage.Tx) (events, error) { return one(tx.EventByDelivery("test", "last")) }, []string{"last"}},
		{"Events", "a few", func(tx storage.Tx) (events, error) { return tx.Events(0, 2) }, []string{"first", "small"}},
		{"Events", "the end", func(tx storage.Tx) (events, error) { return tx.Events(last-1, 0) }, []string{"last"}},
		{"WorkEvents", "", func(tx storage.Tx) (events, error) { return tx.WorkEvents("work", 0, 0) }, []string{"first", "note", "last"}},
		{"ScopeEvents", "", func(tx storage.Tx) (events, error) { return tx.ScopeEvents([]domain.ID{small, ""}, 0, 0) }, []string{"small"}},
		{"ScopeEvents", "limit", func(tx storage.Tx) (events, error) { return tx.ScopeEvents(own, 0, 1) }, []string{"first"}},
		{"ScopeEvents", "another extension's", func(tx storage.Tx) (events, error) { return tx.ScopeEvents([]domain.ID{"other-scope"}, 0, 0) }, []string{}},
		{"ScopeEvents", "none", func(tx storage.Tx) (events, error) { return tx.ScopeEvents(nil, 0, 0) }, []string{}},
		{"TypeEvents", "", func(tx storage.Tx) (events, error) { return tx.TypeEvents("test.wanted", nil, 0, 0) }, []string{"first", "small", "last"}},
		{"TypeEvents", "limit", func(tx storage.Tx) (events, error) { return tx.TypeEvents("test.wanted", nil, 1, 1) }, []string{"small"}},
		{"TypeEvents", "in a scope", func(tx storage.Tx) (events, error) { return tx.TypeEvents("test.wanted", own, 0, 2) }, []string{"first", "last"}},
		{"TypeEvents", "another extension's", func(tx storage.Tx) (events, error) {
			return tx.TypeEvents("test.wanted", []domain.ID{"other-scope"}, 0, 0)
		}, []string{}},
		{"TypeEvents", "in no scope", func(tx storage.Tx) (events, error) { return tx.TypeEvents("test.wanted", []domain.ID{}, 0, 0) }, []string{}},
		{"TypeEvents", "one that isn't there", func(tx storage.Tx) (events, error) { return tx.TypeEvents("test.missing", nil, 0, 100) }, []string{}},
		{"TypeEvents", "no type", func(tx storage.Tx) (events, error) { return tx.TypeEvents("", nil, 0, 0) }, []string{}},
		{"CorrelationEvents", "", func(tx storage.Tx) (events, error) { return tx.CorrelationEvents(key, 0, 0) }, []string{"first", "small", "last"}},
		{"QueryEvents", "by type", query(storage.EventQuery{Type: "test.wanted"}), []string{"first", "small", "last"}},
		{"QueryEvents", "by type, newest first", query(storage.EventQuery{Type: "test.wanted", Newest: true}), []string{"last", "small", "first"}},
		{"QueryEvents", "by source", query(storage.EventQuery{Source: "test.away"}), []string{"unrelated-2000"}},
		{"QueryEvents", "by type and source", query(storage.EventQuery{Type: "test.unrelated", Source: "test.away", Limit: 200}), []string{"unrelated-2000"}},
		{"QueryEvents", "in a scope", query(storage.EventQuery{Within: []domain.ID{small}}), []string{"small"}},
		{"QueryEvents", "before a sequence", query(storage.EventQuery{Within: own, Before: 5}), []string{"first", "note"}},
		{"QueryEvents", "limit", query(storage.EventQuery{Limit: 1}), []string{"first"}},
		{"QueryEvents", "a Work's by type", query(storage.EventQuery{WorkID: "work", Type: "test.wanted"}), []string{"first", "last"}},
		{"QueryEvents", "a Work's newest", query(storage.EventQuery{WorkID: "work", Newest: true, Limit: 1}), []string{"last"}},
		{"QueryEvents", "a Work's by key", query(storage.EventQuery{WorkID: "work", Key: "thread"}), []string{"first", "last"}},
		{"QueryEvents", "the newest", query(storage.EventQuery{Newest: true, Limit: 1}), nil},
		{"QueryEvents", "by key", query(storage.EventQuery{Key: "thread"}), nil},
		{"UnroutedEvents", "", func(tx storage.Tx) (events, error) { return tx.UnroutedEvents(0, 1) }, nil},
		{"UnroutedInput", "", func(tx storage.Tx) (events, error) { return tx.UnroutedInput(storage.InputTarget{Work: "work"}, 0, 0) }, nil},
		{"UnroutedOfType", "", func(tx storage.Tx) (events, error) { return tx.UnroutedOfType([]string{"test.wanted"}) }, nil},
		{"Tombstones", "", func(tx storage.Tx) (events, error) { return tx.Tombstones(0, 0) }, nil},
	}

	covered := map[string]bool{"AcceptEvent": true} // a write
	for _, c := range cases {
		covered[c.method] = true
	}
	for i, tx := 0, reflect.TypeFor[storage.Tx](); i < tx.NumMethod(); i++ {
		m := tx.Method(i)
		for o := range m.Type.NumOut() {
			if out := m.Type.Out(o); (out == reflect.TypeFor[domain.AcceptedEvent]() || out == reflect.TypeFor[events]()) && !covered[m.Name] {
				t.Errorf("storage.Tx.%s reads Events and has no case here", m.Name)
			}
		}
	}

	read, sent := 0, sentEvents{}
	deps := e.deps()
	deps.Store = keyedStore{countingStore{e.store, &read}, map[domain.CorrelationKey]int{}}
	deps.Scopes = func() []domain.ID { return []domain.ID{extensionScope, small} }
	svc, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), deps)
	if err != nil {
		t.Fatal(err)
	}
	host := pipeHandler(t, sent.count(svc.Handle))
	older := pipeHandler(t, sent.count(olderHost(svc.Handle)))
	overread := 0
	for _, c := range cases {
		t.Run(c.method+"/"+c.name, func(t *testing.T) {
			for _, h := range []*sdk.Host{host, older} {
				clear(sent)
				read = 0
				ids := []string{}
				err := sdk.NewStore(h).Transact(ctx, g, func(tx storage.Tx) error {
					list, err := c.read(tx)
					for _, a := range list {
						ids = append(ids, string(a.Event.ID))
					}
					return err
				})
				if c.want == nil {
					if !errors.Is(err, storage.ErrUnsupported) && !errors.Is(err, sdk.ErrReadOnly) || sent.total() != 0 {
						t.Errorf("not refused: %v, %d events sent", err, sent.total())
					}
					continue
				}
				if err != nil || !reflect.DeepEqual(ids, c.want) {
					t.Errorf("read %v (%v), want %v; an older host %v", ids, err, c.want, h == older)
				}
				if h == older {
					overread = max(overread, sent.total())
				} else if bound := len(c.want) + page; sent.total() > bound || read > bound {
					t.Errorf("%d events sent and %d read by the host, want at most %d", sent.total(), read, bound)
				}
			}
		})
	}
	if overread <= 2*page {
		t.Errorf("negative control: a host that ignores the filters sent at most %d events, so the bound catches nothing", overread)
	}

	// What the host itself answers, whatever the SDK then keeps: never
	// another scope's Events, and an older extension's call as before.
	all := 3*page + 4
	for _, c := range []struct {
		name string
		p    protocol.StateParams
		want int
	}{
		{"an older extension's", protocol.StateParams{}, all},
		{"a type", protocol.StateParams{Type: "test.wanted"}, 3},
		{"another extension's scope", protocol.StateParams{Scopes: []string{"other-scope"}}, 0},
		{"a type in another extension's scope", protocol.StateParams{Type: "test.wanted", Scopes: []string{"other-scope", ""}}, 0},
		{"a key in another extension's scope", protocol.StateParams{Correlation: &protocol.Key{Source: key.Source, ExternalID: key.ExternalID}, Scopes: []string{"other-scope"}}, 0},
		{"a key and a type", protocol.StateParams{Correlation: &protocol.Key{Source: key.Source, ExternalID: key.ExternalID}, Type: "test.note"}, 0},
		{"a source", protocol.StateParams{Source: "test.away"}, 1},
		{"a type and another's source", protocol.StateParams{Type: "test.wanted", Source: "test.away"}, 0},
		{"a key and another's source", protocol.StateParams{Correlation: &protocol.Key{Source: key.Source, ExternalID: key.ExternalID}, Source: "test.away"}, 0},
		{"a source in another extension's scope", protocol.StateParams{Source: "test", Scopes: []string{"other-scope"}}, 0},
		{"no scopes", protocol.StateParams{Scopes: []string{}}, 0},
	} {
		n, counted := 0, svc.EventsSent()
		for {
			var got []protocol.AcceptedEvent
			if err := host.Call(ctx, "state.events", c.p, &got); err != nil {
				t.Fatal(err)
			}
			for _, a := range got {
				c.p.After = a.Sequence
				if a.ScopeID != string(extensionScope) && a.ScopeID != string(small) {
					t.Errorf("%s: the host sent %s of scope %s", c.name, a.Event.ID, a.ScopeID)
				}
			}
			if n += len(got); len(got) < page {
				break
			}
		}
		if n != c.want {
			t.Errorf("%s: the host sent %d events, want %d", c.name, n, c.want)
		}
		if got := svc.EventsSent() - counted; got != int64(n) {
			t.Errorf("%s: the host counted %d events sent, and sent %d", c.name, got, n)
		}
	}
}
