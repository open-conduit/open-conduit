package management

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Each refusal to erase says what is in the way by name, and what to do.
func TestEraseRefusals(t *testing.T) {
	many := make([]domain.ID, 12)
	for i := range many {
		many[i] = domain.ID("work/" + string(rune('a'+i)))
	}
	for _, c := range []struct {
		err  error
		code string
		says []string
	}{
		{runtime.ErrWorkNotEnded, "work_not_ended", []string{"open-conduit work cancel work/1"}},
		{&runtime.ErasureSharedError{Works: many[:1], Events: 1}, "events_shared", []string{"1 of its Events is also held", "work/a.", "Nothing was erased", "--shared"}},
		{&runtime.ErasureSharedError{Works: many, Events: 3}, "events_shared", []string{"3 of its Events are also held", "work/j and 2 more"}},
		{&runtime.ErasureArchiveError{Archive: "shelf"}, "archive_cannot_erase", []string{`"shelf"`, "Nothing was erased"}},
	} {
		var refused *apiError
		if !errors.As(eraseRefusal("work/1", c.err), &refused) || refused.status != 409 || refused.code != c.code {
			t.Fatalf("%v is refused as %+v, want %s", c.err, refused, c.code)
		}
		for _, words := range c.says {
			if !strings.Contains(refused.message, words) {
				t.Errorf("%s doesn't say %q: %s", c.code, words, refused.message)
			}
		}
	}
	if err := eraseRefusal("work/1", storage.ErrNotFound); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("another error: %v", err)
	}
}

// The answers kept for a repeated request go when they name the Work, one of
// its attempts or its Events, or were to a request about it. The rest stay,
// one that names a longer ID among them.
func TestEraseReplays(t *testing.T) {
	store := &conformance.Records{}
	s := &Server{o: Options{Store: store, Now: func() time.Time { return time.Unix(1, 0) }}}
	keep := func(slot string, work domain.ID, body string) {
		t.Helper()
		if err := store.Keep(idempotencyNamespace, slot, idemRecord{Work: work, Body: json.RawMessage(body), ExpiresAt: time.Unix(2, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	keep("0a", "", `{"work":{"id":"work/1","title":"word"}}`)
	keep("1a", "work/1", `{"title":"word"}`)
	keep("2a", "", `{"event":"event/1"}`)
	keep("fa", "", `{"id":"work/10"}`)
	keep("fb", "work/2", `{"title":"word"}`)
	if err := s.EraseReplays(context.Background(), "work/1", []string{"work/1", "event/1"}); err != nil {
		t.Fatal(err)
	}
	var left []string
	if err := store.Transact(context.Background(), storage.Guard{}, func(tx storage.Tx) error {
		rows, err := tx.List(idempotencyNamespace, "")
		for _, row := range rows {
			left = append(left, row.Key)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if slices.Sort(left); !reflect.DeepEqual(left, []string{"fa", "fb"}) {
		t.Fatalf("left %v", left)
	}
}
