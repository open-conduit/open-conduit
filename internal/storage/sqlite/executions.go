package sqlite

import (
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// execution_index holds what storage.ExecutionQuery selects and orders
// attempts by, a row for each: an attempt's record doesn't say its Work's
// scope, so indexes over the records couldn't serve one scope's attempts. A
// Work's scope and an attempt's creation never change, so a row only
// follows its attempt's state. Triggers keep it, as they do
// execution_artifacts, so every binary that writes an attempt keeps it
// current, and a rewrite fills it for attempts written before it.
//
// It has an index for each way a query can narrow, in creation order, and
// one for a scope's attempts in ID order (its key has every attempt's), so a
// page is read from its first row to its last and no other attempt's.
var executionIndexes = []string{
	`CREATE TABLE IF NOT EXISTS execution_index (execution_id TEXT PRIMARY KEY, scope_id TEXT NOT NULL, state TEXT NOT NULL, created_at INTEGER NOT NULL) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS execution_index_created ON execution_index(created_at, execution_id)`,
	`CREATE INDEX IF NOT EXISTS execution_index_state ON execution_index(state, created_at, execution_id)`,
	`CREATE INDEX IF NOT EXISTS execution_index_scope ON execution_index(scope_id, created_at, execution_id)`,
	`CREATE INDEX IF NOT EXISTS execution_index_scope_state ON execution_index(scope_id, state, created_at, execution_id)`,
	`CREATE INDEX IF NOT EXISTS execution_index_scope_id ON execution_index(scope_id, execution_id)`,
	`CREATE TRIGGER IF NOT EXISTS execution_index_insert AFTER INSERT ON executions BEGIN INSERT OR REPLACE INTO ` + indexExecution("NEW", "") + `; END`,
	// A lease renewal rewrites the record and leaves the state alone.
	`CREATE TRIGGER IF NOT EXISTS execution_index_update AFTER UPDATE OF record ON executions ` +
		`WHEN ` + indexedFields("OLD") + ` IS NOT ` + indexedFields("NEW") + ` BEGIN INSERT OR REPLACE INTO ` + indexExecution("NEW", "") + `; END`,
	`CREATE TRIGGER IF NOT EXISTS execution_index_delete AFTER DELETE ON executions BEGIN DELETE FROM execution_index WHERE execution_id=OLD.id; END`,
}

// One Work's attempts are found through indexes over the records instead, as
// Work is: executions has their Work, and execution_index, whose columns an
// older binary's triggers fill, doesn't. They index what execution_index
// does, in the same orders.
var workExecutionIndexes = []string{
	`CREATE INDEX IF NOT EXISTS executions_work_created ON executions(work_id, ` + executionCreated + `, id)`,
	`CREATE INDEX IF NOT EXISTS executions_work_state_created ON executions(work_id, ` + executionState + `, ` + executionCreated + `, id)`,
	`CREATE INDEX IF NOT EXISTS executions_work_id ON executions(work_id, id)`,
}

// executionCreated and executionState are an attempt's creation and state,
// which queries must repeat for SQLite to use those indexes. Each is what
// execution_index holds (indexExecution).
var executionCreated = "coalesce(" + nanos("$.CreatedAt") + ",0)"

const executionState = "coalesce(json_extract(CAST(record AS TEXT),'$.State'),'')"

// indexExecution is the rest of an INSERT of the execution_index row of the
// attempt named row: NEW in a trigger, or every attempt in the backfill,
// where row is executions and from lists it. A field the record lacks,
// which no binary writes, is indexed as its zero value, so the attempt is
// still listed.
func indexExecution(row, from string) string {
	field := func(name string) string { return "json_extract(CAST(" + row + ".record AS TEXT),'$." + name + "')" }
	return `execution_index(execution_id,scope_id,state,created_at) SELECT ` + row + `.id, coalesce((SELECT scope_id FROM works WHERE works.id=` + row + `.work_id),''), ` +
		`coalesce(` + field("State") + `,''), coalesce(` + nanosOf(field("CreatedAt")) + `,0)` + from
}

// indexedFields is the part of an attempt's record execution_index follows.
func indexedFields(row string) string {
	return `json_extract(CAST(` + row + `.record AS TEXT),'$.State','$.CreatedAt')`
}

func (t *transaction) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	if !q.Valid() {
		return nil, storage.ErrInvalid
	}
	if q.WorkID != "" {
		var ok bool
		var err error
		if q, ok, err = q.WithinWork(t); err != nil || !ok {
			return []domain.Execution{}, err
		}
		if q.Order.ByAttempt() && !q.ByAttemptAlone() {
			return storage.ScanExecutions(t, q)
		}
	}
	if scopes, every := q.Scopes(); !every && len(scopes) == 0 {
		return []domain.Execution{}, nil
	}
	query, args := queryExecutions(q)
	return list[domain.Execution](t, query, args...)
}

// maxMerged is how many pages one compound SELECT merges: SQLite takes at
// most 500.
const maxMerged = 100

// attemptPage is QueryExecutions's statement for q, which pages one Work's
// attempts by number, with its arguments: a range of the key that keeps them
// unique, so it reads the attempts it returns alone.
func attemptPage(q storage.ExecutionQuery) (string, []any) {
	query, args := "SELECT record FROM executions WHERE work_id=?", []any{string(q.WorkID)}
	past, order := ">", ""
	if q.Order.Descending() {
		past, order = "<", " DESC"
	}
	if q.After != nil {
		query, args = query+" AND attempt"+past+"?", append(args, int64(q.After.Attempt))
	}
	query += " ORDER BY attempt" + order
	if q.Limit > 0 {
		query, args = query+" LIMIT ?", append(args, q.Limit)
	}
	return query, args
}

// queryExecutions is QueryExecutions's statement for q, with its arguments. q
// may select some attempts, and names no scope with a Work (WithinWork). But
// for one Work's attempts by number (attemptPage), it reads a page of each
// scope, or of the Work, and state q names from their index and merges them,
// so a page costs a page of each, not every attempt in them, and reads the
// records of the attempts it returns alone.
func queryExecutions(q storage.ExecutionQuery) (string, []any) {
	if q.ByAttemptAlone() {
		return attemptPage(q)
	}
	order, limit := " ORDER BY created_at, execution_id", ""
	switch {
	case q.Order == storage.ExecutionByID:
		order = " ORDER BY execution_id"
	case q.Order.Descending():
		order = " ORDER BY created_at DESC, execution_id"
	}
	if q.Limit > 0 {
		limit = " LIMIT " + strconv.Itoa(q.Limit)
	}
	// A page takes the attempts one value of each of these narrows to; ""
	// doesn't narrow.
	scopes, every := q.Scopes()
	if every {
		scopes = []domain.ID{""}
	}
	states := slices.Compact(slices.Sorted(slices.Values(q.States)))
	if len(states) == 0 {
		states = []domain.ExecutionState{""}
	}
	from, created, id, stateOf := "execution_index", "created_at", "execution_id", "state"
	if q.WorkID != "" {
		from, created, id, stateOf = "executions", executionCreated, "id", executionState
	}
	var pages []string
	var args []any
	for _, scope := range scopes {
		for _, state := range states {
			conds := []string{"1"}
			if q.WorkID != "" {
				conds, args = append(conds, "work_id=?"), append(args, string(q.WorkID))
			}
			if !every {
				conds, args = append(conds, "scope_id=?"), append(args, string(scope))
			}
			if len(q.States) > 0 {
				conds, args = append(conds, stateOf+"=?"), append(args, string(state))
			}
			switch {
			case q.After == nil:
			case q.Order == storage.ExecutionByID:
				conds, args = append(conds, id+">?"), append(args, string(q.After.ID))
			default:
				// The first condition bounds the index's range and the
				// second leaves out, at the cursor's instant, the IDs up
				// to it.
				at, last := q.After.At.UnixNano(), string(q.After.ID)
				if q.Order.Descending() {
					conds = append(conds, created+"<=? AND ("+created+"<? OR "+id+">?)")
				} else {
					conds = append(conds, created+">=? AND ("+created+">? OR "+id+">?)")
				}
				args = append(args, at, at, last)
			}
			pages = append(pages, "SELECT "+created+" AS created_at, "+id+" AS execution_id FROM "+from+" WHERE "+strings.Join(conds, " AND ")+order+limit)
		}
	}
	for len(pages) > 1 {
		var merged []string
		for some := range slices.Chunk(pages, maxMerged) {
			merged = append(merged, "SELECT * FROM ("+strings.Join(some, ") UNION ALL SELECT * FROM (")+")"+order+limit)
		}
		pages = merged
	}
	return "SELECT record FROM (" + pages[0] + ") AS page CROSS JOIN executions ON executions.id=page.execution_id" + order, args
}
