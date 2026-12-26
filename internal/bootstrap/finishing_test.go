package bootstrap

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

// slotFixture is a daemon whose one scope runs two turns, and slots more to
// finish. A turn runs until end; its route marks an Event whose ID begins with
// "last/" as finishing, says one that begins with "point/" is about its ID, and
// has one that begins with "closes/" or "last/closes/" settle the topic that
// follows. A "closes/" Event is no input.
type slotFixture struct {
	*testing.T
	d       *daemon
	f       conformance.RuntimeFixture
	mu      sync.Mutex
	running map[domain.ID]chan domain.OutcomeKind
	most    int
	// passed is the finishing slot each start recorded, by execution.
	passed map[domain.ID]string
}

// Observe keeps what each start's telemetry says of the slot it took.
func (x *slotFixture) Observe(_ context.Context, r observability.Record) error {
	if r.Name == "execution.started" {
		x.mu.Lock()
		defer x.mu.Unlock()
		x.passed[r.Correlation.ExecutionID] = r.Attributes["execution.finishing_slot"]
	}
	return nil
}

func newSlotFixture(t *testing.T, slots int, change func(*runtime.SchedulerOptions)) *slotFixture {
	x := &slotFixture{T: t, running: map[domain.ID]chan domain.OutcomeKind{}, passed: map[domain.ID]string{}}
	store, err := runtime.Instrument(runtimetest.Store(t, "direct"), runtime.TelemetryOptions{Observer: x})
	if err != nil {
		t.Fatal(err)
	}
	var executor *runtimetest.Executor
	x.d, x.f, executor = startFixture(t, store, func(o *runtime.SchedulerOptions) {
		o.GlobalLimit, o.ScopeLimits = 8, map[domain.ID]int{"routing-scope": 2}
		o.Retry = runtime.RetryPolicy{Delays: []time.Duration{time.Hour}}
		if slots > 0 {
			o.FinishingSlots = map[domain.ID]int{"routing-scope": slots}
		}
		if change != nil {
			change(o)
		}
	}, func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := runtimetest.Decision(in)
		id := string(in.Event.Event.ID)
		d.Finishing = strings.HasPrefix(id, "last/")
		if strings.HasPrefix(id, "point/") {
			d.Topic = id
		}
		if topic, ok := strings.CutPrefix(strings.TrimPrefix(id, "last/"), "closes/"); ok {
			d.Settles = []string{topic}
			if !d.Finishing {
				d.Deliver = extension.DeliverNone
			}
		}
		return d, err
	})
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		end := make(chan domain.OutcomeKind, 1)
		x.mu.Lock()
		x.running[r.Work.ID] = end
		x.most = max(x.most, len(x.running))
		x.mu.Unlock()
		return &runtimetest.Handle{WaitFn: func(ctx context.Context) (extension.Result, error) {
			select {
			case kind := <-end:
				return extension.Result{Outcome: domain.Outcome{Kind: kind}}, nil
			case <-ctx.Done():
				return extension.Result{}, ctx.Err()
			}
		}}, nil
	}
	return x
}

// until waits for done, which a turn's own goroutine brings about.
func (x *slotFixture) until(what string, done func() bool) {
	x.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); <-time.After(time.Millisecond) {
		if time.Now().After(deadline) {
			x.Fatalf("still waiting for %s", what)
		}
	}
}

// wantRunning runs a pass of starts and says what then runs.
func (x *slotFixture) wantRunning(when string, want ...domain.ID) {
	x.Helper()
	x.d.startReady(x.d.ctx)
	var held int
	runtimetest.Read(x, x.f, func(tx storage.Tx) error {
		xs, err := tx.LiveExecutions()
		held = len(xs)
		return err
	})
	x.until("every claimed turn to launch", func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return len(x.running) == held
	})
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, id := range want {
		if _, ok := x.running[id]; !ok {
			x.Fatalf("%s: %s isn't running, of %d", when, id, len(x.running))
		}
	}
	if len(x.running) != len(want) {
		x.Fatalf("%s: %d run, want %v", when, len(x.running), want)
	}
}

// end ends the running turn of work.
func (x *slotFixture) end(work domain.ID, kind domain.OutcomeKind) {
	x.Helper()
	x.mu.Lock()
	x.running[work] <- kind
	delete(x.running, work)
	x.mu.Unlock()
	x.until(string(work)+" to end", func() bool {
		var w domain.Work
		runtimetest.Read(x, x.f, func(tx storage.Tx) (e error) { w, e = tx.Work(work); return e })
		return w.State == domain.WorkReady
	})
}

func (x *slotFixture) send(name, id string) {
	x.Helper()
	runtimetest.RequireAccept(x, x.f, id, &domain.CorrelationKey{Source: "fixture/account", ExternalID: name})
	runtimetest.RequireRoute(x, x.f.Driver, domain.ID(id))
}

// handedBack is started Work that ended a turn, one for each name.
func (x *slotFixture) handedBack(names ...string) (ids []domain.ID) {
	x.Helper()
	for _, name := range names {
		id := arrive(x.T, x.f, name)
		x.wantRunning("starting "+name, id)
		x.end(id, domain.OutcomeHandoff)
		ids = append(ids, id)
	}
	return ids
}

// fill takes both of the scope's ordinary slots with long turns.
func (x *slotFixture) fill() (a, b domain.ID) {
	x.Helper()
	a, b = arrive(x.T, x.f, "long-a"), arrive(x.T, x.f, "long-b")
	x.wantRunning("filling the scope", a, b)
	return a, b
}

// says is what the Work and doctor say it waits for.
func (x *slotFixture) says(id domain.ID, want string) {
	x.Helper()
	var w domain.Work
	runtimetest.Read(x, x.f, func(tx storage.Tx) (e error) { w, e = tx.Work(id); return e })
	if notes := x.d.annotate(x.d.ctx, w); len(notes) != 1 || notes[0].Name != "waiting" || notes[0].Value != want {
		x.Fatalf("%s says %+v, want %q", id, notes, want)
	}
	if check := x.d.capacityCheck(x.d.ctx); !slices.Contains(check.Items, string(id)+": "+want) {
		x.Fatalf("doctor says %+v, want %q of %s", check, want, id)
	}
}

const (
	ordinaryFull  = "limit reached: its scope (limits.concurrency) %d/2 running; limits.finishing_slots lets 1 more run, only to finish started Work"
	finishingFull = "limit reached: its scope (limits.concurrency with limits.finishing_slots) 3/3 running"
)

// TestFinishingTurnPassesLongTurns: with a scope full of long turns, started
// Work whose only news is that it is finished starts at once, and nothing else
// does: not new Work, and not started Work with more to do. The control: with
// no finishing slot it waits like the rest.
func TestFinishingTurnPassesLongTurns(t *testing.T) {
	for _, slots := range []int{1, 0} {
		t.Run(fmt.Sprintf("%d slots", slots), func(t *testing.T) {
			x := newSlotFixture(t, slots, nil)
			w := x.handedBack("done", "more", "mixed")
			done, more, mixed := w[0], w[1], w[2]
			a, b := x.fill()
			fresh := arrive(t, x.f, "fresh")
			x.send("more", "changes/more")
			// An approval that came with an inline comment.
			x.send("mixed", "last/mixed")
			x.send("mixed", "comment/mixed")
			x.wantRunning("nothing to finish", a, b)
			if slots == 0 {
				x.send("done", "last/done")
				x.wantRunning("without a finishing slot", a, b)
				x.says(done, "limit reached: its scope (limits.concurrency) 2/2 running")
				return
			}
			for _, id := range []domain.ID{fresh, more, mixed} {
				x.says(id, fmt.Sprintf(ordinaryFull, 2))
			}
			x.send("done", "last/done")
			x.wantRunning("something to finish", a, b, done)
			for _, id := range []domain.ID{fresh, more, mixed} {
				x.says(id, fmt.Sprintf(ordinaryFull, 3))
			}
			// The start is on record as one past the limit.
			var state runtime.AttemptState
			runtimetest.Read(t, x.f, func(tx storage.Tx) error {
				xs, err := tx.ListExecutions(done)
				if err != nil {
					return err
				}
				state, err = runtime.AttemptStateInTx(tx, xs[len(xs)-1].ID)
				return err
			})
			x.mu.Lock()
			for id, slot := range x.passed {
				if past := id == state.ExecutionID; slot != map[bool]string{true: "routing-scope"}[past] {
					t.Errorf("the start of %s says it took the slot of %q", id, slot)
				}
			}
			x.mu.Unlock()
			if state.StartCharge == nil || state.StartCharge.FinishingSlot != "routing-scope" {
				t.Fatalf("the start is recorded as %+v", state.StartCharge)
			}
			// Ending a long turn while the finishing one runs leaves two, the
			// limit, so ordinary Work still waits.
			x.end(a, domain.OutcomeHandoff)
			x.wantRunning("the finishing turn still counts", b, done)
			x.end(done, domain.OutcomeHandoff)
			x.wantRunning("room again, for the longest waiting", b, fresh)
		})
	}
}

// TestSettledInputIsFinishing: input on a topic another Event settled asks for
// no more work, whichever of the two is routed first and whether or not the
// other is input itself. Input on any other topic, or settled for other Work,
// still does. What was settled for Work goes when the Work ends.
func TestSettledInputIsFinishing(t *testing.T) {
	x := newSlotFixture(t, 4, nil)
	names := []string{"before", "after", "history", "history-first", "other-topic", "other-work", "one-of-two"}
	w := x.handedBack(names...)
	a, b := x.fill()
	x.send("before", "point/before")
	x.send("before", "last/closes/point/before")
	x.send("after", "last/closes/point/after")
	x.send("after", "point/after")
	x.send("history", "point/history")
	x.send("history", "closes/point/history")
	x.send("history-first", "closes/point/history-first")
	x.send("history-first", "point/history-first")
	x.send("other-topic", "point/other-topic")
	x.send("other-topic", "last/closes/point/another")
	x.send("other-work", "point/other-work")
	x.send("before", "closes/point/other-work")
	x.send("one-of-two", "point/one")
	x.send("one-of-two", "point/two")
	x.send("one-of-two", "last/closes/point/one")
	x.wantRunning("what is settled", a, b, w[0], w[1], w[2], w[3])

	settled := func() (n int) {
		runtimetest.Read(t, x.f, func(tx storage.Tx) error {
			entries, err := tx.List("core.routing.settled", "")
			n = len(entries)
			return err
		})
		return n
	}
	if got := settled(); got != 7 {
		t.Fatalf("%d topics are settled, want 7", got)
	}
	if err := x.f.Driver.Cancel(w[4]); err != nil {
		t.Fatal(err)
	}
	if got := settled(); got != 6 {
		t.Fatalf("%d topics are settled once one's Work has ended, want 6", got)
	}
}

// TestFinishingTurnsAreBounded: however many turns have only to finish, the
// scope runs no more than its limit and its finishing slots, and settings'
// limit still holds for all of them.
func TestFinishingTurnsAreBounded(t *testing.T) {
	names := []string{"one", "two", "three", "four"}
	x := newSlotFixture(t, 1, nil)
	w := x.handedBack(names...)
	a, b := x.fill()
	for _, name := range names {
		x.send(name, "last/"+name)
	}
	for i, id := range w {
		x.wantRunning("one finishing turn at a time", a, b, id)
		for _, later := range w[i+1:] {
			x.says(later, finishingFull)
		}
		x.end(id, domain.OutcomeHandoff)
	}
	x.wantRunning("all finished", a, b)
	if x.most != 3 {
		t.Fatalf("%d turns ran at once, want at most 3", x.most)
	}

	x = newSlotFixture(t, 1, func(o *runtime.SchedulerOptions) { o.GlobalLimit = 2 })
	done := x.handedBack("done")[0]
	a, b = x.fill()
	x.send("done", "last/done")
	x.wantRunning("settings.concurrency is full", a, b)
	x.says(done, "limit reached: agent turns (settings.concurrency) 2/2 running")
}
