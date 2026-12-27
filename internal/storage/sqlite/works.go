package sqlite

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// A Work query (storage.WorkQuery) reads through expression indexes over
// the records, like works_live: each filter, order and facet has one, so
// what a query reads follows the Work it selects, not the history
// retained. Queries must repeat these exact expressions for SQLite to use
// the indexes.

// nanos is the Unix time in nanoseconds of the RFC 3339 time at path in a
// record, as Go writes it: whole seconds through unixepoch, which takes the
// offset into account, plus the fraction's digits, padded to nine. It
// orders times exactly as time.Time does, whatever their zones.
func nanos(path string) string { return nanosOf("json_extract(CAST(record AS TEXT),'" + path + "')") }

// nanosOf is nanos of the time the expression t reads.
func nanosOf(t string) string {
	return "(unixepoch(" + t + ")*1000000000+CAST(substr(CASE WHEN substr(" + t + ",20,1)='.' THEN substr(" + t + ",21,length(" + t + ")-20-CASE WHEN substr(" + t + ",-1)='Z' THEN 1 ELSE 6 END) ELSE '' END||'000000000',1,9) AS INTEGER))"
}

var (
	workCreated = nanos("$.CreatedAt")
	workUpdated = nanos("$.UpdatedAt")
)

const (
	workState = "json_extract(CAST(record AS TEXT),'$.State')"
	workKind  = "json_extract(CAST(record AS TEXT),'$.Kind')"
	// workSource is storage.WorkSource: the source of the first
	// correlation key other than the lineage key, else the kind. A Work
	// owns one lineage key, and any key it gains after it is appended, so
	// only the first two keys need looking at (an index expression can't
	// search the list).
	workSource = "coalesce(CASE WHEN json_extract(CAST(record AS TEXT),'$.CorrelationKeys[0].Source')='" + domain.LineageSource + "' " +
		"THEN json_extract(CAST(record AS TEXT),'$.CorrelationKeys[1].Source') " +
		"ELSE json_extract(CAST(record AS TEXT),'$.CorrelationKeys[0].Source') END," + workKind + ")"
	// workExecutor is the Work's LatestExecutor, "" before one is recorded.
	workExecutor = "coalesce(json_extract(CAST(record AS TEXT),'$.LatestExecutor'),'')"
)

// workIndexes serve storage.WorkQuery. works_created and works_updated
// list Work in either order. works_state_created and works_state_updated
// list the Work in one state in either order, so a page of Work in some
// states reads a page of each, and count Work by state;
// works_executor_created and works_executor_updated do the same for one
// executor's Work in one state. works_scope and works_source find Work by
// scope and by source and step through their distinct values, as
// works_executor_updated does executors; works_parent finds a Work's
// children.
var workIndexes = []string{
	`CREATE INDEX IF NOT EXISTS works_created ON works(` + workCreated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_updated ON works(` + workUpdated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_state_created ON works(` + workState + `, ` + workCreated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_state_updated ON works(` + workState + `, ` + workUpdated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_executor_created ON works(` + workExecutor + `, ` + workState + `, ` + workCreated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_executor_updated ON works(` + workExecutor + `, ` + workState + `, ` + workUpdated + `, id)`,
	`CREATE INDEX IF NOT EXISTS works_scope ON works(scope_id, ` + workState + `)`,
	// works_source_subject replaces works_source, which indexed the first
	// key's source whatever it was.
	`DROP INDEX IF EXISTS works_source`,
	`CREATE INDEX IF NOT EXISTS works_source_subject ON works(` + workSource + `, ` + workState + `)`,
	`CREATE INDEX IF NOT EXISTS works_parent ON works(parent_id)`,
}

// workWhere is q's filters as a condition on works, with its arguments. A
// key names a few Work, so it drives the read: the other filters are then
// checked on those, each behind a unary plus so that the planner can't
// drive it by one of them.
func workWhere(q storage.WorkQuery) (string, []any) {
	conds, args := []string{"1"}, []any{}
	field := func(expr string) string {
		if q.Key != "" || q.KeyPrefix != (domain.CorrelationKey{}) {
			return "+" + expr
		}
		return expr
	}
	in := func(expr string, values []string) {
		marks := make([]string, len(values))
		for i, v := range values {
			marks[i] = "?"
			args = append(args, v)
		}
		conds = append(conds, field(expr)+" IN ("+strings.Join(marks, ",")+")")
	}
	if len(q.States) > 0 {
		states := make([]string, len(q.States))
		for i, s := range q.States {
			states[i] = string(s)
		}
		in(workState, states)
	}
	if q.ScopeID != "" {
		conds, args = append(conds, field("scope_id")+"=?"), append(args, string(q.ScopeID))
	}
	if q.Within != nil {
		if len(q.Within) == 0 {
			conds = append(conds, "0")
		} else {
			within := make([]string, len(q.Within))
			for i, id := range q.Within {
				within[i] = string(id)
			}
			in("scope_id", within)
		}
	}
	if q.Key != "" {
		// The primary key leads with the source, which q doesn't name, so
		// step through the few there are.
		from, to := storage.KeysBeneath(q.Key)
		arm := "SELECT work_id FROM (" + distinct("correlations", "source", "", "1") + ") CROSS JOIN correlations WHERE source=v AND external_id"
		conds, args = append(conds, "id IN ("+arm+"=? UNION ALL "+arm+">=? AND external_id<?)"), append(args, q.Key, from, to)
	}
	if p := q.KeyPrefix; p != (domain.CorrelationKey{}) {
		owners := "SELECT work_id FROM correlations WHERE source=? AND external_id>=?"
		args = append(args, p.Source, p.ExternalID)
		if end, ok := storage.PrefixEnd(p.ExternalID); ok {
			owners, args = owners+" AND external_id<?", append(args, end)
		}
		conds = append(conds, "id IN ("+owners+")")
	}
	if q.Kind != "" {
		conds, args = append(conds, field(workKind)+"=?"), append(args, q.Kind)
	}
	if q.ParentID != "" {
		conds, args = append(conds, field("parent_id")+"=?"), append(args, string(q.ParentID))
	}
	if len(q.Sources) > 0 {
		in(workSource, q.Sources)
	}
	if q.Executor != "" {
		conds, args = append(conds, field(workExecutor)+"=?"), append(args, q.Executor)
	}
	if !q.UpdatedSince.IsZero() {
		conds, args = append(conds, field(workUpdated)+">=?"), append(args, q.UpdatedSince.UnixNano())
	}
	return strings.Join(conds, " AND "), args
}

func (t *transaction) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	if !q.Order.Valid() {
		return nil, storage.ErrInvalid
	}
	query, args := queryWorks(q)
	return list[domain.Work](t, query, args...)
}

// queryWorks is QueryWorks's statement for q, with its arguments. With
// states it reads a page of each state from its ordered index and merges
// them, so a page costs a page a state, not every Work in them.
func queryWorks(q storage.WorkQuery) (string, []any) {
	key := workCreated
	if q.Order == storage.WorkUpdated || q.Order == storage.WorkUpdatedDesc {
		key = workUpdated
	}
	dir, cmp := "ASC", ">"
	if q.Order.Descending() {
		dir, cmp = "DESC", "<"
	}
	limit := q.Limit
	if limit <= 0 {
		limit = -1
	}
	branch := func(q storage.WorkQuery) (string, []any) {
		where, args := workWhere(q)
		if q.After != nil {
			where += " AND (" + key + ",id)" + cmp + "(?,?)"
			args = append(args, q.After.At.UnixNano(), string(q.After.ID))
		}
		return "SELECT record, " + key + " AS k, id FROM works WHERE " + where + " ORDER BY k " + dir + ", id " + dir + " LIMIT ?", append(args, limit)
	}
	if len(q.States) <= 1 {
		query, args := branch(q)
		return "SELECT record FROM (" + query + ")", args
	}
	var parts []string
	var args []any
	for _, state := range slices.Compact(slices.Sorted(slices.Values(q.States))) {
		one := q
		one.States = []domain.WorkState{state}
		query, a := branch(one)
		parts, args = append(parts, "SELECT * FROM ("+query+")"), append(args, a...)
	}
	return "SELECT record FROM (" + strings.Join(parts, " UNION ALL ") + ") ORDER BY k " + dir + ", id " + dir + " LIMIT ?", append(args, limit)
}

func (t *transaction) CountWorks(q storage.WorkQuery) (int, error) {
	query, args := countWorks(q)
	var n int
	err := t.queryRow(query, args...).Scan(&n)
	return n, mapError(err)
}

func countWorks(q storage.WorkQuery) (string, []any) {
	where, args := workWhere(q)
	return "SELECT count(*) FROM works WHERE " + where, args
}

// WorkFacets counts the Work q selects, then finds each distinct scope,
// source and executor by stepping through its index from one value to the
// next (each step a search, not a scan) and keeps those a selected Work
// has, each found by a search that stops at the first.
func (t *transaction) WorkFacets(q storage.WorkQuery) (storage.WorkFacets, error) {
	f := storage.WorkFacets{ScopeIDs: []domain.ID{}, Sources: []string{}, Executors: []string{}}
	var err error
	if f.Count, err = t.CountWorks(q); err != nil || f.Count == 0 {
		return f, err
	}
	scopes, sources, executors, args := facetQueries(q)
	ids, err := t.strings(scopes, args...)
	if err != nil {
		return f, err
	}
	for _, s := range ids {
		f.ScopeIDs = append(f.ScopeIDs, domain.ID(s))
	}
	if f.Sources, err = t.strings(sources, args...); err != nil {
		return f, err
	}
	f.Executors, err = t.strings(executors, args...)
	return f, err
}

// facetQueries are WorkFacets's statements for q's distinct scopes,
// sources and executors, which take the same arguments.
func facetQueries(q storage.WorkQuery) (scopes, sources, executors string, args []any) {
	where, args := workWhere(q)
	scopes = "SELECT s.id FROM scopes s WHERE EXISTS(SELECT 1 FROM works WHERE works.scope_id=s.id AND " + where + ") ORDER BY s.id"
	sources = distinct("works", workSource, "", "EXISTS(SELECT 1 FROM works WHERE "+workSource+"=v AND "+where+")")
	executors = distinct("works", workExecutor, "''", "EXISTS(SELECT 1 FROM works WHERE "+workExecutor+"=v AND "+where+")")
	return scopes, sources, executors, args
}

// distinct is a query for the distinct values of expr in table above
// after (SQL; "" for none) that keep: a recursive step from each value to
// the least one above it, which reads one index entry a value.
func distinct(table, expr, after, keep string) string {
	first := "SELECT min(" + expr + ") FROM " + table
	if after != "" {
		first += " WHERE " + expr + ">" + after
	}
	return "WITH RECURSIVE d(v) AS (" + first + " UNION ALL SELECT (SELECT min(" + expr + ") FROM " + table + " WHERE " + expr + ">d.v) FROM d WHERE d.v IS NOT NULL) " +
		"SELECT v FROM d WHERE v IS NOT NULL AND " + keep + " ORDER BY v"
}

// strings reads one text column.
func (t *transaction) strings(query string, args ...any) ([]string, error) {
	rows, err := t.query(query, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		t.rows++
		var s string
		if err = rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (t *transaction) PublishFinishedArtifacts(id domain.ID, refs []domain.ArtifactRef) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if !x.State.Terminal() {
		return storage.ErrInvalid
	}
	x, changed, err := storage.PublishedArtifacts(x, refs)
	if err != nil || !changed {
		return err
	}
	x.Revision++
	x.UpdatedAt = t.now
	return t.writeExecution(x, true)
}

func (t *transaction) SetExecutionExecutor(id domain.ID, executor string) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if executor == "" {
		return storage.ErrInvalid
	}
	if x.Executor != "" {
		if x.Executor == executor {
			return nil
		}
		return storage.ErrConflict
	}
	x.Executor = executor
	if err = t.writeExecution(x, true); err != nil {
		return err
	}
	var latest uint32
	if err = t.queryRow("SELECT max(attempt) FROM executions WHERE work_id=?", x.WorkID).Scan(&latest); err != nil {
		return mapError(err)
	}
	if x.Attempt != latest {
		return nil
	}
	w, err := t.Work(x.WorkID)
	if err != nil {
		return err
	}
	return t.setLatestExecutor(w, executor)
}
