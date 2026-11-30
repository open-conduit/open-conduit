package postgres

import (
	"slices"
	"testing"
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
