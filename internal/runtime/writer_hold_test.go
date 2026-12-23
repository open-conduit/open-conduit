package runtime_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// TestDependencyScanLeavesTheWriterFree: a dependency scans accepted history
// from its start, and once decoded all of it, and asked its filter about it,
// inside one write transaction (#1191). No transaction may read a number of
// rows that follows the log, and the filter must be asked while other writes
// can go on.
func TestDependencyScanLeavesTheWriterFree(t *testing.T) {
	const unrelated = 1500
	ctx := context.Background()
	f := waitFixture(t, "open", waitOptions(false))
	_, ref, target := waitForWork(t, f, "long-log", false)
	seedSchedulerWork(t, f, "source-long-log")
	source := domain.CorrelationKey{Source: "fixture/account", ExternalID: "source-long-log"}
	other := domain.CorrelationKey{Source: "fixture/account", ExternalID: "elsewhere"}
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		for i := range unrelated {
			e := routingEvent(f, fmt.Sprintf("unrelated-%d", i), &other)
			if _, _, err := tx.AcceptEvent(e); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		e := routingEvent(f, id, &source)
		e.Type = "fixture.ready"
		if err := f.Driver.Accept(e); err != nil {
			t.Fatal(err)
		}
	}
	wait := domain.Wait{ID: "long-log-wait", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{target}, Types: []string{"fixture.alias"}}}
	if err := f.Driver.Wait(ref, wait, false); err != nil {
		t.Fatal(err)
	}
	asked := 0
	s := archiveScheduler(t, f, func(o *runtime.SchedulerOptions) {
		o.AliasFilter = func(_ string, _ domain.Payload, e domain.Event) (bool, error) {
			asked++
			// Refused by its deadline if the scan holds the writer.
			short, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := f.Store.Transact(short, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
				return tx.Put("test.filter", "asked", []byte("{}"))
			}); err != nil {
				t.Errorf("the filter was asked while the writer was held: %v", err)
			}
			return e.ID == "second", nil
		}
	})
	var mu sync.Mutex
	var most storage.TransactionTiming
	timer, ok := f.Store.(storage.TransactionTimer)
	if !ok {
		t.Fatalf("%T times no transactions", f.Store)
	}
	timer.TimeTransactions(func(x storage.TransactionTiming) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(x.Name, "runtime.") && x.Rows > most.Rows {
			most = x
		}
	})
	defer timer.TimeTransactions(nil)
	request := runtime.SubscriptionRequest{ID: "long-log", WaitID: wait.ID, SourceScopeID: "routing-scope", SourceKey: source, Types: []string{"fixture.ready"}, TargetKey: target, AliasType: "fixture.alias", Filter: &domain.Payload{Schema: "fixture.filter.v1", Data: []byte(`{}`)}}
	if err := s.Subscribe(ctx, request); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.Wait(wait.ID)
		if err == nil && w.State != domain.WaitWoken {
			err = fmt.Errorf("the dependency did not wake its Wait: %s", w.State)
		}
		return err
	})
	if asked != 2 {
		t.Errorf("the filter was asked about %d Events, want the source's 2", asked)
	}
	if most.Rows == 0 || most.Rows > unrelated/5 {
		t.Errorf("%s read %d rows while holding the writer, over a log of %d", most.Name, most.Rows, unrelated)
	}
	t.Logf("most rows in one write: %s, %d", most.Name, most.Rows)
}
