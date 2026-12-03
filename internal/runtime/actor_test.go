package runtime_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// Only the host says who did something: an Event from any source but
// core.manual or core.action loses the Actor it claims, while those two keep
// the one the host stamped.
func TestAcceptKeepsActorOnlyForHostSources(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cases := []struct {
		source, want string
	}{
		{"github", ""},                             // an extension forging an operator
		{"core.timer", ""},                         // any other core source
		{runtime.ManualSource, "operator:alice"},   // stamped by the host
		{extension.ActionSource, "operator:alice"}, // the action's caller
	}
	err = store.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "s", Name: "s"}, 0); err != nil {
			return err
		}
		for i, c := range cases {
			e := domain.Event{ID: domain.ID("e" + string(rune('0'+i))), Type: "fixture.changed", Source: c.source, DeliveryID: "d", OccurredAt: ingressTime, ReceivedAt: ingressTime, Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{}`)}, Actor: "operator:alice"}
			a, _, err := runtime.AcceptInTx(tx, "s", e)
			if err != nil {
				return err
			}
			if a.Event.Actor != c.want {
				t.Errorf("source %s: actor %q, want %q", c.source, a.Event.Actor, c.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestActorTravelsOnContext(t *testing.T) {
	if got := runtime.ActorFrom(context.Background()); got != "" {
		t.Fatalf("empty context has actor %q", got)
	}
	if got := runtime.ActorFrom(runtime.WithActor(context.Background(), "operator:bo")); got != "operator:bo" {
		t.Fatalf("actor %q", got)
	}
}

// Any source's Event keeps a valid traceparent, which grants nothing, and
// loses one that isn't valid.
func TestAcceptKeepsOnlyAValidTraceParent(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	valid := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	cases := []struct{ source, sent, want string }{
		{"webhook", valid, valid},
		{runtime.ManualSource, valid, valid},
		{"webhook", "00-forged", ""},
		{runtime.ManualSource, "00-00000000000000000000000000000000-00f067aa0ba902b7-01", ""},
	}
	err = store.Transact(ctx, storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "s", Name: "s"}, 0); err != nil {
			return err
		}
		for i, c := range cases {
			e := domain.Event{ID: domain.ID("e" + string(rune('0'+i))), Type: "fixture.changed", Source: c.source, DeliveryID: "d" + string(rune('0'+i)), OccurredAt: ingressTime, ReceivedAt: ingressTime, Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{}`)}, TraceParent: c.sent}
			a, _, err := runtime.AcceptInTx(tx, "s", e)
			if err != nil {
				return err
			}
			if a.Event.TraceParent != c.want {
				t.Errorf("%s %q: kept %q, want %q", c.source, c.sent, a.Event.TraceParent, c.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := runtime.TraceParentFrom(runtime.WithTraceParent(ctx, valid)); got != valid {
		t.Fatalf("traceparent on context %q", got)
	}
}
