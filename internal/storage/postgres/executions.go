package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// An execution query (storage.ExecutionQuery) reads through three columns
// kept beside an attempt's record, as a Work query reads through the works
// table's: its Work's scope, its state and its creation, in Unix
// nanoseconds. A Work's scope and an attempt's creation never change, so an
// update writes the state alone.
//
// The columns came after the table (format 6), and what they hold is
// derived, so a snapshot leaves them out as it does the indexes: opening
// older state and restoring a snapshot both fill them (fillExecutions). They
// are NULL only until then, which the integrity check holds them to.

// executionsCreated adds the columns and the index over every attempt.
var executionsCreated = derivedObject{"executions_created", []string{
	`ALTER TABLE executions ADD COLUMN IF NOT EXISTS scope_id ` + textC + `, ADD COLUMN IF NOT EXISTS state ` + textC + `, ADD COLUMN IF NOT EXISTS created_at BIGINT`,
	`CREATE INDEX IF NOT EXISTS executions_created ON executions(created_at, id)`,
}}

// executionColumnsFormat is the record format from which every write of an
// attempt keeps its columns.
const executionColumnsFormat = 6

// executionsPerFill is how many attempts fillExecutions reads at a time.
const executionsPerFill = 1000

// fillExecutions brings every attempt's columns to what its record and its
// Work say. The records are decoded here, not by the server, whose JSON
// functions refuse an escaped NUL byte, which a record's free text may hold.
// It ends by having the server gather statistics on the columns, which it
// would otherwise get to in its own time: until it has, it takes few attempts
// to be in any one scope or state, and reads all of them for a page.
func fillExecutions(ctx context.Context, tx *sql.Tx) error {
	after := ""
	for {
		var ids, states []string
		var created []int64
		if err := eachRow(ctx, tx, `SELECT id, record FROM executions WHERE id>$1 ORDER BY id LIMIT $2`, []any{after, executionsPerFill}, func(rows *sql.Rows) error {
			var id string
			var b []byte
			if err := rows.Scan(&id, &b); err != nil {
				return err
			}
			x, err := decode[domain.Execution](b)
			if err != nil {
				return err
			}
			ids, states, created = append(ids, id), append(states, string(x.State)), append(created, x.CreatedAt.UnixNano())
			return nil
		}); err != nil {
			return err
		}
		if len(ids) == 0 {
			_, err := tx.ExecContext(ctx, "ANALYZE executions")
			return mapError(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE executions x SET scope_id=w.scope_id, state=f.state, created_at=f.created_at
			FROM unnest($1::text[],$2::text[],$3::bigint[]) AS f(id,state,created_at), works w
			WHERE x.id=f.id AND w.id=x.work_id AND (x.scope_id, x.state, x.created_at) IS DISTINCT FROM (w.scope_id, f.state, f.created_at)`, ids, states, created); err != nil {
			return mapError(err)
		}
		after = ids[len(ids)-1]
	}
}

// checkExecutions holds every attempt's columns to its record and its Work,
// which a dump, and so the verifier, doesn't see. State from before the
// columns has none to check.
func checkExecutions(ctx context.Context, tx *sql.Tx, schema string) error {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='executions' AND column_name='created_at')`, schema).Scan(&present); err != nil || !present {
		return mapError(err)
	}
	return eachRow(ctx, tx, `SELECT x.id, x.scope_id IS NOT DISTINCT FROM w.scope_id, x.state, x.created_at, x.record FROM executions x JOIN works w ON w.id=x.work_id`, nil, func(rows *sql.Rows) error {
		var id string
		var scoped bool
		var state sql.NullString
		var created sql.NullInt64
		var b []byte
		if err := rows.Scan(&id, &scoped, &state, &created, &b); err != nil {
			return err
		}
		x, err := decode[domain.Execution](b)
		if err != nil {
			return err
		}
		if !scoped || state.String != string(x.State) || !created.Valid || created.Int64 != x.CreatedAt.UnixNano() {
			return badSnapshot("the executions row %v doesn't agree with its record", id)
		}
		return nil
	})
}

// eachRow runs query and hands fn each row as the server sends it.
func eachRow(ctx context.Context, tx *sql.Tx, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return mapError(err)
	}
	for rows.Next() {
		if err = fn(rows); err != nil {
			return errors.Join(err, rows.Close())
		}
	}
	return mapError(errors.Join(rows.Err(), rows.Close()))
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
	query, a := queryExecutions(q)
	// Planned for the values asked for: few attempts are in some states and
	// scopes and most in others, and a plan kept for any value could walk
	// every attempt to find that none is running, or sort all of a Work's
	// to find its latest.
	return list[domain.Execution](t, query, append([]any{pgx.QueryExecModeExec}, a...)...)
}

// attemptPage is QueryExecutions's statement for q, which pages one Work's
// attempts by number, with its arguments: a range of the key that keeps them
// unique, so it reads the attempts it returns alone.
func attemptPage(q storage.ExecutionQuery) (string, args) {
	var a args
	query := "SELECT record FROM executions WHERE work_id=" + a.add(string(q.WorkID))
	past, order := ">", ""
	if q.Order.Descending() {
		past, order = "<", " DESC"
	}
	if q.After != nil {
		query += " AND attempt" + past + a.add(int64(q.After.Attempt))
	}
	query += " ORDER BY attempt" + order
	if q.Limit > 0 {
		query += " LIMIT " + a.add(int64(q.Limit))
	}
	return query, a
}

// queryExecutions is QueryExecutions's statement for q, with its arguments. q
// may select some attempts, and names no scope with a Work (WithinWork). But
// for one Work's attempts by number (attemptPage), it reads a page of each
// scope, or of the Work, and state q names from their index and merges them,
// so a page costs a page of each, not every attempt in them, and reads the
// records of the attempts it returns alone.
func queryExecutions(q storage.ExecutionQuery) (string, args) {
	if q.ByAttemptAlone() {
		return attemptPage(q)
	}
	var a args
	order := func(table string) string {
		switch {
		case q.Order == storage.ExecutionByID:
			return " ORDER BY " + table + "id"
		case q.Order.Descending():
			return " ORDER BY " + table + "created_at DESC, " + table + "id"
		}
		return " ORDER BY " + table + "created_at, " + table + "id"
	}
	limit := ""
	if q.Limit > 0 {
		limit = " LIMIT " + a.add(int64(q.Limit))
	}
	after := ""
	switch {
	case q.After == nil:
	case q.Order == storage.ExecutionByID:
		after = " AND id>" + a.add(string(q.After.ID))
	default:
		// The first condition bounds the index's range and the second
		// leaves out, at the cursor's instant, the IDs up to it.
		at, id := a.add(q.After.At.UnixNano()), a.add(string(q.After.ID))
		if q.Order.Descending() {
			after = " AND created_at<=" + at + " AND (created_at<" + at + " OR id>" + id + ")"
		} else {
			after = " AND created_at>=" + at + " AND (created_at>" + at + " OR id>" + id + ")"
		}
	}
	// A page takes the attempts one of each of these narrows to.
	scopes, every := q.Scopes()
	inScope := []string{""}
	if !every {
		inScope = nil
		for _, scope := range scopes {
			inScope = append(inScope, " AND scope_id="+a.add(string(scope)))
		}
	}
	inState := []string{""}
	if len(q.States) > 0 {
		inState = nil
		for _, state := range slices.Compact(slices.Sorted(slices.Values(q.States))) {
			inState = append(inState, " AND state="+a.add(string(state)))
		}
	}
	ofWork := ""
	if q.WorkID != "" {
		ofWork = " AND work_id=" + a.add(string(q.WorkID))
	}
	var pages []string
	for _, scope := range inScope {
		for _, state := range inState {
			pages = append(pages, "SELECT created_at, id FROM executions WHERE TRUE"+ofWork+scope+state+after+order("")+limit)
		}
	}
	page := pages[0]
	if len(pages) > 1 {
		page = "(" + strings.Join(pages, ") UNION ALL (") + ")" + order("") + limit
	}
	// Each record is looked up by its ID: the server may answer a join by
	// reading every attempt.
	return "SELECT (SELECT record FROM executions WHERE id=page.id) FROM (" + page + ") page" + order("page."), a
}
