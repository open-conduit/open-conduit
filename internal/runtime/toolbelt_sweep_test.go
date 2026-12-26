package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// toolbeltKinds are the kinds of record SweepToolbelt deletes, in its order,
// and the index rows of each.
var toolbeltKinds = []struct {
	namespace string
	index     []string
}{
	{"core.toolbelt.tokens", []string{"core.toolbelt.token_ids", "core.toolbelt.tokens.execution"}},
	{"core.toolbelt.requests", nil},
	{"core.toolbelt.files", []string{"core.toolbelt.files.content", "core.toolbelt.files.ref"}},
}

// sweepFixture is a store with toolbelt records of two executions, one that
// is still running and one that has finished, two days after they were made.
type sweepFixture struct {
	db    *sqlite.Store
	f     conformance.RuntimeFixture
	files storage.Artifacts
}

const sweepGrace = 24 * time.Hour

// newSweepFixture makes live tokens, replay records and files of the running
// execution, and dead ones of the finished one.
func newSweepFixture(t *testing.T, live, dead int) *sweepFixture {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	x := &sweepFixture{db: db, f: runtimetest.WaitFixture(t, db, waitOptions(false)), files: runtime.MemArtifacts()}
	// The running execution's deadline, which ends its tokens, is far off.
	d := x.f.Driver.(*waitDriver)
	d.Options.Timeout = 1000 * time.Hour
	if d.Scheduler, err = runtime.NewScheduler(db, x.f.Clock.Now, d.Router, d.Options); err != nil {
		t.Fatal(err)
	}
	belt := x.belt(t, db, runtime.ToolbeltOptions{})
	fill := func(name string, n int, lifetime time.Duration) domain.LeaseRef {
		work, ref, _ := waitForWork(t, x.f, name, false)
		for i := range n {
			token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: ref.ExecutionID, Lease: ref, ExpiresAt: x.f.Clock.Now().Add(lifetime), Operations: []string{"fixture.read"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = belt.CallRequest(ctx, token, fmt.Sprintf("call-%d", i), extension.ToolCall{Operation: "fixture.read", Input: domain.Payload{Schema: "fixture.input.v1", Data: []byte(`{}`)}}); err != nil {
				t.Fatal(err)
			}
			if _, err = belt.PutFile(ctx, token, fmt.Sprintf("file-%d", i), "text/plain", strings.NewReader(fmt.Sprintf("%s %d", name, i))); err != nil {
				t.Fatal(err)
			}
		}
		return ref
	}
	fill("running", live, 1000*time.Hour)
	finished := fill("finished", dead, time.Minute)
	if err = d.Scheduler.Complete(ctx, finished, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	x.f.Clock.Advance(2 * sweepGrace)
	x.want(t, "before the sweep", live+dead)
	return x
}

func (x *sweepFixture) belt(t *testing.T, store storage.Store, o runtime.ToolbeltOptions) *runtime.Toolbelt {
	t.Helper()
	return x.beltAt(t, store, x.f.Clock.Now, o)
}

func (x *sweepFixture) beltAt(t *testing.T, store storage.Store, now func() time.Time, o runtime.ToolbeltOptions) *runtime.Toolbelt {
	t.Helper()
	o.Artifacts = x.files
	belt, err := runtime.NewToolbelt(store, now, x.f.Driver.(*waitDriver).Router, o)
	if err != nil {
		t.Fatal(err)
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{{Name: "fixture.read", Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return domain.Payload{Schema: "fixture.read.v1", Data: []byte(`{}`)}, nil
	}}}}); err != nil {
		t.Fatal(err)
	}
	return belt
}

// rows is every record of namespace by key.
func (x *sweepFixture) rows(t *testing.T, namespace string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := x.db.View(context.Background(), func(tx storage.Tx) error {
		rows, err := tx.List(namespace, "")
		for _, row := range rows {
			out[row.Key] = row.Value
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// want checks that n records of each kind are left, each with its index rows.
func (x *sweepFixture) want(t *testing.T, when string, n int) {
	t.Helper()
	for _, kind := range toolbeltKinds {
		for _, namespace := range append([]string{kind.namespace}, kind.index...) {
			if got := len(x.rows(t, namespace)); got != n {
				t.Errorf("%s: %d records in %s, want %d", when, got, namespace, n)
			}
		}
	}
}

func sweepOf(n int) runtime.ToolbeltSweep {
	return runtime.ToolbeltSweep{Tokens: n, Replays: n, Files: n}
}

// TestToolbeltSweepReadsWhatItDeletes: no write transaction of a sweep reads
// more because more records are kept, since every other write waits for it
// (#1719).
func TestToolbeltSweepReadsWhatItDeletes(t *testing.T) {
	const dead = 3
	most := func(live int) (rows, statements int64) {
		x := newSweepFixture(t, live, dead)
		belt := x.belt(t, x.db, runtime.ToolbeltOptions{})
		x.db.TimeTransactions(func(timing storage.TransactionTiming) {
			// The store's own checkpoints report too, from elsewhere.
			if strings.HasPrefix(timing.Name, "runtime.Toolbelt.") {
				rows, statements = max(rows, timing.Rows), max(statements, timing.Statements)
			}
		})
		got, err := belt.SweepToolbelt(context.Background(), sweepGrace, 100)
		x.db.TimeTransactions(nil)
		if err != nil || got != sweepOf(dead) {
			t.Fatalf("swept %+v of %d dead: %v", got, dead, err)
		}
		if rows == 0 {
			t.Fatal("no transaction of the sweep was timed")
		}
		x.want(t, "after the sweep", live)
		return rows, statements
	}
	rows, statements := most(10)
	if r, s := most(40); r > rows || s > statements {
		t.Errorf("a transaction took %d rows and %d statements with 40 live records of each kind, and %d and %d with 10", r, s, rows, statements)
	}
}

// racingStore runs before ahead of its next write transaction, as another
// writer that got there first.
type racingStore struct {
	*sqlite.Store
	before func()
}

func (s *racingStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return s.Store.Transact(ctx, g, fn)
}

// TestToolbeltSweepKeepsWhatCameBackIntoUse: a record that the sweep chose,
// and that is in use again by the time it deletes, stays with its index rows.
// One that is gone by then is no error. The rest go, and so does the record
// once it is dead again (the controls).
func TestToolbeltSweepKeepsWhatCameBackIntoUse(t *testing.T) {
	const dead = 3
	ctx := context.Background()
	for i, kind := range toolbeltKinds {
		namespace := kind.namespace
		t.Run(namespace, func(t *testing.T) {
			x := newSweepFixture(t, 0, dead)
			var back, gone string
			for key := range x.rows(t, namespace) {
				back, gone = key, back
			}
			// touch moves the time the record is judged by.
			touch := func(at time.Time) {
				if err := x.db.Transact(ctx, storage.Guard{Now: x.f.Clock.Now()}, func(tx storage.Tx) error {
					value, err := tx.Get(namespace, back)
					if err != nil {
						return err
					}
					var record map[string]any
					if err = json.Unmarshal(value, &record); err != nil {
						return err
					}
					if authority, ok := record["Authority"].(map[string]any); ok {
						authority["ExpiresAt"] = at
					} else {
						record["At"] = at
					}
					if value, err = json.Marshal(record); err != nil {
						return err
					}
					return tx.Put(namespace, back, value)
				}); err != nil {
					t.Fatal(err)
				}
			}
			long := x.f.Clock.Now().Add(-2 * sweepGrace)
			store := &racingStore{Store: x.db}
			chosen := 0
			belt := x.belt(t, store, runtime.ToolbeltOptions{})
			// The kinds before this one delete first, in one piece each.
			var arm func(left int)
			arm = func(left int) {
				store.before = func() {
					if left > 0 {
						arm(left - 1)
						return
					}
					chosen++
					touch(x.f.Clock.Now().Add(time.Hour))
					if err := x.db.Transact(ctx, storage.Guard{Now: x.f.Clock.Now()}, func(tx storage.Tx) error { return tx.Delete(namespace, gone) }); err != nil {
						t.Fatal(err)
					}
				}
			}
			arm(i)
			got, err := belt.SweepToolbelt(ctx, sweepGrace, 100)
			if err != nil || chosen != 1 {
				t.Fatalf("sweep: %v, with %d races", err, chosen)
			}
			want := sweepOf(dead)
			*[]*int{&want.Tokens, &want.Replays, &want.Files}[i] = dead - 2
			if got != want {
				t.Fatalf("swept %+v, want %+v", got, want)
			}
			left := x.rows(t, namespace)
			if len(left) != 1 || left[back] == nil {
				t.Fatalf("%d records left, want only the one in use again", len(left))
			}
			for _, index := range kind.index {
				// Its own row, and that of the one deleted without it.
				if n := len(x.rows(t, index)); n != 2 {
					t.Errorf("%d rows left in %s, want 2", n, index)
				}
			}
			touch(long)
			if got, err = belt.SweepToolbelt(ctx, sweepGrace, 100); err != nil || *[]*int{&got.Tokens, &got.Replays, &got.Files}[i] != 1 {
				t.Fatalf("dead again: %+v %v", got, err)
			}
			if left = x.rows(t, namespace); len(left) != 0 {
				t.Fatalf("%d records left of the dead", len(left))
			}
		})
	}
}

// TestToolbeltSweepGivesWay: a sweep with much to delete does it in several
// transactions with a pause before each, fewer records to each on a host
// where they take long, and stops at a pause that is refused. What a stopped
// sweep left goes with the next one.
func TestToolbeltSweepGivesWay(t *testing.T) {
	const dead = 60
	ctx := context.Background()
	for _, c := range []struct {
		name string
		// each is how long every look at the clock takes.
		each time.Duration
		most int
	}{{"quiet host", 0, 50}, {"busy host", 100 * time.Millisecond, 3}} {
		t.Run(c.name, func(t *testing.T) {
			x := newSweepFixture(t, 1, dead)
			now := func() time.Time {
				x.f.Clock.Advance(c.each)
				return x.f.Clock.Now()
			}
			tokens := func() int { return len(x.rows(t, toolbeltKinds[0].namespace)) }
			stopped := errors.New("stopped")
			var most, pieces, stopAt int
			before := tokens()
			belt := x.beltAt(t, x.db, now, runtime.ToolbeltOptions{Pause: func(context.Context) error {
				left := tokens()
				if left < before {
					most, pieces = max(most, before-left), pieces+1
				}
				if before = left; stopAt > 0 && pieces == stopAt {
					return stopped
				}
				return nil
			}})
			stopAt = 1
			got, err := belt.SweepToolbelt(ctx, sweepGrace, 100)
			if !errors.Is(err, stopped) || got.Tokens != most || most == 0 || tokens() != dead+1-most {
				t.Fatalf("a sweep stopped after one piece: %+v %v, with %d tokens left", got, err, tokens())
			}
			stopAt = 0
			rest, err := belt.SweepToolbelt(ctx, sweepGrace, 100)
			if err != nil || got.Tokens+rest.Tokens != dead || rest.Replays != dead || rest.Files != dead {
				t.Fatalf("the sweep after it: %+v %v", rest, err)
			}
			x.want(t, "after both", 1)
			if most != c.most || pieces != (dead+c.most-1)/c.most {
				t.Errorf("deleted at most %d tokens at once in %d pieces, want %d", most, pieces, c.most)
			}
		})
	}
}
