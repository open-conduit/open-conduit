package integration_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// keySeed accepts routed Events in scope ops and makes Work, a minute apart.
type keySeed struct {
	t testing.TB
	h *managementHarness
}

func (s keySeed) transact(fn func(storage.Tx) error) {
	s.t.Helper()
	s.h.clock.Advance(time.Minute)
	if err := s.h.store.Transact(context.Background(), storage.Guard{Now: s.h.clock.Now()}, fn); err != nil {
		s.t.Fatal(err)
	}
}
func (s keySeed) work(id, source, key string) {
	s.t.Helper()
	s.transact(func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: domain.ID(id), Kind: "test.issue", ScopeID: "ops", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: source, ExternalID: key}}}, 0)
	})
}

// events accepts one Event an ID, each carrying key and routed to work (""
// for none, unmatched).
func (s keySeed) events(source, key, work string, ids ...string) {
	s.t.Helper()
	s.transact(func(tx storage.Tx) error {
		for _, id := range ids {
			now := s.h.clock.Now()
			if _, _, err := tx.AcceptEvent(domain.Event{ID: domain.ID(id), Type: "test.comment", Source: source, DeliveryID: id, OccurredAt: now, ReceivedAt: now, CorrelationKey: &domain.CorrelationKey{Source: source, ExternalID: key}}); err != nil {
				return err
			}
			if err := tx.SetEventScope(domain.ID(id), "ops"); err != nil {
				return err
			}
			disposition := "matched"
			if work == "" {
				disposition = "unmatched"
			}
			if err := tx.MarkRouted(domain.ID(id), domain.ID(work), disposition); err != nil {
				return err
			}
		}
		return nil
	})
}

// The lists' key filter and the Events' newest-first order page through every
// match once, in either order, while more arrive, and refuse what would read
// as no filter.
func TestManagementListsByKeyNewestFirst(t *testing.T) {
	h := newManagementHarness(t)
	s := keySeed{t, h}
	ctx := context.Background()
	c := h.operatorClient()
	s.work("first", "test.github", "issue/12")
	s.events("test.github", "issue/12", "first", "a1", "a2", "a3")
	s.events("test.github", "issue/120", "", "b1")
	s.events("test.linear", "issue/12", "", "a4", "a5")
	s.work("second", "test.github", "issue/12/generation/2")

	paged := func(q url.Values, between func()) string {
		t.Helper()
		var ids []string
		for {
			page, err := c.Events(ctx, q)
			if err != nil {
				t.Fatalf("%v: %v", q, err)
			}
			for _, e := range page.Items {
				ids = append(ids, e.ID)
			}
			if page.NextCursor == "" {
				return strings.Join(ids, " ")
			}
			if between != nil {
				between()
				between = nil
			}
			q.Set("cursor", page.NextCursor)
		}
	}
	for _, q := range []struct {
		q    url.Values
		want string
	}{
		{url.Values{"key": {"issue/12"}, "limit": {"2"}}, "a1 a2 a3 a4 a5"},
		{url.Values{"key": {"issue/12"}, "limit": {"2"}, "sort": {"-sequence"}}, "a5 a4 a3 a2 a1"},
		{url.Values{"key": {"issue/12"}, "limit": {"1"}, "sort": {"-sequence"}, "work_id": {"first"}}, "a3 a2 a1"},
		{url.Values{"work_id": {"first"}, "limit": {"2"}, "sort": {"-sequence"}}, "a3 a2 a1"},
		{url.Values{"scope_id": {"ops"}, "type": {"test.comment"}, "limit": {"4"}, "sort": {"-sequence"}}, "a5 a4 b1 a3 a2 a1"},
		{url.Values{"limit": {"4"}, "sort": {"-sequence"}}, "a5 a4 b1 a3 a2 a1"},
		{url.Values{"limit": {"4"}, "sort": {"sequence"}}, "a1 a2 a3 b1 a4 a5"},
		{url.Values{"key": {"issue/12"}, "scope_id": {"elsewhere"}, "sort": {"-sequence"}}, ""},
	} {
		label := q.q.Encode()
		if got := paged(q.q, nil); got != q.want {
			t.Errorf("events?%s: %q, want %q", label, got, q.want)
		}
	}
	// An Event accepted between pages is in neither order's traversal.
	late := 0
	arrive := func() { late++; s.events("test.github", "issue/12", "first", fmt.Sprintf("late%d", late)) }
	if got := paged(url.Values{"key": {"issue/12"}, "limit": {"2"}, "sort": {"-sequence"}}, arrive); got != "a5 a4 a3 a2 a1" {
		t.Errorf("newest first while one arrives: %q", got)
	}
	if got := paged(url.Values{"key": {"issue/12"}, "limit": {"2"}}, arrive); got != "a1 a2 a3 a4 a5 late1" {
		t.Errorf("oldest first while one arrives: %q", got)
	}
	// after_sequence bounds either order from below.
	page, err := c.Events(ctx, url.Values{"key": {"issue/12"}, "sort": {"-sequence"}, "limit": {"200"}})
	if err != nil || len(page.Items) != 7 {
		t.Fatalf("every Event of the key: %d %v", len(page.Items), err)
	}
	if got := paged(url.Values{"key": {"issue/12"}, "sort": {"-sequence"}, "after_sequence": {page.Items[2].Sequence}, "limit": {"1"}}, nil); got != "late2 late1" {
		t.Errorf("newest first after a sequence: %q", got)
	}

	for _, q := range []struct {
		q    url.Values
		want string
	}{
		{url.Values{"key": {"issue/12"}}, "first second"},
		{url.Values{"key": {"issue/12"}, "sort": {"-created"}}, "second first"},
		// Words are matched on each Work the key selects.
		{url.Values{"key": {"issue/12"}, "q": {"generation"}}, "second"},
		{url.Values{"key": {"issue/12"}, "q": {"test.issue"}, "scope_id": {"elsewhere"}}, ""},
		{url.Values{"key": {"issue/1"}}, ""},
	} {
		works, err := c.Works(ctx, q.q)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, w := range works.Items {
			ids = append(ids, w.ID)
		}
		if got := strings.Join(ids, " "); got != q.want || works.Total == nil || *works.Total != len(ids) {
			t.Errorf("work?%s: %q (total %v), want %q", q.q.Encode(), got, works.Total, q.want)
		}
	}
	if _, err := c.Works(ctx, url.Values{"key": {""}}); !isStatus(err, 400) {
		t.Errorf("an empty key on Work: %v", err)
	}
	for _, q := range []url.Values{{"key": {""}}, {"sort": {"newest"}}} {
		if _, err := c.Events(ctx, q); !isStatus(err, 400) {
			t.Errorf("events?%s: %v, want 400", q.Encode(), err)
		}
	}
}
