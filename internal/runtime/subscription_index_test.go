package runtime

import (
	"testing"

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
		g, err := NewRetirementGuardInTx(subscriptionReads{retirementTx{kv: kv}, &listed, &got})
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
