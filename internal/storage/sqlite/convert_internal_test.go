package sqlite

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// Every table an opened database holds is one a dump reads, or one derived
// from what it reads, so a table added later can't be left out of a dump.
func TestDumpCoversEveryTable(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// sqlite_sequence appears only once an AUTOINCREMENT table has a row.
	if _, err := s.db.ExecContext(ctx, "INSERT INTO events(id,source,delivery_id,record) VALUES('e','s','d','{}')"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
		if _, ok := dumpedTables[name]; !ok {
			t.Errorf("table %s is in the schema but not in dumpedTables: say how a dump covers it", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name := range dumpedTables {
		if !slices.Contains(tables, name) {
			t.Errorf("dumpedTables names %s, which the schema doesn't hold", name)
		}
	}
}
