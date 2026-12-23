package bootstrap

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// TestDeadlineAppliesWithoutTheLoop: a turn's deadline is applied by its own
// holder as it falls due. The loop that fires its Timer never runs here, as
// when a long pass holds it up: a run was once left working for minutes past
// its deadline with every toolbelt call refused (#1191).
func TestDeadlineAppliesWithoutTheLoop(t *testing.T) {
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	base := f.Driver.(*runtimetest.SchedulerDriver).RoutingDriver
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "late"}
	runtimetest.RequireAccept(t, f, "trigger/late", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/late")
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{}, nil
	}
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: 24 * time.Hour, Timeout: time.Hour, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := &daemon{coord: f.Store, now: f.Clock.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	c := &components{scheduler: s, router: base.Router}
	a, err := s.Start(ctx, "work/late")
	if err != nil {
		t.Fatal(err)
	}
	state := func() (x domain.Execution) {
		runtimetest.Read(t, f, func(tx storage.Tx) (err error) {
			x, err = tx.Execution(a.Lease.ExecutionID)
			return err
		})
		return x
	}
	// Control: before the deadline it only waits, until the hold ends.
	early, stop := context.WithCancel(ctx)
	stop()
	d.keepDeadline(early, c, a.Lease)
	if x := state(); x.State != domain.ExecutionRunning {
		t.Fatalf("the turn is %s before its deadline", x.State)
	}
	f.Clock.Advance(time.Hour)
	d.keepDeadline(ctx, c, a.Lease)
	if x := state(); !x.State.Terminal() {
		t.Fatalf("the turn is still %s past its deadline", x.State)
	}
}
