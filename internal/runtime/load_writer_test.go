//go:build loadtest

package runtime_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestLoadWriter measures how long the database's writer is held, and what
// waits for it, on state the size of a long-lived daemon's (#1191): Events of
// 8 KB up to OC_LOAD_MB (1,700), with archiving, retention, compaction, a
// backup, new dependencies on the whole history, live Work with OC_LOAD_ATTEMPTS
// (480) finished attempts between them, scans of a source with
// OC_LOAD_ITEMS (3,000) items and 97,000 records of what it brought before,
// webhook deliveries, toolbelt calls (git's sign-in included), the sweep of 8,400 calls' records and
// finishing runs all at once for OC_LOAD_SECONDS (40). It fails when a write holds the database for a second,
// a call isn't answered in ten, or a finished run takes five to end. It is a
// measurement of its host, so it runs by hand: make load-writer.
func TestLoadWriter(t *testing.T) {
	size, window := loadInt(t, "OC_LOAD_MB", 1700), time.Duration(loadInt(t, "OC_LOAD_SECONDS", 40))*time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	f := runtimetest.WaitFixture(t, store, waitOptions(false))
	d := f.Driver.(*waitDriver)
	d.Options.GlobalLimit, d.Options.LeaseDuration = 1000, 24*time.Hour
	if d.Scheduler, err = runtime.NewScheduler(store, f.Clock.Now, d.Router, d.Options); err != nil {
		t.Fatal(err)
	}
	seedLog(t, store, filepath.Join(dir, "conduit.db"), f.Clock.Now(), size)
	const dependencies = 60
	var requests []runtime.SubscriptionRequest
	for i := range dependencies {
		name := fmt.Sprintf("dependent-%d", i)
		_, ref, target := waitForWork(t, f, name, false)
		seedSchedulerWork(t, f, "source-"+name)
		wait := domain.Wait{ID: domain.ID("wait-" + name), AfterSequence: latestSequence(t, store), Match: domain.EventMatch{Keys: []domain.CorrelationKey{target}, Types: []string{"fixture.alias"}}}
		if err = d.Wait(ref, wait, false); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, runtime.SubscriptionRequest{ID: name, WaitID: wait.ID, SourceScopeID: "routing-scope", SourceKey: domain.CorrelationKey{Source: "fixture/account", ExternalID: "source-" + name}, Types: []string{"fixture.ready"}, TargetKey: target, AliasType: "fixture.alias"})
	}
	seedAttempts(t, filepath.Join(dir, "conduit.db"), loadInt(t, "OC_LOAD_ATTEMPTS", 480))
	belt, err := runtime.NewToolbelt(store, f.Clock.Now, d.Router, runtime.ToolbeltOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const read, sign = "fixture.read", "fixture.sign"
	answer := func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return domain.Payload{Schema: "fixture.read.v1", Data: []byte(`{}`)}, nil
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{{Name: read, Handler: answer}, {Name: sign, Handler: answer, Serves: extension.CapabilityGitCredential}}}); err != nil {
		t.Fatal(err)
	}
	work, ref, _ := waitForWork(t, f, "caller", false)
	token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: ref.ExecutionID, Lease: ref, ExpiresAt: f.Clock.Now().Add(1000 * time.Hour), Operations: []string{read, sign}})
	if err != nil {
		t.Fatal(err)
	}
	seedCalls(t, filepath.Join(dir, "conduit.db"), ref.ExecutionID, f.Clock.Now(), 7000)
	const finishing = 40
	var runs []domain.LeaseRef
	for i := range finishing {
		_, r, _ := waitForWork(t, f, fmt.Sprintf("finishing-%d", i), false)
		runs = append(runs, r)
	}
	archive, err := sqlite.ArchiveBackend.Open(ctx, filepath.Join(dir, "archive"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	options := d.Options
	options.EventArchive = archive
	s, err := runtime.NewScheduler(store, f.Clock.Now, d.Router, options)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	took := map[string][]time.Duration{}
	record := func(name string, d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		took[name] = append(took[name], d)
	}
	var longest storage.TransactionTiming
	store.TimeTransactions(func(x storage.TransactionTiming) {
		record("wait for the writer", x.Wait)
		if !x.Began {
			return
		}
		record("hold of the writer", x.Hold)
		mu.Lock()
		defer mu.Unlock()
		if x.Hold > longest.Hold {
			longest = x
		}
	})
	end := time.Now().Add(window)
	var wg sync.WaitGroup
	// loop runs fn again and again, every so often, and times each.
	loop := func(name string, every time.Duration, fn func(i int) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(end); i++ {
				began := time.Now()
				if err := fn(i); err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
				record(name, time.Since(began))
				<-time.After(every)
			}
		}()
	}
	now := f.Clock.Now()
	loop("archive page", 0, func(int) error {
		_, err := s.ArchiveEvents(ctx, runtime.ArchivePolicy{FinishedBefore: now.Add(-time.Hour), UnmatchedBefore: now.Add(-time.Hour)}, 100)
		return err
	})
	loop("retention sweep", time.Second, func(int) error { _, err := s.SweepRetention(ctx, 100); return err })
	loop("compaction", time.Second, func(int) error { _, err := store.Reclaim(ctx, 4<<20); return err })
	loop("toolbelt sweep", time.Second, func(int) error { _, err := belt.SweepToolbelt(ctx, 24*time.Hour, 100); return err })
	wg.Add(1)
	go func() {
		defer wg.Done()
		began := time.Now()
		if err := store.Snapshot(ctx, filepath.Join(dir, "backup.db"), func(storage.Tx) error { return nil }); err != nil {
			t.Errorf("backup: %v", err)
		}
		record("backup", time.Since(began))
	}()
	loop("new dependency", window/(dependencies+1), func(i int) error {
		if i >= len(requests) {
			return nil
		}
		return s.Subscribe(ctx, requests[i])
	})
	loop("toolbelt call", 20*time.Millisecond, func(int) error {
		_, err := belt.Call(ctx, token, extension.ToolCall{Operation: read, Input: domain.Payload{Schema: "fixture.input.v1", Data: []byte(`{}`)}})
		return err
	})
	loop("git sign-in", 100*time.Millisecond, func(int) error {
		ops, err := belt.Serving(ctx, token, ref.ExecutionID, extension.CapabilityGitCredential)
		if err != nil || len(ops) != 1 {
			return fmt.Errorf("%v: %w", ops, err)
		}
		_, err = belt.Call(ctx, token, extension.ToolCall{Operation: sign, Capability: extension.CapabilityGitCredential, Input: domain.Payload{Schema: "fixture.input.v1", Data: []byte(`{}`)}})
		return err
	})
	hook := domain.CorrelationKey{Source: "fixture/account", ExternalID: "caller"}
	loop("webhook delivery", 20*time.Millisecond, func(i int) error {
		return d.Accept(routingEvent(f, fmt.Sprintf("hook-%d", i), &hook))
	})
	items := loadInt(t, "OC_LOAD_ITEMS", 3000)
	source := extension.Source{Namespace: publishSource.Namespace, ScopeID: "routing-scope"}
	seedLedger(t, filepath.Join(dir, "conduit.db"), source, 97000)
	ingress, err := runtime.NewIngress(store, f.Clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	listed := newFixtureIngress()
	registerIngress(t, ingress, "scanned", source, listed)
	// One page a call. The first scan finds every item new, and each one
	// after it finds a tenth of them changed.
	generation, complete := 0, true
	loop("scan page", 0, func(int) error {
		if complete {
			list := itemsAt("v0", items)
			for i := range list {
				if n := generation - (generation+i)%10; n > 0 {
					list[i] = strings.TrimSuffix(list[i], "0") + strconv.Itoa(n)
				}
			}
			pagesOf(listed, fmt.Sprintf("scan-%d", generation), 100, list)
			generation++
		}
		result, err := ingress.Reconcile(ctx, "scanned")
		complete = result.Complete
		return err
	})
	loop("finished run", window/(finishing+1), func(i int) error {
		if i >= len(runs) {
			return nil
		}
		return s.Complete(ctx, runs[i], extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}})
	})
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	most := func(name string) time.Duration { return slices.Max(append(took[name], 0)) }
	names := make([]string, 0, len(took))
	for name := range took {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		all := slices.Clone(took[name])
		slices.Sort(all)
		t.Logf("%-20s %6d  median %-12s p95 %-12s longest %s", name, len(all), all[len(all)/2], all[len(all)*95/100], all[len(all)-1])
	}
	t.Logf("longest hold: %+v", reflect.ValueOf(longest))
	if most("hold of the writer") >= time.Second {
		t.Errorf("a write held the database for %s", most("hold of the writer"))
	}
	for name, bound := range map[string]time.Duration{"toolbelt call": 10 * time.Second, "git sign-in": 10 * time.Second, "webhook delivery": 10 * time.Second, "finished run": 5 * time.Second} {
		if len(took[name]) == 0 || most(name) >= bound {
			t.Errorf("%s: %d finished, the longest in %s, want under %s", name, len(took[name]), most(name), bound)
		}
	}
}

func loadInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		t.Fatalf("%s: %q", name, v)
	}
	return n
}

// seedLog fills the log with mb megabytes of routed Events of 8 KB, a month
// old, each 20 on a key of their own: one through the runtime, and the rest
// copied from its record, since a million small writes would take most of an
// hour.
func seedLog(t *testing.T, store storage.Store, path string, now time.Time, mb int) {
	t.Helper()
	const body = 8 << 10
	at := now.Add(-30 * 24 * time.Hour)
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "old-0"}
	event := domain.Event{ID: "old-0", Type: "fixture.old", Source: "fixture", DeliveryID: "old-0", OccurredAt: at, ReceivedAt: at, CorrelationKey: &key,
		Data: domain.Payload{Schema: "fixture.old.v1", Data: []byte(`{"body":"` + strings.Repeat("x", body) + `"}`)}}
	if err := store.Transact(context.Background(), storage.Guard{Now: at}, func(tx storage.Tx) error {
		if _, _, e := runtime.AcceptInTx(tx, "routing-scope", event); e != nil {
			return e
		}
		return tx.MarkRouted(event.ID, "", "unmatched")
	}); err != nil {
		t.Fatal(err)
	}
	total, began := mb<<20/body, time.Now()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(OFF)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const batch = 20000
	for start := 1; start < total; start += batch {
		if _, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT ? UNION ALL SELECT i+1 FROM n WHERE i+1<?),
			one(record, first) AS (SELECT CAST(record AS TEXT), sequence FROM events WHERE id='old-0')
			INSERT INTO events(sequence,id,source,delivery_id,record) SELECT first+i, 'old-'||i, 'fixture', 'old-'||i,
			CAST(json_set(record,'$.Event.ID','old-'||i,'$.Event.DeliveryID','old-'||i,'$.Event.CorrelationKey.ExternalID','old-'||(i/20),'$.Sequence',first+i) AS BLOB) FROM n, one`, start, min(start+batch, total)); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("seeded %d Events in %s", total, time.Since(began))
}

// seedLedger gives a source n records of the identities it claimed, as one
// scanned for weeks has.
func seedLedger(t *testing.T, path string, source extension.Source, n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(OFF)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO kv(namespace,key,value)
		SELECT ?, iif(i%2, 'identity/', 'delivery/')||printf('%064d',i), CAST(printf('%0300d',i) AS BLOB) FROM n`, n, "core.ingress."+runtime.Identity(source.Namespace)); err != nil {
		t.Fatal(err)
	}
}

// seedCalls records n calls execution made a week ago, each with an answer of
// 2 KB, and a fifth as many of an execution that is gone.
func seedCalls(t *testing.T, path string, execution domain.ID, now time.Time, n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(OFF)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i+1<?) INSERT INTO kv(namespace,key,value)
		SELECT 'core.toolbelt.requests', lower(hex(randomblob(32))), CAST(json_object('Hash','seeded','Execution',iif(i<?,?,'gone'),'At',?,
		'Result',json_object('Output',json_object('Schema','fixture.read.v1','Data',json_object('text',?)))) AS BLOB) FROM n`,
		n+n/5, n, string(execution), now.Add(-7*24*time.Hour).Format(time.RFC3339), strings.Repeat("x", 2<<10)); err != nil {
		t.Fatal(err)
	}
}

// seedAttempts gives the live Work n finished attempts between them, each
// with 7 KB of state, as Work woken again and again for weeks has.
func seedAttempts(t *testing.T, path string, n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(OFF)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT id FROM executions ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var attempts []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, id)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range n {
		from, id := attempts[i%len(attempts)], fmt.Sprintf("ended-%d", i)
		if _, err = tx.Exec(`INSERT INTO executions(id,work_id,attempt,active,record) SELECT ?, work_id, ?, 0,
			CAST(json_set(CAST(record AS TEXT),'$.ID',?,'$.Attempt',?,'$.State','handoff') AS BLOB) FROM executions WHERE id=?`, id, 1000+i, id, 1000+i, from); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`INSERT INTO kv(namespace,key,value) SELECT namespace, ?, CAST(json_set(CAST(value AS TEXT),'$.ExecutionID',?,'$.Padding',?) AS BLOB)
			FROM kv WHERE namespace='core.scheduler.attempts' AND key=?`, runtime.Identity(id), id, strings.Repeat("x", 7<<10), runtime.Identity(from)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func latestSequence(t *testing.T, store storage.Store) (n uint64) {
	t.Helper()
	if err := storage.View(context.Background(), store, time.Now(), func(tx storage.Tx) (err error) {
		n, err = tx.LatestSequence()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return n
}
