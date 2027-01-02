package human

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// What was asked and answered, and which person answered, is taken out of a
// Work's asks and grants. Another Work's stay, and so does the name of an
// operator. The keys that come back are those of the asks' Events.
func TestErase(t *testing.T) {
	ctx, now := context.Background(), time.Unix(1, 0)
	store := &conformance.Records{}
	const word = "zanzibar"
	ask := conformance.Said[Ask](word)
	ask.ID, ask.Work, ask.State = "a1", "work", StateWithdrawn
	next := conformance.Said[Ask](word)
	next.Next = nil
	ask.Next = []Ask{next}
	other := Ask{ID: "a2", Work: "other", Question: word, State: StateWithdrawn}
	op := Grant{Operation: "deploy", Responder: domain.OperatorActor + "olive"}
	person := conformance.Said[Grant](word)
	if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
		for _, a := range []Ask{ask, other} {
			if err := putAsk(tx, a); err != nil {
				return err
			}
			if err := tx.Put(Namespace, "asks/"+string(a.Work)+"/1", []byte(a.ID)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for key, g := range map[string]Grant{"grant/work/1": op, "grant/work/2": person, "grant/other/1": person} {
		if err := store.Keep(Namespace, key, g); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		keys, err := Erase(ctx, store, now, "work")
		if want := []domain.CorrelationKey{ask.Key(), RequestKey("a1")}; err != nil || !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys %v %v, want %v", keys, err, want)
		}
	}
	// Who may answer, and where, are the config's.
	want := []string{"ask/a2: question", "grant/other/1: ask", "grant/other/1: operation", "grant/other/1: responder", "grant/work/2: ask", "grant/work/2: operation"}
	for _, f := range []string{"announced", "answer.event", "binding", "capability", "entry", "escalate_to", "execution", "gate", "late.event", "provider", "request", "responders", "scope", "surfaces"} {
		want = append(want, "ask/a1: "+f, "ask/a1: next."+f)
	}
	want = append(want, "ask/a1: next.id", "ask/a1: next.state", "ask/a1: next.work")
	slices.Sort(want)
	if got := store.Saying(word); !reflect.DeepEqual(got, want) {
		t.Fatalf("still said:\n%q\nwant only what names something:\n%q", got, want)
	}
	if got := store.Saying("olive"); !reflect.DeepEqual(got, []string{"grant/work/1: responder"}) {
		t.Fatalf("the operator who approved: %q", got)
	}
}
