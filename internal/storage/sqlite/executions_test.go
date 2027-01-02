package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
	modernsqlite "modernc.org/sqlite"
)

// indexRowsSeen counts the calls of the SQL function seen, which a test puts
// first in a statement's conditions so that it runs on every row visited.
var indexRowsSeen int

func init() {
	modernsqlite.MustRegisterScalarFunction("seen", 1, func(*modernsqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		indexRowsSeen++
		return int64(1), nil
	})
}

// seedAttempts writes 5000 attempts with SQL alone, four created in each
// second, over 50 Work: a hundredth cancelled, two running and the rest
// completed. The last Work is in scope small and the others in scope big.
var seedAttempts = []string{
	`INSERT INTO scopes VALUES ('big',NULL,'{}'),('small',NULL,'{}')`,
	`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<49)
		INSERT INTO works SELECT 'w'||i, CASE i WHEN 49 THEN 'small' ELSE 'big' END, NULL, CAST('{}' AS BLOB) FROM n`,
	`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<4999),
		x AS (SELECT i, printf('x%04d',i) AS id, 'w'||(i%50) AS work, CASE WHEN i IN (100,201) THEN 'running' WHEN i%100=7 THEN 'cancelled' ELSE 'completed' END AS state FROM n)
		INSERT INTO executions SELECT id, work, i/50+1, state='running', CAST(json_object('ID',id,'WorkID',work,'Attempt',i/50+1,'State',state,'CreatedAt',strftime('%Y-%m-%dT%H:%M:%SZ',1767225600+i/4,'unixepoch')) AS BLOB) FROM x`,
}

// TestExecutionQueriesReadOnlyTheirPage: whatever a query selects by, it
// visits the index rows of the page it returns, of each scope and state it
// names, and no other of the 5000 attempts', but for the rest of the
// instants it starts and ends in: the attempts before the cursor in its
// instant, and latest first the last instant's, to put them in ID order.
// Without the indexes the same statements visit every row, which is the
// control.
func TestExecutionQueriesReadOnlyTheirPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range seedAttempts {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	visited := func(q storage.ExecutionQuery) (rows, seen int) {
		t.Helper()
		query, args := queryExecutions(q)
		counted := strings.ReplaceAll(query, "WHERE 1", "WHERE seen(execution_id)")
		if counted == query {
			t.Fatalf("no condition to count rows by in %s", query)
		}
		indexRowsSeen = 0
		found, err := db.Query(counted, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer found.Close()
		for found.Next() {
			rows++
		}
		if err = found.Err(); err != nil {
			t.Fatal(err)
		}
		return rows, indexRowsSeen
	}
	const limit = 51
	middle := &storage.ExecutionKey{At: time.Unix(1767225600+600, 0), ID: "x2401"}
	running := []domain.ExecutionState{domain.ExecutionRunning}
	cancelled := []domain.ExecutionState{domain.ExecutionCancelled}
	queries := []struct {
		q     storage.ExecutionQuery
		pages int // of each scope and state named
		rows  int
	}{
		{storage.ExecutionQuery{}, 1, limit},
		{storage.ExecutionQuery{After: middle}, 1, limit},
		{storage.ExecutionQuery{States: running}, 1, 2},
		{storage.ExecutionQuery{States: cancelled}, 1, 50},
		{storage.ExecutionQuery{States: []domain.ExecutionState{domain.ExecutionHandoff}}, 1, 0},
		{storage.ExecutionQuery{States: append(running, cancelled...)}, 2, limit},
		{storage.ExecutionQuery{ScopeID: "small"}, 1, limit},
		{storage.ExecutionQuery{ScopeID: "small", States: running}, 1, 0},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, After: middle}, 2, limit},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, States: cancelled}, 2, 50},
	}
	for _, order := range []storage.ExecutionOrder{storage.ExecutionCreated, storage.ExecutionCreatedDesc} {
		for _, q := range queries {
			q.q.Order, q.q.Limit = order, limit
			rows, seen := visited(q.q)
			if bound := q.pages * (limit + 2*4); rows != q.rows || seen > bound {
				t.Errorf("%+v returned %d rows and visited %d, want %d and at most %d", q.q, rows, seen, q.rows, bound)
			}
		}
	}
	// By ID, a page ends at no instant, so it visits its own rows alone.
	for _, q := range []struct {
		q     storage.ExecutionQuery
		pages int
	}{
		{storage.ExecutionQuery{}, 1},
		{storage.ExecutionQuery{After: middle}, 1},
		{storage.ExecutionQuery{ScopeID: "small"}, 1},
		{storage.ExecutionQuery{ScopeID: "small", After: &storage.ExecutionKey{ID: "x2400"}}, 1},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, After: middle}, 2},
	} {
		q.q.Order, q.q.Limit = storage.ExecutionByID, limit
		if rows, seen := visited(q.q); rows != limit || seen > q.pages*(limit+1) {
			t.Errorf("%+v returned %d rows and visited %d, want %d and at most %d", q.q, rows, seen, limit, q.pages*(limit+1))
		}
	}
	if _, err = db.Exec("DROP INDEX execution_index_scope_id"); err != nil {
		t.Fatal(err)
	}
	if _, seen := visited(storage.ExecutionQuery{ScopeID: "small", Order: storage.ExecutionByID, Limit: limit}); seen <= limit+1 {
		t.Errorf("control: with no index a scope's page by ID visited %d rows, want more than the page", seen)
	}
	for _, index := range []string{"created", "state", "scope", "scope_state"} {
		if _, err = db.Exec("DROP INDEX execution_index_" + index); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range queries {
		q.q.Limit = limit
		if _, seen := visited(q.q); seen < 5000 {
			t.Errorf("control: with no index %+v visited %d rows, want every one", q.q, seen)
		}
	}
}

// TestAttemptPagesReadOnlyTheirPage: paging one Work's attempts by number
// visits the attempts it returns and no other of the Work's, however many it
// has had: its latest is one row (#1700). Without the key they are read
// through, the same statements visit every attempt, which is the control.
func TestAttemptPagesReadOnlyTheirPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`INSERT INTO scopes VALUES ('s',NULL,'{}')`,
		`INSERT INTO works VALUES ('job','s',NULL,CAST('{}' AS BLOB))`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
			INSERT INTO executions SELECT 'job/attempt/'||i, 'job', i, 0, CAST(json_object('ID','job/attempt/'||i,'WorkID','job','Attempt',i,'State','completed','CreatedAt','2026-01-01T00:00:00Z') AS BLOB) FROM n`,
	} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	after := func(n uint32) *storage.ExecutionKey { return &storage.ExecutionKey{Attempt: n} }
	for _, q := range []struct {
		q    storage.ExecutionQuery
		rows int
	}{
		{storage.ExecutionQuery{Order: storage.ExecutionAttemptDesc, Limit: 1}, 1},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, Limit: 20}, 20},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: after(4997)}, 3},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: after(2500), Limit: 20}, 20},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: after(5000)}, 0},
	} {
		q.q.WorkID = "job"
		query, args := queryExecutions(q.q)
		visit := func(query string) (rows, seen int) {
			t.Helper()
			indexRowsSeen = 0
			found, err := db.Query(query, args...)
			if err != nil {
				t.Fatal(err)
			}
			defer found.Close()
			for found.Next() {
				rows++
			}
			return rows, indexRowsSeen
		}
		counted := strings.Replace(query, "WHERE ", "WHERE seen(attempt) AND ", 1)
		if rows, seen := visit(counted); rows != q.rows || seen > q.rows+1 {
			t.Errorf("%+v returned %d rows and visited %d, want %d and no other", q.q, rows, seen, q.rows)
		}
		unindexed := strings.Replace(strings.Replace(counted, "FROM executions", "FROM executions NOT INDEXED", 1), "seen(attempt)", "seen(attempt)=1", 1)
		if _, seen := visit(unindexed); seen < 5000 {
			t.Errorf("control: without the key %+v visited %d rows, want every one", q.q, seen)
		}
	}
}

// TestWorkExecutionPagesReadOnlyTheirPage: a page of one Work's attempts, by
// creation or by ID and of any state or some, visits the index rows of the
// attempts it returns, and the rest of the instants it starts and ends in,
// whether the Work has had ten or 5000 (#1721). They come by creation, which
// a clock that stepped back put out of step with their numbers. Without the
// indexes the same statements visit every attempt of the Work, which is the
// control.
func TestWorkExecutionPagesReadOnlyTheirPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	do := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	do(`INSERT INTO scopes VALUES ('s',NULL,'{}')`)
	const many = 5000
	for work, n := range map[string]int{"few": 10, "job": many} {
		do(`INSERT INTO works VALUES (?,'s',NULL,CAST('{}' AS BLOB))`, work)
		// Two created in each second; the clock stepped back an hour before
		// the last five. One in a hundred failed.
		do(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?2)
			INSERT INTO executions SELECT printf('%s/%05d',?1,i), ?1, i, 0, CAST(json_object('ID',printf('%s/%05d',?1,i),'WorkID',?1,'Attempt',i,'State',CASE WHEN i%100=7 THEN 'failed' ELSE 'completed' END,
				'CreatedAt',strftime('%Y-%m-%dT%H:%M:%SZ',1767225600+i/2-CASE WHEN i>?2-5 THEN 3600 ELSE 0 END,'unixepoch')) AS BLOB) FROM n`, work, n)
	}
	visited := func(q storage.ExecutionQuery) (numbers []uint32, seen int) {
		t.Helper()
		query, args := queryExecutions(q)
		counted := strings.ReplaceAll(query, "WHERE 1", "WHERE seen(id)")
		if counted == query {
			t.Fatalf("no condition to count rows by in %s", query)
		}
		indexRowsSeen = 0
		found, err := db.Query(counted, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer found.Close()
		for found.Next() {
			var b []byte
			if err = found.Scan(&b); err != nil {
				t.Fatal(err)
			}
			var x domain.Execution
			if err = json.Unmarshal(b, &x); err != nil {
				t.Fatal(err)
			}
			numbers = append(numbers, x.Attempt)
		}
		if err = found.Err(); err != nil {
			t.Fatal(err)
		}
		return numbers, indexRowsSeen
	}
	middle := &storage.ExecutionKey{At: time.Unix(1767225600+1250, 0), ID: "job/02500"}
	failed := []domain.ExecutionState{domain.ExecutionFailed}
	up, down, byID := storage.ExecutionCreated, storage.ExecutionCreatedDesc, storage.ExecutionByID
	queries := []struct {
		q     storage.ExecutionQuery
		pages int // of each state named
		want  []uint32
	}{
		{storage.ExecutionQuery{WorkID: "few", Order: up, Limit: 6}, 1, []uint32{6, 7, 8, 9, 10, 1}},
		{storage.ExecutionQuery{WorkID: "job", Order: up, Limit: 6}, 1, []uint32{4996, 4997, 4998, 4999, 5000, 1}},
		{storage.ExecutionQuery{WorkID: "job", Order: down, Limit: 4}, 1, []uint32{4994, 4995, 4992, 4993}},
		{storage.ExecutionQuery{WorkID: "job", Order: up, After: middle, Limit: 3}, 1, []uint32{2501, 2502, 2503}},
		{storage.ExecutionQuery{WorkID: "job", Order: down, After: middle, Limit: 3}, 1, []uint32{2501, 2498, 2499}},
		{storage.ExecutionQuery{WorkID: "job", Order: down, States: failed, Limit: 2}, 1, []uint32{4907, 4807}},
		{storage.ExecutionQuery{WorkID: "job", Order: up, States: append(failed, domain.ExecutionCompleted), After: middle, Limit: 8}, 2, []uint32{2501, 2502, 2503, 2504, 2505, 2506, 2507, 2508}},
		{storage.ExecutionQuery{WorkID: "job", Order: up, States: []domain.ExecutionState{domain.ExecutionRunning}, Limit: 5}, 1, nil},
		{storage.ExecutionQuery{WorkID: "job", Order: byID, After: middle, Limit: 3}, 1, []uint32{2501, 2502, 2503}},
	}
	for _, q := range queries {
		got, seen := visited(q.q)
		if bound := q.pages * (q.q.Limit + 2*2); !slices.Equal(got, q.want) || seen > bound {
			t.Errorf("%+v returned %v and visited %d, want %v and at most %d", q.q, got, seen, q.want, bound)
		}
	}
	for _, index := range []string{"created", "state_created", "id"} {
		do("DROP INDEX executions_work_" + index)
	}
	for _, q := range queries {
		if q.q.WorkID != "job" || q.q.Order == byID {
			continue // By ID, the table's own key serves one Work's too.
		}
		if got, seen := visited(q.q); !slices.Equal(got, q.want) || seen < many {
			t.Errorf("control: with no index %+v returned %v and visited %d, want %v and every one", q.q, got, seen, q.want)
		}
	}
}

// TestExecutionIndexCoversEarlierAndForeignWrites: opening a store from
// before the index fills it from the attempts recorded, and its triggers
// keep it current for writes that never went through this binary's code (an
// older binary's, here raw SQL).
func TestExecutionIndexCoversEarlierAndForeignWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	do := func(statements ...string) {
		t.Helper()
		for _, q := range statements {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(q, err)
			}
		}
	}
	selected := func(label, want string, q storage.ExecutionQuery) {
		t.Helper()
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var got []string
		if err = s.View(ctx, func(tx storage.Tx) error {
			xs, err := tx.QueryExecutions(q)
			for _, x := range xs {
				got = append(got, string(x.ID))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("%s: selected %q, want %q", label, got, want)
		}
	}
	attempt := func(id, state, created string) string {
		return `CAST('{"ID":"` + id + `","WorkID":"w","State":"` + state + `","CreatedAt":"` + created + `"}' AS BLOB)`
	}
	// A store from before the index: no table, no triggers, no backfill.
	do(`DROP TRIGGER execution_index_insert`, `DROP TRIGGER execution_index_update`, `DROP TRIGGER execution_index_delete`,
		`DROP TABLE execution_index`, `DELETE FROM metadata WHERE key='backfill_execution_index'`,
		`INSERT INTO scopes VALUES ('s',NULL,'{}')`, `INSERT INTO works VALUES ('w','s',NULL,'{}')`,
		`INSERT INTO executions VALUES ('x2','w',2,0,`+attempt("x2", "failed", "2026-12-25T10:00:00.5Z")+`)`,
		// The same day's earlier instant, written five hours east.
		`INSERT INTO executions VALUES ('x1','w',1,0,`+attempt("x1", "failed", "2026-12-25T14:00:00+05:00")+`)`)
	failed := storage.ExecutionQuery{ScopeID: "s", States: []domain.ExecutionState{domain.ExecutionFailed}}
	selected("backfilled", "x1 x2", failed)
	do(`INSERT INTO executions VALUES ('x3','w',3,1,` + attempt("x3", "running", "2026-12-25T10:00:00.25Z") + `)`)
	selected("a foreign insert", "x1 x3 x2", storage.ExecutionQuery{})
	do(`UPDATE executions SET active=0,record=` + attempt("x3", "failed", "2026-12-25T10:00:00.25Z") + ` WHERE id='x3'`)
	selected("a foreign change of state", "x1 x3 x2", failed)
	do(`DELETE FROM executions WHERE id='x1'`)
	selected("a foreign delete", "x3 x2", failed)
	var indexed []string
	rows, err := db.Query(`SELECT execution_id FROM execution_index ORDER BY execution_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		indexed = append(indexed, id)
	}
	if !slices.Equal(indexed, []string{"x2", "x3"}) {
		t.Fatalf("the index holds %v after the delete", indexed)
	}
}
