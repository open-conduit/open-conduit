package runtime

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// subscriptionReads counts the reads made of the whole subscription record.
type subscriptionReads struct {
	retirementTx
	listed, got *int
}

func (t subscriptionReads) List(ns, prefix string) ([]storage.Entry, error) {
	if ns == subscriptionNamespace {
		*t.listed++
	}
	return t.retirementTx.List(ns, prefix)
}

func (t subscriptionReads) Get(ns, key string) ([]byte, error) {
	if ns == subscriptionNamespace {
		*t.got++
	}
	return t.retirementTx.Get(ns, key)
}

// The retirement guard is built under the writer, twice a page, so what it
// reads must follow the active subscriptions, not every one ever made
// (#1130). The control: without the index it reads them all, and decides
// the same.
func TestActiveSubscriptionsAreReadFromTheirIndex(t *testing.T) {
	for _, indexed := range []bool{true, false} {
		var listed, got int
		kv := map[string]map[string][]byte{
			subscriptionNamespace: {
				"ended-1": mustJSON(t, subscription{Checkpoint: 2}),
				"ended-2": mustJSON(t, subscription{Checkpoint: 3}),
				"live":    mustJSON(t, subscription{Checkpoint: 70, Active: true}),
			},
			// "ended-2" is one an older daemon ended without taking it out.
			activeSubscriptionNamespace: {"live": []byte("true"), "ended-2": []byte("true")},
			indexNamespace:              {},
		}
		if indexed {
			kv[indexNamespace][subscriptionsReady] = []byte("true")
		}
		g, err := NewRetirementGuardInTx(subscriptionReads{retirementTx{kv: kv}, &listed, &got}, endedAttempts{})
		if err != nil {
			t.Fatal(err)
		}
		if g.Blocked(retirable("old", 70)) != "" || g.Blocked(retirable("new", 71)) != RetireBlockedWaitScan {
			t.Fatalf("indexed %v: the guard isn't bounded by the active subscription", indexed)
		}
		if indexed && (listed != 0 || got != 2) {
			t.Fatalf("read the whole record %d times and %d of its entries, want only the 2 the index names", listed, got)
		}
		if !indexed && listed != 1 {
			t.Fatalf("without the index the record was read %d times, want 1", listed)
		}
	}
}

// parkedStore is a Store of waits alone, one to a Work.
type parkedStore struct {
	storage.Store
	tx parkedTx
}

func (s parkedStore) View(_ context.Context, fn func(storage.Tx) error) error { return fn(s.tx) }

type parkedTx struct {
	subscriptionReads
	waits []domain.Wait
}

func (t parkedTx) ActiveWaits() ([]domain.Wait, error) { return t.waits, nil }
func (t parkedTx) Work(id domain.ID) (domain.Work, error) {
	return domain.Work{ID: id, State: domain.WorkWaiting}, nil
}

// Doctor asks of every active Wait whether a subscription can wake it, so it
// reads each subscription once however many Waits there are.
func TestDoctorReadsTheSubscriptionsOnce(t *testing.T) {
	const parked = 50
	var listed, got int
	kv := map[string]map[string][]byte{
		waitNamespace: {}, subscriptionNamespace: {}, activeSubscriptionNamespace: {},
		indexNamespace: {subscriptionsReady: []byte("true")},
	}
	var waits []domain.Wait
	// Only its subscription can wake each of these: its one type is also a
	// refused dependency's alias. The last has no subscription.
	for i := range parked + 1 {
		id := domain.ID(fmt.Sprintf("wait-%d", i))
		waits = append(waits, domain.Wait{ID: id, WorkID: "work-" + id, State: domain.WaitActive, Match: domain.EventMatch{
			Keys: []domain.CorrelationKey{{Source: "fixture", ExternalID: string(id)}}, Types: []string{"fixture.alias"}}})
		kv[waitNamespace][identity(string(id))] = mustJSON(t, waitMetadata{Refused: []RefusedDependency{{ID: "gone", AliasType: "fixture.alias", Reason: "unauthorized"}}})
		if i < parked {
			kv[subscriptionNamespace][string(id)] = mustJSON(t, subscription{Active: true, Request: SubscriptionRequest{WaitID: id}})
			kv[activeSubscriptionNamespace][string(id)] = []byte("true")
		}
	}
	store := parkedStore{tx: parkedTx{subscriptionReads{retirementTx{kv: kv}, &listed, &got}, waits}}
	var items []string
	c := waitsCheck(context.Background(), store, time.Time{}, func(all []string) []string { items = all; return all })
	if c.Status != CheckWarn || len(items) != parked+1 {
		t.Fatalf("check %+v", c)
	}
	for i, item := range items {
		if unable := strings.Contains(item, "no timer, dependency or correlation"); unable != (i == parked) {
			t.Fatalf("wait %d: %s", i, item)
		}
	}
	if listed != 0 || got != parked {
		t.Fatalf("listed every subscription %d times and read %d, want 0 and %d", listed, got, parked)
	}
}
