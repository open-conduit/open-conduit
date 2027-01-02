package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// seedAttempts writes 5000 attempts with SQL alone, four created in each
// second, over 50 Work: a hundredth cancelled, two running and the rest
// completed. The last Work is in scope small and the others in scope big.
var seedAttempts = []string{
	`INSERT INTO scopes SELECT id, NULL, '{}' FROM unnest(ARRAY['big','small']) AS id`,
	`INSERT INTO works SELECT 'w'||i, CASE i WHEN 49 THEN 'small' ELSE 'big' END, NULL, 'ready', 'test.task', 'test', '', 0, 0, '{}' FROM generate_series(0,49) AS i`,
	`INSERT INTO executions(id,work_id,attempt,active,record,scope_id,state,created_at)
		SELECT x.id, x.work, i/50+1, x.state='running', convert_to(json_build_object('ID',x.id,'WorkID',x.work,'Attempt',i/50+1,'State',x.state,'CreatedAt',to_char(to_timestamp(1767225600+i/4) AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'))::text,'UTF8'),
			w.scope_id, x.state, (1767225600+i/4)::bigint*1000000000
		FROM generate_series(0,4999) AS i
		CROSS JOIN LATERAL (SELECT 'x'||lpad(i::text,4,'0') AS id, 'w'||(i%50) AS work, CASE WHEN i IN (100,201) THEN 'running' WHEN i%100=7 THEN 'cancelled' ELSE 'completed' END AS state) x
		JOIN works w ON w.id=x.work`,
}

// planNode is a node of EXPLAIN's plan, with what running it read.
type planNode struct {
	Relation string     `json:"Relation Name"`
	Rows     float64    `json:"Actual Rows"`
	Loops    float64    `json:"Actual Loops"`
	Filtered float64    `json:"Rows Removed by Filter"`
	Recheck  float64    `json:"Rows Removed by Index Recheck"`
	Plans    []planNode `json:"Plans"`
}

// read is how many rows of the executions table or its indexes the plan read.
func (n planNode) read() float64 {
	rows := 0.0
	if n.Relation == "executions" {
		rows = (n.Rows + n.Filtered + n.Recheck) * n.Loops
	}
	for _, p := range n.Plans {
		rows += p.read()
	}
	return rows
}

// TestExecutionQueriesReadOnlyTheirPage: whatever a query selects by, it
// reads the page it returns, of each scope and state it names, and no other
// of the 5000 attempts, but for the rest of the instants it starts and ends
// in: latest first, the server puts those in ID order by sorting at least 32
// rows at a time. Until the server has gathered statistics it may read every
// attempt the query selects, but still none that it doesn't.
// Without the indexes the same statements read every attempt, which is the
// control.
func TestExecutionQueriesReadOnlyTheirPage(t *testing.T) {
	ctx := context.Background()
	location := freshLocation(t)
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	raw(t, location, seedAttempts...)
	db, err := sql.Open("pgx", location)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	read := func(q storage.ExecutionQuery) (rows, read int, plan string) {
		t.Helper()
		query, args := postgres.QueryExecutionsStatement(q)
		var b []byte
		if err := db.QueryRow("EXPLAIN (ANALYZE, FORMAT JSON) "+query, append([]any{pgx.QueryExecModeExec}, args...)...).Scan(&b); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		var plans []struct{ Plan planNode }
		if err := json.Unmarshal(b, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("%s: %v", b, err)
		}
		return int(plans[0].Plan.Rows), int(plans[0].Plan.read()), string(b)
	}
	const limit = 51
	middle := &storage.ExecutionKey{At: time.Unix(1767225600+600, 0), ID: "x2401"}
	running := []domain.ExecutionState{domain.ExecutionRunning}
	cancelled := []domain.ExecutionState{domain.ExecutionCancelled}
	queries := []struct {
		q     storage.ExecutionQuery
		pages int // of each scope and state named
		rows  int
		// selected is how many attempts have a scope and state named, in
		// either direction from the cursor; 0 when it names neither.
		selected int
	}{
		{storage.ExecutionQuery{}, 1, limit, 0},
		{storage.ExecutionQuery{After: middle}, 1, limit, 0},
		{storage.ExecutionQuery{States: running}, 1, 2, 2},
		{storage.ExecutionQuery{States: cancelled}, 1, 50, 50},
		{storage.ExecutionQuery{States: []domain.ExecutionState{domain.ExecutionHandoff}}, 1, 0, 0},
		{storage.ExecutionQuery{States: append(running, cancelled...)}, 2, limit, 52},
		{storage.ExecutionQuery{ScopeID: "small"}, 1, limit, 100},
		{storage.ExecutionQuery{ScopeID: "small", States: running}, 1, 0, 0},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, After: middle}, 2, limit, 2600},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, States: cancelled}, 2, 50, 50},
	}
	for _, statistics := range []string{"none", "gathered"} {
		if statistics == "gathered" {
			raw(t, location, "ANALYZE executions")
		}
		for _, order := range []storage.ExecutionOrder{storage.ExecutionCreated, storage.ExecutionCreatedDesc} {
			for _, q := range queries {
				q.q.Order, q.q.Limit = order, limit
				// The page's own records are read by ID as well.
				bound := q.pages*(limit+36) + limit
				if statistics == "none" {
					bound = max(bound, q.selected+limit)
				}
				if rows, n, plan := read(q.q); rows != q.rows || n > bound {
					t.Errorf("statistics %s: %+v returned %d rows and read %d, want %d and at most %d\n%s", statistics, q.q, rows, n, q.rows, bound, plan)
				}
			}
		}
	}
	// By ID, a page of every attempt or of each scope is a range of an index.
	byID := []struct {
		q     storage.ExecutionQuery
		pages int
	}{
		{storage.ExecutionQuery{}, 1},
		{storage.ExecutionQuery{After: middle}, 1},
		{storage.ExecutionQuery{ScopeID: "small"}, 1},
		{storage.ExecutionQuery{ScopeID: "small", After: &storage.ExecutionKey{ID: "x2400"}}, 1},
		{storage.ExecutionQuery{Within: []domain.ID{"small", "big"}, After: middle}, 2},
	}
	for _, q := range byID {
		q.q.Order, q.q.Limit = storage.ExecutionByID, limit
		if rows, n, plan := read(q.q); rows != limit || n > (q.pages+1)*limit {
			t.Errorf("%+v returned %d rows and read %d, want %d and at most %d\n%s", q.q, rows, n, limit, (q.pages+1)*limit, plan)
		}
	}
	// One Work's attempts by number are a range of the key that keeps them
	// unique: its latest is one row, however many it has had (#1700).
	raw(t, location, `INSERT INTO works SELECT 'job', 'small', NULL, 'ready', 'test.job', 'test', '', 0, 0, '{}'`,
		`INSERT INTO executions(id,work_id,attempt,active,record,scope_id,state,created_at) SELECT 'job/'||i,'job',i,false,convert_to('{}','UTF8'),'small','completed',i FROM generate_series(1,5000) i`, "ANALYZE executions")
	for _, q := range []struct {
		q    storage.ExecutionQuery
		rows int
	}{
		{storage.ExecutionQuery{Order: storage.ExecutionAttemptDesc, Limit: 1}, 1},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: 4997}}, 3},
		{storage.ExecutionQuery{Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: 2500}, Limit: 20}, 20},
	} {
		q.q.WorkID = "job"
		if rows, n, plan := read(q.q); rows != q.rows || n > q.rows {
			t.Errorf("%+v returned %d rows and read %d, want %d and no other\n%s", q.q, rows, n, q.rows, plan)
		}
	}
	// By creation or by ID, a page of one Work's reads the page, and the few
	// more the server sorts at a time, however many it has had (#1721).
	completed := []domain.ExecutionState{domain.ExecutionCompleted}
	ofJob := []storage.ExecutionQuery{
		{Order: storage.ExecutionCreated},
		{Order: storage.ExecutionCreatedDesc},
		{Order: storage.ExecutionCreated, After: &storage.ExecutionKey{At: time.Unix(0, 2500), ID: "job/2500"}},
		{Order: storage.ExecutionCreatedDesc, After: &storage.ExecutionKey{At: time.Unix(0, 2500), ID: "job/2500"}},
		{Order: storage.ExecutionCreatedDesc, States: completed},
		{Order: storage.ExecutionByID},
	}
	for _, q := range ofJob {
		q.WorkID, q.Limit = "job", limit
		// The page's own records are read by ID as well.
		if rows, n, plan := read(q); rows != limit || n > 2*limit+36 {
			t.Errorf("%+v returned %d rows and read %d, want %d and at most %d\n%s", q, rows, n, limit, 2*limit+36, plan)
		}
	}
	none := storage.ExecutionQuery{WorkID: "job", States: running, Limit: limit}
	if rows, n, plan := read(none); rows != 0 || n > limit {
		t.Errorf("%+v returned %d rows and read %d, want none\n%s", none, rows, n, plan)
	}
	raw(t, location, "DROP INDEX executions_work_created, executions_work_state_created, executions_work_id")
	if _, n, _ := read(storage.ExecutionQuery{WorkID: "job", Order: storage.ExecutionCreatedDesc, Limit: limit}); n <= 2*limit+36 {
		t.Errorf("control: with no index a Work's page read %d rows, want more than the page", n)
	}
	raw(t, location, "DELETE FROM executions WHERE work_id='job'")
	raw(t, location, "DROP INDEX executions_created, executions_state_created, executions_scope_created, executions_scope_state_created, executions_scope_id")
	if _, n, _ := read(storage.ExecutionQuery{ScopeID: "small", Order: storage.ExecutionByID, Limit: limit}); n <= 2*limit {
		t.Errorf("control: with no index a scope's page by ID read %d rows, want more than the page", n)
	}
	for _, q := range queries {
		q.q.Limit = limit
		if _, n, _ := read(q.q); n < 5000 {
			t.Errorf("control: with no index %+v read %d rows, want every one", q.q, n)
		}
	}
}

// TestOpeningOlderStateFillsTheAttemptColumns: state from before the columns
// QueryExecutions reads gains them, filled from the attempts it holds, and
// state an older binary went on writing after a restore made them has them
// brought up to date, once. One attempt's summary holds a NUL byte, which
// the server's own JSON functions refuse.
func TestOpeningOlderStateFillsTheAttemptColumns(t *testing.T) {
	ctx := context.Background()
	location := freshLocation(t)
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	c := conformance.NewClock()
	if err = s.Transact(ctx, storage.Guard{Now: c.Now()}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(domain.Event{ID: "e1", Type: "test.event", Source: "test", DeliveryID: "d1", OccurredAt: c.Now(), ReceivedAt: c.Now()}); err != nil {
			return err
		}
		if err := tx.PutExecution(domain.Execution{ID: "x1", WorkID: "work", ExecutorBinding: "run", Attempt: 1, State: domain.ExecutionPending, TriggerID: "e1"}, 0); err != nil {
			return err
		}
		if _, err := tx.Claim("x1", "owner", time.Minute); err != nil {
			return err
		}
		x, err := tx.Execution("x1")
		if err != nil {
			return err
		}
		x.State, x.Outcome = domain.ExecutionFailed, &domain.Outcome{Kind: domain.OutcomeFailed, Summary: "a NUL \x00 byte"}
		if err = tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		return tx.PutExecution(domain.Execution{ID: "x2", WorkID: "work", ExecutorBinding: "run", Attempt: 2, State: domain.ExecutionPending, TriggerID: "e1"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	older := fmt.Sprintf("UPDATE metadata SET value='%d' WHERE key='record_format'", postgres.ExecutionColumnsFormat-1)
	for _, from := range []struct {
		name       string
		statements []string
	}{
		{"before the columns", []string{older, "ALTER TABLE executions DROP COLUMN scope_id, DROP COLUMN state, DROP COLUMN created_at"}},
		{"with columns an older binary left behind", []string{older, "UPDATE executions SET state='running' WHERE id='x1'", "UPDATE executions SET scope_id=NULL, state=NULL, created_at=NULL WHERE id='x2'"}},
	} {
		raw(t, location, from.statements...)
		if s, err = postgres.Open(ctx, location); err != nil {
			t.Fatalf("%s: %v", from.name, err)
		}
		if err = s.View(ctx, func(tx storage.Tx) error {
			for state, want := range map[domain.ExecutionState]string{domain.ExecutionFailed: "x1", domain.ExecutionPending: "x2", domain.ExecutionRunning: ""} {
				xs, err := tx.QueryExecutions(storage.ExecutionQuery{ScopeID: "scope", States: []domain.ExecutionState{state}})
				if err != nil {
					return err
				}
				var got []string
				for _, x := range xs {
					got = append(got, string(x.ID))
				}
				if strings.Join(got, " ") != want {
					t.Errorf("%s: %s attempts are %q, want %q", from.name, state, got, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err = s.IntegrityCheck(ctx); err != nil {
			t.Errorf("%s: %v", from.name, err)
		}
		s.Close()
	}
}
