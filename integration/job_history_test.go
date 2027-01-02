package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// repeatRun gives like's Work n more finished runs, numbered from the one
// after it, each a copy of like's record with summary as its outcome's. It
// writes them with SQL, as the store at db keeps them, so thousands take a
// moment.
func repeatRun(t testing.TB, db *sql.DB, onPostgres bool, like domain.Execution, n int, summary string) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	first := like.Attempt + 1
	for from := first; from < first+uint32(n); {
		var rows []string
		var args []any
		add := func(v any) string {
			args = append(args, v)
			if onPostgres {
				return fmt.Sprintf("$%d", len(args))
			}
			return "?"
		}
		for ; len(rows) < 500 && from < first+uint32(n); from++ {
			x := like
			x.Attempt, x.ID = from, domain.ID(fmt.Sprintf("%s/attempt/%d", like.WorkID, from))
			outcome := *like.Outcome
			outcome.Summary = summary
			x.Outcome = &outcome
			record, err := json.Marshal(x)
			if err != nil {
				t.Fatal(err)
			}
			row := []string{add(string(x.ID)), add(string(x.WorkID)), add(int64(x.Attempt))}
			if onPostgres {
				row = append(row, add(false), add(record), "(SELECT scope_id FROM works WHERE id="+row[1]+")", add(string(x.State)), add(x.CreatedAt.UnixNano()))
			} else {
				row = append(row, add(0), add(record))
			}
			rows = append(rows, "("+strings.Join(row, ",")+")")
		}
		columns := "id,work_id,attempt,active,record"
		if onPostgres {
			columns += ",scope_id,state,created_at"
		}
		if _, err := tx.Exec("INSERT INTO executions("+columns+") VALUES "+strings.Join(rows, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// jobRunCost is what one run of a job costs that has already had runs of
// them, from its trigger being accepted to its end being announced: the run
// records read through the store's contract, and every row its write
// transactions read or changed, which counts what the store reads on its own
// account too. With scan the store answers each query for some runs from all
// of the Work's, as it did before it paged them by number.
func jobRunCost(t *testing.T, location func(*testing.T) string, runs int, scan bool) (records int, rows int64) {
	works := 0
	start := utc(2026, 12, 21, 5, 17)
	e := &scEnv{t: t, clock: &ghClock{t: start}, path: filepath.Join(t.TempDir(), "conduit.db"), entry: scEntry(`[{"name":"report"}]`), enabled: true, x: &jobExecutor{}, attempts: map[domain.ID]runtime.Attempt{},
		wrap: func(s storage.Store) storage.Store {
			s.(storage.TransactionTimer).TimeTransactions(func(x storage.TransactionTiming) { rows += x.Rows })
			return runReads{s, &records, &works, &scan}
		}}
	driver, at := "sqlite", e.path
	if location != nil {
		driver, at = "pgx", location(t)
		e.on = func() (closingStore, error) { return postgres.Open(context.Background(), at) }
	}
	e.open()
	e.putScope()
	e.register()
	run := func(delivery string) {
		t.Helper()
		e.manual("report", delivery)
		e.pass()
		e.finish("report")
		if ended := e.publishRuns(); len(ended) != 1 || ended[0].Type != sc.TypeRunCompleted {
			t.Fatalf("with %d runs behind it, a run announced %+v, want its own end", runs, ended)
		}
	}
	run("first")
	work := domain.ID(sc.WorkID(scNS, "report"))
	var first domain.Execution
	e.read(func(tx storage.Tx) (err error) { first, _, err = storage.LatestAttempt(tx, work); return err })
	db, err := sql.Open(driver, at)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repeatRun(t, db, location != nil, first, runs-1, "job ran")
	e.read(func(tx storage.Tx) error { return sc.MarkEndedInTx(tx, work, uint32(runs)) })

	records, rows = 0, 0
	run("next")
	spent, moved := records, rows
	e.read(func(tx storage.Tx) error {
		x, _, err := storage.LatestAttempt(tx, work)
		if err != nil || x.Attempt != uint32(runs)+1 || x.State != domain.ExecutionCompleted {
			t.Errorf("the job's latest run is %d, %s (%v), want %d, completed", x.Attempt, x.State, err, runs+1)
		}
		return nil
	})
	return spent, moved
}

func jobRunCostsTheSame(t *testing.T, location func(*testing.T) string) {
	few, fewRows := jobRunCost(t, location, 10, false)
	many, manyRows := jobRunCost(t, location, 10_000, false)
	if few == 0 || many != few {
		t.Errorf("a run read %d run records after 10,000 runs and %d after ten, want the same", many, few)
	}
	if manyRows > fewRows {
		t.Errorf("a run's write transactions read %d rows after 10,000 runs and %d after ten, want no more", manyRows, fewRows)
	}
	t.Logf("a run reads %d run records; its writes read %d rows after ten runs and %d after 10,000", few, fewRows, manyRows)
	if scanned, _ := jobRunCost(t, location, 1_000, true); scanned < 1_000 {
		t.Errorf("negative control: a store that reads every run read only %d after 1,000; the bound catches nothing", scanned)
	}
}

// TestJobRunCostsTheSameHoweverManyItHasHad: a scheduled job's Work keeps a
// record of every run, and a run reads only what it needs of them, so one
// after 10,000 costs what one after ten does, from trigger to its end being
// announced (#1700).
func TestJobRunCostsTheSameHoweverManyItHasHad(t *testing.T) { jobRunCostsTheSame(t, nil) }

// TestPostgresJobRunCostsTheSameHoweverManyItHasHad is
// TestJobRunCostsTheSameHoweverManyItHasHad on PostgreSQL.
func TestPostgresJobRunCostsTheSameHoweverManyItHasHad(t *testing.T) {
	dsn := pgDSN(t)
	jobRunCostsTheSame(t, func(t *testing.T) string { return pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "job-history") })
}

// jobPagesCostTheSame seeds two jobs, one with ten runs and one with 10,000,
// in the store open makes, and holds the rows each page of their runs reads to
// the runs on it: the store counts every row it reads for a transaction.
func jobPagesCostTheSame(t *testing.T, driver, at string, open func() (closingStore, error)) {
	ctx, now := context.Background(), utc(2026, 12, 21, 5, 17)
	s, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var rows int64
	s.(storage.TransactionTimer).TimeTransactions(func(x storage.TransactionTiming) { rows = x.Rows })
	transact := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := s.Transact(ctx, storage.Guard{Now: now}, fn); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open(driver, at)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	transact(func(tx storage.Tx) error {
		if _, _, err := tx.AcceptEvent(domain.Event{ID: "trigger", Type: "test.event", Source: "test", DeliveryID: "trigger", OccurredAt: now, ReceivedAt: now}); err != nil {
			return err
		}
		return tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0)
	})
	jobs := map[domain.ID]int{"few": 10, "many": 10_000}
	for work, runs := range jobs {
		first := domain.Execution{ID: work + "/attempt/1", WorkID: work, ExecutorBinding: "run", Executor: "fixture", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}
		transact(func(tx storage.Tx) error {
			if err := tx.PutWork(domain.Work{ID: work, Kind: "test.job", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			if err := tx.PutExecution(first, 0); err != nil {
				return err
			}
			first.State = domain.ExecutionCancelled
			if err := tx.PutExecution(first, 1); err != nil {
				return err
			}
			var err error
			first, err = tx.Execution(first.ID)
			return err
		})
		first.Outcome = &domain.Outcome{Kind: domain.OutcomeCompleted}
		repeatRun(t, db, driver == "pgx", first, runs-1, "job ran")
	}
	const limit = 5
	cancelled := []domain.ExecutionState{domain.ExecutionCancelled}
	for _, q := range []storage.ExecutionQuery{
		{Order: storage.ExecutionCreated},
		{Order: storage.ExecutionCreatedDesc},
		{Order: storage.ExecutionCreatedDesc, States: cancelled, Within: []domain.ID{"scope", "other"}},
		{Order: storage.ExecutionByID, ScopeID: "scope"},
	} {
		for work, runs := range jobs {
			q.WorkID, q.Limit, q.After = work, limit, nil
			for page := 1; page <= 2; page++ {
				var xs []domain.Execution
				transact(func(tx storage.Tx) (err error) { xs, err = tx.QueryExecutions(q); return err })
				// The Work is read too, when the query names a scope.
				if len(xs) != limit || rows > limit+1 {
					t.Errorf("page %d of %+v holds %d runs of %d and read %d rows, want %d and at most %d", page, q, len(xs), runs, rows, limit, limit+1)
				}
				if len(xs) > 0 {
					last := storage.KeyOf(xs[len(xs)-1])
					q.After = &last
				}
			}
		}
		// Every run is listed, each once.
		q.WorkID, q.Limit, q.After = "many", 500, nil
		seen := map[domain.ID]bool{}
		transact(func(tx storage.Tx) error {
			for {
				xs, err := tx.QueryExecutions(q)
				if err != nil {
					return err
				}
				for _, x := range xs {
					seen[x.ID] = true
				}
				if len(xs) < q.Limit || len(seen) > jobs["many"] {
					return nil
				}
				last := storage.KeyOf(xs[len(xs)-1])
				q.After = &last
			}
		})
		if len(seen) != jobs["many"] || rows > int64(jobs["many"])+30 {
			t.Errorf("the pages of %+v hold %d runs and read %d rows, want %d and one each", q, len(seen), rows, jobs["many"])
		}
	}
	transact(func(tx storage.Tx) error {
		_, err := storage.ScanExecutions(tx, storage.ExecutionQuery{WorkID: "many", Limit: limit})
		return err
	})
	if rows < int64(jobs["many"]) {
		t.Errorf("negative control: a page taken from every run read only %d rows; the bound catches nothing", rows)
	}
}

// TestJobPagesCostTheSameHoweverManyRunsItHasHad: a page of a job's runs, by
// creation either way, of a state or by ID, reads the runs on it, whether the
// job has had ten or 10,000, and its pages list every one (#1721).
func TestJobPagesCostTheSameHoweverManyRunsItHasHad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	jobPagesCostTheSame(t, "sqlite", path, func() (closingStore, error) { return sqlite.Open(context.Background(), path) })
}

// TestPostgresJobPagesCostTheSameHoweverManyRunsItHasHad is
// TestJobPagesCostTheSameHoweverManyRunsItHasHad on PostgreSQL.
func TestPostgresJobPagesCostTheSameHoweverManyRunsItHasHad(t *testing.T) {
	dsn := pgDSN(t)
	at := pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "job-pages")
	jobPagesCostTheSame(t, "pgx", at, func() (closingStore, error) { return postgres.Open(context.Background(), at) })
}

// jobHistoryConfig is githubDaemonConfig with a job run by hand, "backup",
// and a route that holds issues labelled scheduled.
func jobHistoryConfig(apiURL string) []byte {
	var cfg map[string]any
	_ = json.Unmarshal(githubDaemonConfig(apiURL), &cfg)
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	holds := []any{"emit", "github.hold", "github.hold.status"}
	allowed := scope["authorization"].(map[string]any)
	allowed["operations"] = append(allowed["operations"].([]any), holds...)
	scope["bindings"] = append(scope["bindings"].([]any),
		map[string]any{"name": "hold", "executor": gh.HoldExecutor, "requires": map[string]any{"toolbelt": "sdk"}, "operations": holds, "secret_names": []any{}, "config": map[string]any{}},
		map[string]any{"name": "job", "executor": "shell", "requires": map[string]any{}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{"command": "true"}})
	scope["routes"] = append([]any{
		map[string]any{"name": "held", "handler": gh.HoldHandler, "binding": "hold", "active_policy": "queue", "config": map[string]any{}},
		map[string]any{"name": "jobs", "handler": "schedule", "binding": "job", "active_policy": "queue", "config": map[string]any{}},
	}, scope["routes"].([]any)...)
	scope["extensions"] = append(scope["extensions"].([]any), map[string]any{"name": "jobs", "type": "schedule", "secret_names": []any{},
		"config": map[string]any{"namespace": jobNS, "scope": "eng", "jobs": []any{map[string]any{"name": "backup"}}}})
	b, _ := json.Marshal(cfg)
	return b
}

// TestDaemonJobWithALongHistoryWakesItsWait: on the composed daemon, with its
// packages' own processes, a job whose run records are more than one message
// to an extension holds still announces what ended while the daemon was
// stopped, each run once and in order and none that ended waiting, and an
// issue held until the job's next run starts when that run ends (#1700).
func TestDaemonJobWithALongHistoryWakesItsWait(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	if err := os.WriteFile(d.config, jobHistoryConfig(fake.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	work := sc.WorkID(jobNS, "backup")
	run := func(delivery string) {
		t.Helper()
		if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "eng", Type: "schedule.run", DeliveryID: delivery, CorrelationKey: &client.Key{Source: jobNS, ExternalID: sc.JobKey("backup")}}, "submit-"+delivery); err != nil {
			t.Fatal(err)
		}
	}
	// ended is the runs announced, by number, in the order they were.
	ended := func() (out []uint32) {
		for _, typ := range sc.RunTypes {
			page, err := d.c.Events(ctx, url.Values{"type": {typ}, "limit": {"200"}})
			if err != nil {
				return nil
			}
			for _, e := range page.Items {
				var p sc.RunPayload
				if json.Unmarshal(e.Data.Data, &p) == nil {
					out = append(out, p.Attempt)
				}
			}
		}
		return out
	}
	run("first")
	d.until("the job's first run announced", 30*time.Second, func() bool { return slices.Equal(ended(), []uint32{1}) })
	d.kill()

	// 1,250 runs, all announced but the last four, of which one waited: more
	// than a page of them holds, and few and large, as the store's triggers read
	// each as it is written and a page of the Work's list reads every one.
	const runs = 1_250
	path := filepath.Join(d.state, "conduit.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var first domain.Execution
	if err := store.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) (err error) {
		first, _, err = storage.LatestAttempt(tx, domain.ID(work))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	repeatRun(t, db, false, first, runs-1, strings.Repeat("s", 13<<10))
	if _, err := db.Exec(`UPDATE executions SET record=CAST(json_set(CAST(record AS TEXT),'$.State','waiting','$.Outcome.Kind','waiting') AS BLOB) WHERE work_id=? AND attempt=?`, work, runs-1); err != nil {
		t.Fatal(err)
	}
	var size int
	if err := db.QueryRow("SELECT sum(length(record)) FROM executions WHERE work_id=?", work).Scan(&size); err != nil || size <= protocol.MaxMessageBytes {
		t.Fatalf("the job's run records take %d bytes (%v), want more than a message holds, %d", size, err, protocol.MaxMessageBytes)
	}
	db.Close()
	if err := store.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		// A run that ends writes its Work, which is what the package waits
		// for before it looks again.
		w, err := tx.Work(domain.ID(work))
		if err != nil {
			return err
		}
		if err := tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		return sc.MarkEndedInTx(tx, w.ID, runs-4)
	}); err != nil {
		t.Fatal(err)
	}
	store.Close()

	d.start("")
	stopped := []uint32{1, runs - 3, runs - 2, runs}
	d.until("the runs that ended while it was stopped announced", 30*time.Second, func() bool { return len(ended()) >= len(stopped) })
	d.settle()
	if got := ended(); !slices.Equal(got, stopped) {
		t.Fatalf("announced runs %v, want %v", got, stopped)
	}

	// Only the job's next run ends the wait, not those already announced: they
	// ended before the issue was opened, which GitHub dates by its own clock.
	fake.Advance(time.Since(fake.Now()))
	n := fake.OpenIssue("Check the backup", "<!-- waitFor: job:backup -->", githubtest.User{Login: "alice", Type: "User"}, "scheduled")
	issue := func() string {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}})
		if err != nil {
			return ""
		}
		for _, w := range page.Items {
			if strings.HasPrefix(w.Kind, "github.issue") {
				return w.State
			}
		}
		return ""
	}
	eng, err := d.c.Scope(ctx, "eng")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.ReconcileScope(ctx, "eng", eng.Revision, "sync-held"); err != nil {
		t.Fatal(err)
	}
	d.until("the issue held for the job", 30*time.Second, func() bool { return issue() == "waiting" })
	d.settle()
	if got := issue(); got != "waiting" {
		t.Fatalf("the held issue is %s before the job has run", got)
	}
	run("next")
	d.until("the held issue worked once the job ran", 30*time.Second, func() bool {
		return slices.ContainsFunc(fake.Comments(n), func(c githubtest.Comment) bool { return strings.Contains(c.Body, "Fixed by the daemon.") })
	})
	if got, want := ended(), append(stopped, runs+1); !slices.Equal(got, want) {
		t.Fatalf("announced runs %v, want %v", got, want)
	}

	// Its list still answers, a page at a time (TestRunPagesReadOnlyTheirRuns
	// follows one Work's pages to the end).
	page, err := d.c.Runs(ctx, url.Values{"work_id": {work}, "sort": {"-created"}, "limit": {"200"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 200 || page.NextCursor == "" {
		t.Errorf("a page lists %d runs, next %q; want 200 and more to come", len(page.Items), page.NextCursor)
	}
}
