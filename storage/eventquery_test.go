package storage_test

import (
	"slices"
	"strconv"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// A source whose Events lie many pages apart is answered as though each
// Event's source were recorded, in either order, and the read under it is
// never of more than a page.
func TestSelectSourceFindsEventsFarApart(t *testing.T) {
	var log []domain.AcceptedEvent
	for i := range 3000 {
		e := domain.Event{ID: domain.ID(strconv.Itoa(i + 1)), Type: "test.changed", Source: "others"}
		if i%1000 == 499 || i == 2999 { // the last of a page, and of the log
			e.Source = "own"
		}
		log = append(log, domain.AcceptedEvent{Event: e, Sequence: uint64(i + 1)})
	}
	for _, q := range []storage.EventQuery{
		{Source: "own"},
		{Source: "own", Newest: true},
		{Source: "own", Limit: 2},
		{Source: "own", Limit: 2, Newest: true},
		{Source: "own", After: 500, Before: 2500},
		{Source: "own", After: 500, Before: 2501, Newest: true, Limit: 1},
		{Source: "nobody"},
	} {
		got, err := storage.SelectSource(q, func(rest storage.EventQuery) ([]domain.AcceptedEvent, error) {
			if rest.Source != "" || rest.Limit < 1 || rest.Limit > 1000 {
				t.Errorf("%+v read %+v, want a page of every source", q, rest)
			}
			return storage.SelectEvents(log, rest), nil
		})
		ids := func(events []domain.AcceptedEvent) (out []domain.ID) {
			for _, a := range events {
				out = append(out, a.Event.ID)
			}
			return out
		}
		if want := ids(storage.SelectEvents(log, q)); err != nil || !slices.Equal(ids(got), want) {
			t.Errorf("%+v: %v, %v, want %v", q, ids(got), err, want)
		}
	}
}
