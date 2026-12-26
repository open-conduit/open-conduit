package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// attemptRecords counts the attempts each transaction reads from storage, in
// the run of it that commits: storage may run a callback again.
type attemptRecords struct {
	storage.Store
	read *int
}
type attemptRecordsTx struct {
	storage.Tx
	read *int
}

func (s attemptRecords) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	before := *s.read
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error {
		*s.read = before
		return fn(attemptRecordsTx{tx, s.read})
	})
}
func (t attemptRecordsTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	xs, err := t.Tx.ListExecutions(work)
	*t.read += len(xs)
	return xs, err
}
func (t attemptRecordsTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	xs, err := t.Tx.QueryExecutions(q)
	*t.read += len(xs)
	return xs, err
}

// TestRetentionOfLiveWorkReadsOnlyWhatItKeeps: a sweep of Work that goes on
// running, such as a scheduled job's, expires each attempt beyond those kept
// once, the oldest first, and reads none that expired before, so it costs what
// it keeps and not every attempt there has been (#1700). An attempt whose
// resource isn't confirmed gone is held, and is still found, with those after
// it, once it is.
func TestRetentionOfLiveWorkReadsOnlyWhatItKeeps(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	read := 0
	const kept = 3
	s := &Scheduler{store: attemptRecords{db, &read}, now: func() time.Time { return now }, options: SchedulerOptions{KeptExecutions: kept, KeptFinished: DefaultKeptFinished}}
	transact := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := db.Transact(ctx, storage.Guard{Now: now}, fn); err != nil {
			t.Fatal(err)
		}
	}
	transact(func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "s", Name: "s"}, 0); err != nil {
			return err
		}
		if _, _, err := AcceptInTx(tx, "s", domain.Event{ID: "trigger", Type: "test.due", Source: "test", DeliveryID: "trigger", OccurredAt: now, ReceivedAt: now}); err != nil {
			return err
		}
		return tx.PutWork(domain.Work{ID: "job", Kind: "test.job", ScopeID: "s", State: domain.WorkReady}, 0)
	})
	id := func(n int) domain.ID { return domain.ID(fmt.Sprintf("job/attempt/%d", n)) }
	attempts := 0
	// run gives the job n more attempts, each finished; the state of the one
	// numbered uncertain says its resource may still be there.
	run := func(n, uncertain int) {
		transact(func(tx storage.Tx) error {
			for i := attempts + 1; i <= attempts+n; i++ {
				x := domain.Execution{ID: id(i), WorkID: "job", ExecutorBinding: "run", Attempt: uint32(i), State: domain.ExecutionPending, TriggerID: "trigger"}
				if err := tx.PutExecution(x, 0); err != nil {
					return err
				}
				x.State = domain.ExecutionCancelled
				if err := tx.PutExecution(x, 1); err != nil {
					return err
				}
				if err := putAttemptState(tx, AttemptState{ExecutionID: x.ID, WorkID: "job", ScopeID: "s", Excluded: i != uncertain}); err != nil {
					return err
				}
			}
			return nil
		})
		attempts += n
	}
	sweep := func(limit, most int, want ...int) {
		t.Helper()
		read = 0
		got, _, err := s.expireAttempts(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []domain.ID
		for _, n := range want {
			ids = append(ids, id(n))
		}
		if !slices.Equal(got, ids) {
			t.Fatalf("after %d attempts the sweep expired %v, want %v", attempts, got, ids)
		}
		if read > most {
			t.Errorf("after %d attempts the sweep read %d, want at most %d", attempts, read, most)
		}
	}
	upTo := func(from, to int) (out []int) {
		for n := from; n <= to; n++ {
			out = append(out, n)
		}
		return out
	}
	run(300, 0)
	// The limit cuts the first sweep short, and the next carries on from it.
	sweep(100, 300, upTo(1, 100)...)
	sweep(1000, 200, upTo(101, 297)...)
	sweep(100, kept)
	run(1, 0)
	sweep(100, kept+1, 298)

	// 303 is held, so sweeps go on reading from it, but expire what they can.
	run(6, 303)
	sweep(100, 9, 299, 300, 301, 302, 304)
	run(2, 0)
	sweep(100, 7, 305, 306)
	transact(func(tx storage.Tx) error {
		state, err := attemptState(tx, id(303))
		if err != nil {
			return err
		}
		state.Excluded = true
		return putAttemptState(tx, state)
	})
	sweep(100, 7, 303)
	sweep(100, kept)

	// Fewer kept: the ones no longer kept expire.
	s.options.KeptExecutions = 1
	sweep(100, kept, 307, 308)
	sweep(100, 1)

	// Finished long enough ago, the rest does, and the Work is done with.
	transact(func(tx storage.Tx) error {
		w, err := tx.Work("job")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	})
	sweep(100, 1)
	now = now.Add(DefaultKeptFinished + time.Hour)
	sweep(100, 1, 309)
	sweep(100, 0)
}
