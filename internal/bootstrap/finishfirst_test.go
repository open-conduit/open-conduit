package bootstrap

import (
	"context"
	"errors"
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
	"github.com/open-conduit/open-conduit/storage"
)

// finishFixture is a one-slot daemon whose scope finishes first when on,
// with the Work it started, in order. A turn hands its Work back, or fails
// when fails says so.
type finishFixture struct {
	*testing.T
	d     *daemon
	f     conformance.RuntimeFixture
	mu    sync.Mutex
	turns []domain.ID
	fails map[domain.ID]bool
}

func newFinishFixture(t *testing.T, on bool) *finishFixture {
	x := &finishFixture{T: t, fails: map[domain.ID]bool{}}
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		o.FinishFirst = map[domain.ID]bool{"routing-scope": on}
		o.Retry = runtime.RetryPolicy{Delays: []time.Duration{time.Hour}}
	})
	x.d, x.f = d, f
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		x.mu.Lock()
		defer x.mu.Unlock()
		x.turns = append(x.turns, r.Work.ID)
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		kind := domain.OutcomeHandoff
		if x.fails[r.Work.ID] {
			kind = domain.OutcomeFailed
		}
		return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: kind}}}, nil
	}
	return x
}

// pass runs one pass of starts to the end of its turns, and says what started.
func (x *finishFixture) pass() []domain.ID {
	x.Helper()
	x.mu.Lock()
	x.turns = nil
	x.mu.Unlock()
	x.d.startReady(x.d.ctx)
	x.d.wg.Wait()
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.turns)
}

func (x *finishFixture) wantPass(want ...domain.ID) {
	x.Helper()
	if got := x.pass(); !slices.Equal(got, want) {
		x.Fatalf("the pass started %v, want %v", got, want)
	}
}

// reply gives Work name another input.
func (x *finishFixture) reply(name, id string) {
	x.Helper()
	runtimetest.RequireAccept(x, x.f, id, &domain.CorrelationKey{Source: "fixture/account", ExternalID: name})
	runtimetest.RequireRoute(x, x.f.Driver, domain.ID(id))
}

func (x *finishFixture) work(id domain.ID) (w domain.Work) {
	x.Helper()
	runtimetest.Read(x, x.f, func(tx storage.Tx) (e error) { w, e = tx.Work(id); return e })
	return w
}

func (x *finishFixture) control() *runtime.Control {
	x.Helper()
	c := x.d.current.Load()
	control, err := runtime.NewControl(x.f.Store, x.f.Clock.Now, c.router, c.scheduler, runtime.CausalLimits{})
	if err != nil {
		x.Fatal(err)
	}
	return control
}

// TestFinishFirstStartsStartedWorkFirst: with one slot, new Work that has
// waited longest waits until no started Work has unread input, and says so.
// The control: with the setting off it starts first, as the oldest.
func TestFinishFirstStartsStartedWorkFirst(t *testing.T) {
	for _, on := range []bool{true, false} {
		x := newFinishFixture(t, on)
		a := arrive(t, x.f, "a")
		x.wantPass(a)
		b := arrive(t, x.f, "b")
		x.wantPass(b)
		fresh := arrive(t, x.f, "fresh")
		x.reply("a", "reply/a")
		x.reply("b", "reply/b")
		if !on {
			x.wantPass(fresh)
			x.wantPass(a)
			x.wantPass(b)
			continue
		}
		x.wantPass(a)
		const said = "waiting for started Work to catch up: 1 with unread input (finish_first)"
		notes := x.d.annotate(x.d.ctx, x.work(fresh))
		if len(notes) != 1 || notes[0].Name != "waiting" || notes[0].Value != said {
			t.Fatalf("the Work says %+v", notes)
		}
		check := x.d.capacityCheck(x.d.ctx)
		if !slices.Contains(check.Items, string(fresh)+": "+said) || !strings.Contains(check.Detail, "1 new Work waiting for started Work to catch up") {
			t.Fatalf("doctor says %+v", check)
		}
		if active := x.d.activeDiagnostics(); len(active) != 0 {
			t.Fatalf("waiting is reported as a fault: %+v", active)
		}
		x.wantPass(b)
		// Both are started and have nothing unread, so nothing is in the way.
		x.wantPass(fresh)
		if notes = x.d.annotate(x.d.ctx, x.work(fresh)); len(notes) != 0 {
			t.Fatalf("Work that started still says %+v", notes)
		}
	}
}

// TestFinishFirstPassesStuckWork: started Work with unread input that is
// held, or waiting to retry, doesn't stop new Work.
func TestFinishFirstPassesStuckWork(t *testing.T) {
	ctx := context.Background()
	x := newFinishFixture(t, true)
	held := arrive(t, x.f, "held")
	x.wantPass(held)
	if _, err := x.control().HoldWork(ctx, held, x.work(held).Revision, "paused", "hold-1"); err != nil {
		t.Fatal(err)
	}
	retrying := arrive(t, x.f, "retrying")
	x.fails[retrying] = true
	x.wantPass(retrying)
	fresh := arrive(t, x.f, "fresh")
	x.reply("held", "reply/held")
	x.reply("retrying", "reply/retrying")
	x.wantPass(fresh)
	// Control: once released, the same Work does come before new Work.
	later := arrive(t, x.f, "later")
	if _, err := x.control().ReleaseWork(ctx, held, x.work(held).Revision, "", "release-1"); err != nil {
		t.Fatal(err)
	}
	x.reply("fresh", "reply/fresh")
	x.wantPass(held)
	x.wantPass(fresh)
	x.wantPass(later)
}

// TestFinishFirstRelease: an operator's release lets one new Work start past
// started Work, on record in its history, and leaves other new Work waiting.
func TestFinishFirstRelease(t *testing.T) {
	ctx := context.Background()
	x := newFinishFixture(t, true)
	a := arrive(t, x.f, "a")
	x.wantPass(a)
	urgent, other := arrive(t, x.f, "urgent"), arrive(t, x.f, "other")
	x.reply("a", "reply/a")
	control := x.control()
	if _, err := control.ReleaseWork(ctx, a, x.work(a).Revision, "", "release-a"); !errors.Is(err, runtime.ErrHeld) {
		t.Fatalf("control: released started Work, which waits for nothing: %v", err)
	}
	event, err := control.ReleaseWork(ctx, urgent, x.work(urgent).Revision, "urgent", "release-urgent")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := control.ReleaseWork(ctx, urgent, 0, "urgent", "release-urgent"); err != nil || again != event {
		t.Fatalf("the same request again: %s, %v", again, err)
	}
	runtimetest.Read(t, x.f, func(tx storage.Tx) error {
		e, err := tx.Event(event)
		if err == nil && (e.Event.Type != domain.EventManualRelease || e.Event.WorkID != urgent) {
			t.Errorf("the release is recorded as %+v", e.Event)
		}
		return err
	})
	x.wantPass(urgent)
	x.wantPass(a)
	x.wantPass(other)
}
