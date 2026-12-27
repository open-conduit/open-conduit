package tracker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// What a Work wrote is taken out of the records of its comments, in the entry
// it came through though the config no longer has it, and other Work's stays.
// Nothing is written again.
func TestEraseWork(t *testing.T) {
	ctx := context.Background()
	store := &conformance.Records{}
	x, _ := acme(t, store)
	const word = "zanzibar"
	ns := projectionNamespace(Settings{Type: "acme", Namespace: "acme/gone"})
	r := conformance.Said[outboxRecord](word)
	r.Work = "work"
	for _, r.State = range []string{StatePosted, StateAttempted} {
		if err := store.Keep(ns, "intent/"+r.State, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Keep(ns, "intent/theirs", outboxRecord{Work: "other", Body: word}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := x.EraseWork(ctx, extension.WorkErasure{Work: "work", Keys: []domain.CorrelationKey{{Source: "acme/gone", ExternalID: "issue/A-1"}}}); err != nil {
			t.Fatal(err)
		}
	}
	var want []string
	for _, state := range []string{StateAttempted, StatePosted} {
		for _, field := range []string{"id", "posted_id", "stopped", "target", "url"} {
			want = append(want, "intent/"+state+": "+field)
		}
	}
	if got := store.Saying(word); !reflect.DeepEqual(got, append(want, "intent/theirs: body")) {
		t.Fatalf("still said: %q", got)
	}
	var left outboxRecord
	if err := store.Record(ns, "intent/"+StateAttempted, &left); err != nil || left.due(time.Now()) || left.State != StateRefused {
		t.Fatalf("a comment that never went out still may: %+v %v", left, err)
	}
	// The outcome's comment derived again from the erased Work.
	o := &Outbox{Store: store, Namespace: ns}
	if err := store.Keep(ns, outboxKey("outcome/1"), outboxRecord{ID: "outcome/1", Work: "work", Target: "A-1", State: StatePosted, Erased: true}); err != nil {
		t.Fatal(err)
	}
	if state, err := o.Deliver(ctx, OutboxItem{ID: "outcome/1", Work: "work", Target: "A-1", Body: "Erased"}, nil, nil); state != StatePosted || err != nil {
		t.Fatalf("an erased comment derived again: %q %v", state, err)
	}
}
