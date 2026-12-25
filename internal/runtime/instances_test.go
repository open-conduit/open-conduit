package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// instances is a store of Work to ask for instances with: a parent that is
// running, and two children it asked for.
type instances struct {
	t    *testing.T
	f    conformance.RuntimeFixture
	s    *runtime.Scheduler
	run  extension.ResourceOwner
	held domain.LeaseRef // the run's
	kids [2]domain.ID
	ids  int
}

func newInstances(t *testing.T) *instances {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
	}
	i := &instances{t: t, f: f, s: newTestScheduler(t, f, schedulerDefaultOptions(f, e)), kids: [2]domain.ID{"work/kid-1", "work/kid-2"}}
	work := seedSchedulerWork(t, f, "parent")
	a, err := i.s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	i.held = a.Lease
	i.run = extension.ResourceOwner{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID}
	i.in(func(tx storage.Tx) error {
		for _, kid := range i.kids {
			if err := tx.PutWork(domain.Work{ID: kid, ScopeID: "routing-scope", ParentID: work, Kind: "fixture.child", State: domain.WorkReady}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	return i
}

func (i *instances) in(fn func(storage.Tx) error) {
	i.t.Helper()
	if err := i.f.Store.Transact(context.Background(), storage.Guard{Now: i.f.Clock.Now()}, fn); err != nil {
		i.t.Fatal(err)
	}
}

func (i *instances) ask(by extension.ResourceOwner, belongs, kind, name string, limit int) (got runtime.Instance, found runtime.InstanceAsked, err error) {
	i.t.Helper()
	i.ids++
	id := "oc-" + string(rune('a'+i.ids))
	i.in(func(tx storage.Tx) error {
		got, found, err = runtime.AskInstanceInTx(tx, i.f.Clock.Now(), runtime.InstanceAsk{By: by, Kind: kind, Name: name, RetainFailed: time.Hour,
			Grant: extension.ResourceGrant{Name: "db", Provider: "branches", Config: json.RawMessage(`{"project":"a"}`), BelongsTo: belongs, Limit: limit}}, id)
		return nil
	})
	if err == nil && found == runtime.InstanceNew && got.ID != id {
		i.t.Fatalf("a new instance has ID %s, want %s", got.ID, id)
	}
	return got, found, err
}

func (i *instances) settle(at runtime.Instance, got runtime.InstanceOutcome) (after runtime.Instance) {
	i.t.Helper()
	i.in(func(tx storage.Tx) (err error) {
		after, err = runtime.SettleInstanceInTx(tx, i.f.Clock.Now(), at.Key, at.ID, got)
		return err
	})
	return after
}

// told are the states the parent Work was told of, in order.
func (i *instances) told() (out []string) {
	i.t.Helper()
	i.in(func(tx storage.Tx) error {
		out = nil
		events, err := tx.WorkEvents(i.run.WorkID, 0, 0)
		for _, e := range events {
			var got domain.ResourceSettled
			if e.Event.Type == domain.TypeResourceSettled {
				if err = json.Unmarshal(e.Event.Data.Data, &got); err != nil {
					return err
				}
				out = append(out, string(got.State)+" "+got.Resource+" "+got.Access)
			}
		}
		return err
	})
	return out
}

// Asks for one instance always find the same one, whoever makes them. A run gets
// another only of another kind, or by a name, up to the limit, or when its grant
// doesn't share.
func TestAsksForAnInstanceFindTheSameOne(t *testing.T) {
	i := newInstances(t)
	kid := func(n int) extension.ResourceOwner {
		return extension.ResourceOwner{ScopeID: "routing-scope", WorkID: i.kids[n], ExecutionID: domain.ID("execution/kid-" + string(rune('1'+n)))}
	}
	later := i.run
	later.ExecutionID = "execution/later"
	const work, family, execution = extension.BelongsToWork, extension.BelongsToFamily, extension.BelongsToExecution
	seen := map[string]string{}
	for _, ask := range []struct {
		what                string
		by                  extension.ResourceOwner
		belongs, kind, name string
		limit               int
		is                  string // which instance it is
		found               runtime.InstanceAsked
		refused             string
	}{
		{"the first ask", i.run, work, "branch", "", 1, "default", runtime.InstanceNew, ""},
		{"the same again", i.run, work, "branch", "", 1, "default", runtime.InstanceJoined, ""},
		{"a later attempt", later, work, "branch", "", 1, "default", runtime.InstanceJoined, ""},
		{"a second by name, over the limit", i.run, work, "branch", "spare", 1, "", "", "limit_reached"},
		{"a second by name, within it", i.run, work, "branch", "spare", 2, "spare", runtime.InstanceNew, ""},
		{"a third", i.run, work, "branch", "third", 2, "", "", "limit_reached"},
		{"another kind", i.run, work, "report", "", 1, "report", runtime.InstanceNew, ""},
		{"a child's own", kid(0), work, "branch", "", 1, "kid's", runtime.InstanceNew, ""},
		{"the parent's to share", i.run, family, "branch", "", 1, "family", runtime.InstanceNew, ""},
		{"a child that shares", kid(0), family, "branch", "", 1, "family", runtime.InstanceJoined, ""},
		{"another child", kid(1), family, "branch", "", 1, "family", runtime.InstanceJoined, ""},
		{"a child before its parent", kid(0), family, "report", "", 1, "kid's report", runtime.InstanceNew, ""},
		{"its sibling", kid(1), family, "report", "", 1, "sibling's report", runtime.InstanceNew, ""},
		{"one attempt's", i.run, execution, "branch", "", 1, "attempt's", runtime.InstanceNew, ""},
		{"the next attempt's", later, execution, "branch", "", 1, "next attempt's", runtime.InstanceNew, ""},
	} {
		got, found, err := i.ask(ask.by, ask.belongs, ask.kind, ask.name, ask.limit)
		var refused *extension.OperationError
		if ask.refused != "" {
			if !errors.As(err, &refused) || refused.Code != ask.refused {
				t.Errorf("%s: %+v %v, want it refused %s", ask.what, got, err, ask.refused)
			}
			continue
		}
		if err != nil || found != ask.found {
			t.Fatalf("%s: found it %q, %v, want %q", ask.what, found, err, ask.found)
		}
		if found == runtime.InstanceNew {
			seen[ask.is] = got.ID
		} else if seen[ask.is] != got.ID {
			t.Errorf("%s got %s, want the %s one, %s", ask.what, got.ID, ask.is, seen[ask.is])
		}
	}
}

// Until its outcome is known an instance keeps its ID, and is asked for again
// ever less often. Those that asked hear once that it isn't known, and then how
// it went. Only a refusal ends the ID.
func TestAnInstanceKeepsItsIDUntilItsOutcomeIsKnown(t *testing.T) {
	i := newInstances(t)
	first, _, err := i.ask(i.run, extension.BelongsToWork, "branch", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	await := func(at runtime.Instance) (got runtime.Instance) {
		t.Helper()
		i.in(func(tx storage.Tx) (err error) {
			got, err = runtime.AwaitInstanceInTx(tx, at.Key, at.ID, runtime.InstanceAsker{Work: i.run.WorkID, Execution: i.run.ExecutionID, Access: "connect"})
			return err
		})
		return got
	}
	await(first)
	await(first) // twice is once
	wait := time.Duration(0)
	for try := 1; try <= 9; try++ {
		after := i.settle(first, runtime.InstanceOutcome{Problem: "no answer"})
		next := after.Due.Sub(i.f.Clock.Now())
		if after.State != runtime.InstanceMaking || after.ID != first.ID || after.Tries != try || next < wait || next > 10*time.Minute {
			t.Fatalf("after %d unknown outcomes it is %+v, due in %s", try, after, next)
		}
		wait = next
		if again, found, err := i.ask(i.run, extension.BelongsToWork, "branch", "", 1); err != nil || found != runtime.InstanceJoined || again.ID != first.ID {
			t.Fatalf("an ask while it isn't known: %+v %q %v", again, found, err)
		}
		i.f.Clock.Advance(next)
	}
	if got := strings.Join(i.told(), ", "); got != "unknown db connect" {
		t.Fatalf("while it wasn't known the run was told %q", got)
	}
	made := i.settle(first, runtime.InstanceOutcome{Made: true, Ref: "br-1"})
	if made.State != runtime.InstanceReady || made.Ref != "br-1" || made.Tries != 0 {
		t.Fatalf("made: %+v", made)
	}
	if got := strings.Join(i.told(), ", "); got != "unknown db connect, ready db connect" {
		t.Errorf("the run was told %q", got)
	}
	// An ask that finds it ready is answered at once, and told nothing more.
	if got := await(made); got.State != runtime.InstanceReady || len(got.Asking) > 0 {
		t.Errorf("waiting for one that is ready: %+v", got)
	}

	other, _, err := i.ask(i.run, extension.BelongsToWork, "report", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	await(other)
	i.settle(other, runtime.InstanceOutcome{Refused: true, Problem: "over quota"})
	if got := i.told(); got[len(got)-1] != "failed db connect" {
		t.Errorf("one that was refused told the run %q", got)
	}
	if again, found, err := i.ask(i.run, extension.BelongsToWork, "report", "", 1); err != nil || found != runtime.InstanceNew || again.ID == other.ID {
		t.Errorf("the ask after a refusal: %+v %q %v, want a new ID", again, found, err)
	}
}

// ownerOnly refuses to list the attempts of every Work, or the live ones.
type ownerOnly struct{ storage.Tx }

func (t ownerOnly) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	if work == "" {
		return nil, errors.New("listed the attempts of every Work")
	}
	return t.Tx.ListExecutions(work)
}

func (ownerOnly) LiveExecutions() ([]domain.Execution, error) {
	return nil, errors.New("listed every live attempt")
}

// instanceEnd is how what at belongs to ended: "ended", "failed", or "" when it
// hasn't. It is worked out for every instance on every pass, so it fails if that
// reads any attempts but the owner's.
func instanceEnd(tx storage.Tx, at runtime.Instance) (string, error) {
	over, failed, err := runtime.InstanceEndedInTx(ownerOnly{tx}, at)
	switch {
	case err != nil:
		return "", err
	case failed:
		return "failed", nil
	case over:
		return "ended", nil
	}
	return "", nil
}

// An instance outlives what it belongs to until the host has confirmed that the
// process that could be using it has stopped.
func TestAnInstanceIsKeptWhileAProcessMayUseIt(t *testing.T) {
	i := newInstances(t)
	made := map[string]runtime.Instance{}
	for _, belongs := range []string{extension.BelongsToWork, extension.BelongsToExecution, extension.BelongsToFamily} {
		var err error
		if made[belongs], _, err = i.ask(i.run, belongs, "branch", "", 1); err != nil {
			t.Fatal(err)
		}
	}
	i.in(func(tx storage.Tx) error {
		for _, kid := range i.kids {
			w, err := tx.Work(kid)
			if err != nil {
				return err
			}
			w.State = domain.WorkCompleted
			if err = tx.PutWork(w, w.Revision); err != nil {
				return err
			}
		}
		return nil
	})
	ended := func(when, want string) {
		t.Helper()
		i.in(func(tx storage.Tx) error {
			for belongs, at := range made {
				if got, err := instanceEnd(tx, at); err != nil {
					return err
				} else if got != want {
					t.Errorf("%s: the %s's is %q, want %q", when, belongs, got, want)
				}
			}
			return nil
		})
	}
	ctx := context.Background()
	if err := i.s.Cancel(ctx, i.run.WorkID); err != nil {
		t.Fatal(err)
	}
	ended("cancelled, and its process may still run", "")
	if err := i.s.ConfirmStopped(ctx, i.held.ExecutionID, i.held.Epoch); err != nil {
		t.Fatal(err)
	}
	ended("its process has stopped", "failed")
}

// An instance is let go once what it belongs to has ended, whether or not it is
// known to have been made. A failure keeps it for a while first. Its record goes
// only when its provider has removed it.
func TestAnInstanceIsReleasedWithWhatItBelongsTo(t *testing.T) {
	i := newInstances(t)
	kid := extension.ResourceOwner{ScopeID: "routing-scope", WorkID: i.kids[0], ExecutionID: "execution/kid-1"}
	mine, _, _ := i.ask(i.run, extension.BelongsToWork, "branch", "", 1)
	shared, _, _ := i.ask(i.run, extension.BelongsToFamily, "branch", "", 1)
	attempt, _, _ := i.ask(i.run, extension.BelongsToExecution, "branch", "", 1)
	kids, _, _ := i.ask(kid, extension.BelongsToWork, "branch", "", 1)
	ended := func(when string, want map[string]string) {
		t.Helper()
		i.in(func(tx storage.Tx) error {
			for name, at := range map[string]runtime.Instance{"mine": mine, "shared": shared, "attempt": attempt, "kid's": kids} {
				got, err := instanceEnd(tx, at)
				if err != nil {
					return err
				}
				if got != want[name] {
					t.Errorf("%s: %s is %q, want %q", when, name, got, want[name])
				}
			}
			return nil
		})
	}
	end := func(work domain.ID, state domain.WorkState) {
		t.Helper()
		i.in(func(tx storage.Tx) error {
			w, err := tx.Work(work)
			if err != nil {
				return err
			}
			w.State = state
			return tx.PutWork(w, w.Revision)
		})
	}
	ended("while it runs", nil)
	if err := i.s.Complete(context.Background(), i.held, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done"}}); err != nil {
		t.Fatal(err)
	}
	ended("the parent completed", map[string]string{"mine": "ended", "attempt": "ended"})
	end(i.kids[0], domain.WorkCancelled)
	ended("a child was cancelled", map[string]string{"mine": "ended", "attempt": "ended", "kid's": "failed"})
	end(i.kids[1], domain.WorkCompleted)
	ended("all have ended", map[string]string{"mine": "ended", "attempt": "ended", "kid's": "failed", "shared": "ended"})

	release := func(at runtime.Instance, failed bool) (after runtime.Instance) {
		t.Helper()
		i.in(func(tx storage.Tx) (err error) {
			after, err = runtime.ReleaseInstanceInTx(tx, i.f.Clock.Now(), at.Key, at.ID, failed)
			return err
		})
		return after
	}
	if after := release(mine, true); after.State != runtime.InstanceRemoving {
		t.Errorf("one that may never have been made is kept: %+v", after)
	}
	kids = i.settle(kids, runtime.InstanceOutcome{Made: true, Ref: "br-2"})
	kept := release(kids, true)
	if kept.State != runtime.InstanceRetained || !kept.Due.Equal(i.f.Clock.Now().Add(time.Hour).UTC()) {
		t.Errorf("one whose owner failed: %+v", kept)
	}
	if after := release(kept, false); after.State != runtime.InstanceRemoving {
		t.Errorf("once it has been kept long enough: %+v", after)
	}
	removed := func(problem string) (left int) {
		t.Helper()
		i.in(func(tx storage.Tx) error {
			if _, err := runtime.RemovedInstanceInTx(tx, i.f.Clock.Now(), kids.Key, kids.ID, problem); err != nil {
				return err
			}
			all, err := runtime.InstancesInTx(tx)
			left = len(all)
			return err
		})
		return left
	}
	if left := removed("no answer"); left != 4 {
		t.Errorf("a removal that failed left %d records, want 4", left)
	}
	if left := removed(""); left != 3 {
		t.Errorf("a removal left %d records, want 3", left)
	}
}

// A daemon isn't stopped while an instance is being made or removed. One that is
// only to be tried again wakes it, as a timer does.
func TestInstancesKeepADaemonUp(t *testing.T) {
	i := newInstances(t)
	var timer time.Time // the running attempt's own
	i.in(func(tx storage.Tx) (err error) {
		_, timer, err = runtime.QuiescenceInTx(tx)
		return err
	})
	at, _, err := i.ask(i.run, extension.BelongsToWork, "branch", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	busy := func(when string, want bool, wake time.Time) {
		t.Helper()
		i.in(func(tx storage.Tx) error {
			reasons, next, err := runtime.QuiescenceInTx(tx)
			got := false
			for _, r := range reasons {
				got = got || r.Code == runtime.QuiescentUnsettledInstance
			}
			if got != want || !next.Equal(wake) {
				t.Errorf("%s: keeps it up %v and wakes it at %v, want %v and %v", when, got, next, want, wake)
			}
			return err
		})
	}
	busy("being made", true, timer)
	after := i.settle(at, runtime.InstanceOutcome{Problem: "no answer"})
	busy("not known", false, after.Due)
	i.settle(at, runtime.InstanceOutcome{Made: true})
	busy("ready", false, timer)
	theirs, _, err := i.ask(extension.ResourceOwner{ScopeID: "routing-scope", WorkID: i.kids[0], ExecutionID: "execution/kid-1"}, extension.BelongsToWork, "branch", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	i.settle(theirs, runtime.InstanceOutcome{Made: true})
	busy("both ready", false, timer)
	i.in(func(tx storage.Tx) error {
		w, err := tx.Work(i.kids[0])
		if err != nil {
			return err
		}
		w.State = domain.WorkCompleted
		return tx.PutWork(w, w.Revision)
	})
	busy("its Work ended, and it isn't removed yet", true, timer)
}

// A wait operation may answer instead: the run keeps its authority, and what the
// operation says is secret is scrubbed, however deep, and never kept.
func TestAWaitOperationMayAnswer(t *testing.T) {
	ctx := context.Background()
	f, e := schedulerFixture(t, "open", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	served := &runtime.ServedSecrets{}
	belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{Served: served})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	park := extension.Operation{Name: "fixture.park", SecretOutput: []string{"key"}, Wait: func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
		return extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{"fixture.changed"}}}, Output: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"key":"toy-hunter33"}`)}}, nil
	}}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{park}}); err != nil {
		t.Fatal(err)
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "resource", Operations: []extension.Operation{{Name: extension.AcquireResource, SecretOutput: []string{"secrets"},
		Wait: func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
			calls++
			return extension.WaitPlan{Answered: true, Output: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"state":"ready","secrets":{"url":"toy://hunter22"}}`)}}, nil
		}}}}); err != nil {
		t.Fatal(err)
	}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
	}
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Timeout: time.Hour, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": e}, Toolbelt: belt,
		ToolbeltEndpoints: func(context.Context, domain.ID, string) (string, string, error) { return "", "", nil }})
	work := seedSchedulerWork(t, f, "answered")
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{extension.AcquireResource, extension.Wait, park.Name},
		Resources: []extension.ResourceGrant{{Name: "db", Provider: "branches", Access: []extension.ResourceAccess{{Name: "connect", Kind: "branch", Summary: "Write to a copy."}}, Limit: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 2; want++ {
		out, err := belt.CallRequest(ctx, token, "same", extension.ToolCall{Operation: extension.AcquireResource})
		if err != nil || out.Wait != nil || !strings.Contains(string(out.Output.Data), "hunter22") {
			t.Fatalf("call %d: %+v %v", want, out, err)
		}
		if calls != want {
			t.Errorf("a secret answer was kept: it ran %d time(s), want %d", calls, want)
		}
	}
	if got := served.Values(a.Lease.ExecutionID); len(got) == 0 || got[0] != "toy://hunter22" {
		t.Errorf("it scrubs %q", got)
	}
	guidance, err := belt.Guidance(ctx, token, a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(guidance, "\n"); !strings.Contains(text, `{"resource": "db", "access": "connect"}`) || !strings.Contains(text, "Write to a copy.") || !strings.Contains(text, domain.TypeResourceSettled) {
		t.Errorf("the run is told:\n%s", text)
	}
	// One that parks its caller has what is secret scrubbed too.
	if out, err := belt.Call(ctx, token, extension.ToolCall{Operation: park.Name}); err != nil || out.Wait == nil || !strings.Contains(string(out.Output.Data), "toy-hunter33") {
		t.Fatalf("a wait that parks: %+v %v", out, err)
	}
	if got := served.Values(a.Lease.ExecutionID); !slices.Contains(got, "toy-hunter33") {
		t.Errorf("once parked it scrubs %q", got)
	}
}
