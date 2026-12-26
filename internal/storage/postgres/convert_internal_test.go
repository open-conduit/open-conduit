package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Every table a snapshot holds is one a dump reads, or one derived from what
// it reads. The integrity check holds the schema to snapshotTables, so a
// table added later can't be left out of a dump.
func TestDumpCoversEveryTable(t *testing.T) {
	var names []string
	for _, table := range snapshotTables {
		names = append(names, table.name)
		if _, ok := dumpedTables[table.name]; !ok {
			t.Errorf("table %s is in snapshotTables but not in dumpedTables: say how a dump covers it", table.name)
		}
	}
	for name := range dumpedTables {
		if !slices.Contains(names, name) {
			t.Errorf("dumpedTables names %s, which snapshotTables doesn't hold", name)
		}
	}
}

// acceptsWrites is a server that takes every write as one of one row.
type acceptsWrites struct{ querier }

func (acceptsWrites) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return driver.RowsAffected(1), nil
}

// An import remembers none of the rows it writes, or each write would go
// through all those before it, and a large state would never get across.
func TestImportRemembersNoRow(t *testing.T) {
	tx := importing(context.Background(), acceptsWrites{}, time.Now())
	for i := range 3 {
		id := fmt.Sprintf("e%d", i)
		for _, r := range []storage.Record{
			{Event: &domain.AcceptedEvent{Sequence: uint64(i + 1), Event: domain.Event{ID: domain.ID(id), Type: "test.event", Source: "test", DeliveryID: id}}},
			{KV: &storage.KVRecord{Namespace: "test", Key: id, Value: []byte("v")}},
		} {
			if err := tx.importRecord(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(tx.looked) != 0 {
		t.Errorf("after 6 records the import remembers %d lookups, want none", len(tx.looked))
	}
}
