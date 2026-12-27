package integration_test

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// runReads counts the runs and Work the management API reads from storage.
// With scan set it is the negative control: it answers QueryExecutions from
// every run and its Work, and ArtifactHolders from every run, as the API did
// before storage indexed them (#1561) or it asked for the holders (#1702).
type runReads struct {
	storage.Store
	runs, works *int
	scan        *bool
}
type runReadsTx struct {
	storage.Tx
	s runReads
}

func (s runReads) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(runReadsTx{tx, s}) })
}
func (t runReadsTx) counted(xs []domain.Execution, err error) ([]domain.Execution, error) {
	*t.s.runs += len(xs)
	return xs, err
}
func (t runReadsTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	return t.counted(t.Tx.ListExecutions(work))
}
func (t runReadsTx) LiveExecutions() ([]domain.Execution, error) {
	return t.counted(t.Tx.LiveExecutions())
}
func (t runReadsTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	if *t.s.scan {
		return storage.ScanExecutions(t, q)
	}
	return t.counted(t.Tx.QueryExecutions(q))
}
func (t runReadsTx) ArtifactHolders(id string) ([]domain.ID, error) {
	if *t.s.scan {
		xs, err := t.ListExecutions("")
		if err != nil {
			return nil, err
		}
		return storage.HoldersIn(xs, id)
	}
	return t.Tx.ArtifactHolders(id)
}
func (t runReadsTx) Execution(id domain.ID) (domain.Execution, error) {
	*t.s.runs++
	return t.Tx.Execution(id)
}
func (t runReadsTx) Work(id domain.ID) (domain.Work, error) {
	*t.s.works++
	return t.Tx.Work(id)
}
func (t runReadsTx) ListWorks() ([]domain.Work, error) {
	out, err := t.Tx.ListWorks()
	*t.s.works += len(out)
	return out, err
}

// seededRun is what a run in the history is told apart by.
type seededRun struct {
	id, work, scope, kind, state string
	at                           time.Time
}

// seedRuns gives s a history of 600 runs, ten made at each instant, all
// cancelled but the last of a few Work, which is still pending. The scopes
// are grantsConfig's: team-b has the oldest twenty runs, team-a-web ten and
// team-a the rest.
func seedRuns(t *testing.T, s storage.Store, now time.Time) []seededRun {
	t.Helper()
	const works, attempts = 60, 10
	at := now.Add(-1000 * time.Hour)
	transact := func(fn func(storage.Tx) error) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := s.Transact(context.Background(), storage.Guard{Now: at}, fn); err != nil {
			t.Fatal(err)
		}
	}
	transact(func(tx storage.Tx) error {
		_, _, err := tx.AcceptEvent(domain.Event{ID: "trigger", Type: "test.event", Source: "test", DeliveryID: "trigger", OccurredAt: at, ReceivedAt: at})
		return err
	})
	var runs []seededRun
	for first := 0; first < works; first += 10 {
		for n := uint32(1); n <= attempts; n++ {
			transact(func(tx storage.Tx) error {
				for i := first; i < first+10; i++ {
					w := domain.Work{ID: domain.ID(fmt.Sprintf("work/%02d", i)), Kind: "test.task", ScopeID: "team-a", State: domain.WorkReady}
					switch {
					case i < 2:
						w.ScopeID, w.Kind = "team-b", "test.review"
					case i == 30:
						w.ScopeID = "team-a-web"
					}
					if n == 1 {
						if err := tx.PutWork(w, 0); err != nil {
							return err
						}
					}
					x := domain.Execution{ID: domain.ID(fmt.Sprintf("run/%02d/%02d", i, n)), WorkID: w.ID, ExecutorBinding: "run", Executor: "fixture", Attempt: n, State: domain.ExecutionPending, TriggerID: "trigger"}
					if err := tx.PutExecution(x, 0); err != nil {
						return err
					}
					if n < attempts || i%20 != 1 {
						x.State = domain.ExecutionCancelled
						if err := tx.PutExecution(x, 1); err != nil {
							return err
						}
					}
					runs = append(runs, seededRun{string(x.ID), string(w.ID), string(w.ScopeID), w.Kind, string(x.State), at})
				}
				return nil
			})
		}
	}
	return runs
}

// TestRunPagesReadOnlyTheirRuns: a page of runs or executions, filtered by
// state, by scope, by both or by neither, in either order and to a reader of
// every scope or of some, reads the runs it lists and the one that shows
// there are more, not the 600 behind them. Its pages hold what the filters
// say, in the order they always had: by creation, with the runs of one
// instant by ID whichever way the list goes. The same pages from a store
// that reads every run fail the bound.
func TestRunPagesReadOnlyTheirRuns(t *testing.T) {
	runPagesReadOnlyTheirRuns(t, nil)
}

// TestPostgresRunPagesReadOnlyTheirRuns is TestRunPagesReadOnlyTheirRuns
// with the runs on PostgreSQL.
func TestPostgresRunPagesReadOnlyTheirRuns(t *testing.T) {
	dsn := pgDSN(t)
	s, err := postgres.Open(context.Background(), pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "run-reads"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	runPagesReadOnlyTheirRuns(t, s)
}

func runPagesReadOnlyTheirRuns(t *testing.T, on storage.Store) {
	readRuns, readWorks, scan := 0, 0, false
	h := newHarness(t, grantsConfig, nil, func(s storage.Store) storage.Store { return runReads{s, &readRuns, &readWorks, &scan} }, true, on)
	history := seedRuns(t, h.store, h.clock.Now())
	ctx := context.Background()
	path := filepath.Join(h.state, "bob.token")
	h.mustCLI(nil, "auth", "add", "bob", "--grants", "team-b=view,team-a-web=view", "--out", path)
	token, err := client.ReadTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := client.New(h.endpoint, token.Token)
	if err != nil {
		t.Fatal(err)
	}
	readers := []struct {
		name string
		c    *client.Client
		sees []string
	}{
		{"operator", h.operatorClient(), []string{"team-a", "team-a-web", "team-b"}},
		{"reader of two scopes", bob, []string{"team-a-web", "team-b"}},
	}
	page := func(c *client.Client, list string, q url.Values) (ids []string, next string) {
		t.Helper()
		if list == "executions" {
			p, err := c.Executions(ctx, q)
			if err != nil {
				t.Fatalf("%s %v: %v", list, q, err)
			}
			for _, x := range p.Items {
				ids = append(ids, x.ID)
			}
			return ids, p.NextCursor
		}
		p, err := c.Runs(ctx, q)
		if err != nil {
			t.Fatalf("%s %v: %v", list, q, err)
		}
		for _, r := range p.Items {
			ids = append(ids, r.ID)
		}
		return ids, p.NextCursor
	}
	overBound := 0
	for _, scan = range []bool{false, true} {
		for _, reader := range readers {
			for _, f := range []struct {
				list, filter string
				// unindexed is a filter storage has no index for, whose
				// pages read the runs it drops.
				unindexed bool
			}{
				{list: "runs"},
				{list: "runs", filter: "sort=-created"},
				{list: "runs", filter: "state=pending"},
				{list: "runs", filter: "state=pending&sort=-created"},
				{list: "runs", filter: "state=cancelled&sort=-created"},
				{list: "runs", filter: "state=handoff"},
				{list: "runs", filter: "state="},
				{list: "runs", filter: "scope_id=team-b&sort=-created"},
				{list: "runs", filter: "scope_id=team-a-web"},
				{list: "runs", filter: "scope_id="},
				{list: "runs", filter: "scope_id=team-b&state=pending&sort=-created"},
				{list: "runs", filter: "work_kind=test.review&sort=-created", unindexed: true},
				{list: "runs", filter: "executor_binding=run&scope_id=team-b"},
				{list: "executions"},
				{list: "executions", filter: "state=pending"},
				{list: "executions", filter: "scope_id=team-b&state=cancelled"},
				// One Work's list reads that Work's runs, every one of which
				// it goes on to list.
				{list: "executions", filter: "work_id=work/07", unindexed: true},
				{list: "runs", filter: "work_id=work/07&sort=-created", unindexed: true},
			} {
				q, err := url.ParseQuery(f.filter)
				if err != nil {
					t.Fatal(err)
				}
				name := fmt.Sprintf("%s's %s?%s", reader.name, f.list, f.filter)

				// What each of the first two pages reads.
				const limit = 5
				q.Set("limit", fmt.Sprint(limit))
				for n := 1; n <= 2; n++ {
					readRuns, readWorks = 0, 0
					_, next := page(reader.c, f.list, q)
					if scan && q.Has("work_id") {
						break // Its own runs are all there is to read either way.
					}
					if over := readRuns > limit+1 || readWorks > limit+1; over && !scan && !f.unindexed {
						t.Errorf("%s: page %d read %d runs and %d Work, want at most %d of each", name, n, readRuns, readWorks, limit+1)
					} else if !over && scan {
						t.Errorf("negative control %s: page %d read every run and still only %d; the bound catches nothing", name, n, readRuns)
					}
					if next == "" {
						break
					}
					q.Set("cursor", next)
				}
				if scan {
					overBound++
					continue
				}

				// What all its pages hold. 47 cuts pages inside an instant.
				q.Set("limit", "47")
				q.Del("cursor")
				var got []string
				for {
					ids, next := page(reader.c, f.list, q)
					if got = append(got, ids...); next == "" {
						break
					}
					q.Set("cursor", next)
				}
				is := func(name, value string) bool { return !q.Has(name) || q.Get(name) == value }
				var want []seededRun
				for _, r := range history {
					if slices.Contains(reader.sees, r.scope) && is("scope_id", r.scope) && is("state", r.state) && is("work_kind", r.kind) && is("work_id", r.work) {
						want = append(want, r)
					}
				}
				slices.SortFunc(want, func(a, b seededRun) int {
					x, y := a.at.UnixNano(), b.at.UnixNano()
					if q.Get("sort") == "-created" {
						x, y = math.MaxInt64-x, math.MaxInt64-y
					}
					return cmp.Or(cmp.Compare(x, y), strings.Compare(a.id, b.id))
				})
				var ids []string
				for _, r := range want {
					ids = append(ids, r.id)
				}
				if !slices.Equal(got, ids) {
					t.Errorf("%s: pages hold %d runs, want %d:\n%v\n%v", name, len(got), len(ids), got, ids)
				}
			}
		}
	}
	if overBound == 0 {
		t.Fatal("the negative control ran nothing")
	}
}
