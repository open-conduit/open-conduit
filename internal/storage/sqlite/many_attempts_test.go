package sqlite_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestUnroutedInputOfManyAttempts: a Work's unrouted input that names one of
// its attempts is found whichever it names and however many there are. A
// statement that named each took one argument an attempt, so past 32,766 of
// them, four months of a job every five minutes, none could be routed.
func TestUnroutedInputOfManyAttempts(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, attempts := range []int{500, 501, 33_000} {
		path := filepath.Join(t.TempDir(), "conduit.db")
		s, err := sqlite.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		transact := func(fn func(storage.Tx) error) {
			t.Helper()
			if err := s.Transact(ctx, storage.Guard{Now: now}, fn); err != nil {
				t.Fatalf("with %d attempts: %v", attempts, err)
			}
		}
		transact(func(tx storage.Tx) error {
			if err := tx.PutScope(domain.Scope{ID: "s", Name: "s"}, 0); err != nil {
				return err
			}
			for _, id := range []domain.ID{"job", "other"} {
				if err := tx.PutWork(domain.Work{ID: id, Kind: "test.job", ScopeID: "s", State: domain.WorkReady}, 0); err != nil {
					return err
				}
			}
			return nil
		})
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		for work, n := range map[string]int{"job": attempts, "other": 1} {
			if _, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?2)
				INSERT INTO executions SELECT ?1||'/'||i, ?1, i, 0, CAST(json_object('ID',?1||'/'||i,'WorkID',?1,'Attempt',i,'State','completed','CreatedAt','2026-01-01T00:00:00Z') AS BLOB) FROM n`, work, n); err != nil {
				t.Fatal(err)
			}
		}
		transact(func(tx storage.Tx) error {
			for _, x := range []string{"job/1", fmt.Sprintf("job/%d", attempts), "other/1", ""} {
				id := "from-" + x
				if _, _, err := tx.AcceptEvent(domain.Event{ID: domain.ID(id), Type: "test.said", Source: "test", DeliveryID: id, ExecutionID: domain.ID(x), OccurredAt: now, ReceivedAt: now}); err != nil {
					return err
				}
			}
			got, err := tx.UnroutedInput(storage.InputTarget{Work: "job"}, 0, 0)
			if err != nil {
				return err
			}
			if len(got) != 2 || got[0].Event.ExecutionID != "job/1" || got[1].Event.ExecutionID != domain.ID(fmt.Sprintf("job/%d", attempts)) {
				t.Errorf("with %d attempts, the unrouted input is %+v; want what its first and its last said", attempts, got)
			}
			return nil
		})
	}
}
