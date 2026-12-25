package runtime_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Generic inject acknowledgement (B04, 04-02) through the production
// scheduler on reopened SQLite. Result.ConsumedInputs proves consumption on
// every outcome, including while the dispatch acknowledgement is still in
// flight; ErrNotAccepting settles an undelivered injection without retries;
// unproved input is presented again; old intents never retarget.

type injectAckFixture struct {
	t     *testing.T
	f     conformance.RuntimeFixture
	e     *schedulerExecutor
	s     *runtime.Scheduler
	work  domain.ID
	key   domain.CorrelationKey
	first runtime.Attempt
}

func newInjectAckFixture(t *testing.T, name string) *injectAckFixture {
	t.Helper()
	o := routingOptions(routingHandlerFunc(routingDecision), "inject")
	o.Capabilities = domain.Capabilities{Inject: true}
	f, e := schedulerFixture(t, "reopen", o)
	x := &injectAckFixture{t: t, f: f, e: e, s: f.Driver.(*schedulerDriver).Scheduler, work: seedSchedulerWork(t, f, name), key: domain.CorrelationKey{Source: "fixture/account", ExternalID: name}}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{}, nil
	}
	a, err := x.s.Start(context.Background(), x.work)
	if err != nil {
		t.Fatal(err)
	}
	x.first = a
	return x
}

// inject accepts and routes one input and returns its intent ID.
func (x *injectAckFixture) inject(id string) string {
	x.t.Helper()
	requireAccept(x.t, x.f, id, &x.key)
	requireRoute(x.t, x.f.Driver, domain.ID(id))
	intents, err := x.f.Driver.(*schedulerDriver).Router.Intents(context.Background(), x.work)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, intent := range intents {
		if intent.EventID == domain.ID(id) {
			return intent.ID
		}
	}
	x.t.Fatalf("no inject intent for %s: %+v", id, intents)
	return ""
}

func (x *injectAckFixture) pending() []domain.ID {
	x.t.Helper()
	in, err := x.f.Driver.(*schedulerDriver).Router.PendingInputs(context.Background(), x.work)
	if err != nil {
		x.t.Fatal(err)
	}
	out := []domain.ID{}
	for _, p := range in {
		out = append(out, p.EventID)
	}
	return out
}

func (x *injectAckFixture) status(intent string) string {
	x.t.Helper()
	st, err := x.s.ControlStatus(context.Background(), intent)
	if err != nil {
		x.t.Fatal(err)
	}
	return st.Status
}

func (x *injectAckFixture) workState() domain.WorkState {
	x.t.Helper()
	var w domain.Work
	if err := conformance.RuntimeRead(x.f, func(tx storage.Tx) error {
		var err error
		w, err = tx.Work(x.work)
		return err
	}); err != nil {
		x.t.Fatal(err)
	}
	return w.State
}

// TestInjectProofWhileDispatchInFlight: the process echoes the input and the
// turn ends before DispatchControl commits its acknowledgement (03-06's
// remaining edge). The proof still consumes the input with the turn, the
// late acknowledgement keeps the intent consumed, and the Work completes
// without an extra attempt.
func TestInjectProofWhileDispatchInFlight(t *testing.T) {
	x := newInjectAckFixture(t, "inflight")
	intent := x.inject("echoed")
	x.e.OnInject = func(ctx context.Context, _ domain.ID, ev domain.Event) error {
		// The finished result is recorded while Inject is still outside
		// storage, before the dispatch acknowledgement.
		return x.s.Complete(ctx, x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, ConsumedInputs: []domain.ID{ev.ID}})
	}
	if err := x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if p := x.pending(); len(p) != 0 {
		t.Fatalf("consumed input still pending: %v", p)
	}
	if st := x.status(intent); st != "consumed" {
		t.Fatalf("intent status %s, want consumed", st)
	}
	if st := x.workState(); st != domain.WorkCompleted {
		t.Fatalf("work %s: a consumed injection started another attempt", st)
	}
	// Replay of the intent is a no-op.
	if err := x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if _, _, injects, _ := x.e.Counts(); injects != 1 {
		t.Fatalf("consumed intent dispatched again (%d)", injects)
	}
}

// TestInjectProofOnWaitingResult: a turn that takes in an injected message
// and then waits records the proof with the wait. The registration scan does
// not wake on what it already took in; the next human message wakes it and
// is the only input of the next attempt.
func TestInjectProofOnWaitingResult(t *testing.T) {
	x := newInjectAckFixture(t, "waiting")
	intent := x.inject("taken")
	if err := x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	state, err := x.s.InspectAttempt(context.Background(), x.first.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	wait := domain.Wait{ID: "wait/waiting", Match: domain.EventMatch{Keys: []domain.CorrelationKey{x.key}}, AfterSequence: state.ObservedSequence}
	result := extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeWaiting}, ConsumedInputs: []domain.ID{"taken"}}
	if err = x.s.WaitWithResult(context.Background(), x.first.Lease, wait, false, result); err != nil {
		t.Fatal(err)
	}
	if st := x.workState(); st != domain.WorkWaiting {
		t.Fatalf("work %s: woken by the input it already took in", st)
	}
	if p := x.pending(); len(p) != 0 {
		t.Fatalf("pending %v", p)
	}
	requireAccept(t, x.f, "later", &x.key)
	requireRoute(t, x.f.Driver, "later")
	if st := x.workState(); st != domain.WorkReady {
		t.Fatalf("work %s after a new message", st)
	}
	next, err := x.s.Start(context.Background(), x.work)
	if err != nil {
		t.Fatal(err)
	}
	ids := []domain.ID{}
	for _, in := range next.Request.Inputs {
		ids = append(ids, in.ID)
	}
	if !reflect.DeepEqual(ids, []domain.ID{"later"}) {
		t.Fatalf("next attempt inputs %v, want only the new message", ids)
	}
}

// TestInjectProofOnFailedResult: a failed turn's proved injection is
// consumed; an unproved one stays for the retry, and what started the turn is
// back before it, since the result doesn't say that was taken in.
func TestInjectProofOnFailedResult(t *testing.T) {
	x := newInjectAckFixture(t, "failed")
	taken, missed := x.inject("taken"), x.inject("missed")
	for _, intent := range []string{taken, missed} {
		if err := x.s.DispatchControl(context.Background(), intent); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.s.Fail(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "crashed"}, ConsumedInputs: []domain.ID{"taken"}}); err != nil {
		t.Fatal(err)
	}
	if p := x.pending(); !reflect.DeepEqual(p, []domain.ID{"trigger/failed", "missed"}) {
		t.Fatalf("pending %v, want only the unproved input", p)
	}
	if x.status(taken) != "consumed" || x.status(missed) != "accepted" {
		t.Fatalf("statuses %s %s", x.status(taken), x.status(missed))
	}
}

// TestInjectNotAcceptingSettlesWithoutRetry: ErrNotAccepting (an adopted
// segment without stdin, a finished process) is definitive. The intent stops
// dispatching, nothing is dropped and the input reaches attempt N+1.
func TestInjectNotAcceptingSettlesWithoutRetry(t *testing.T) {
	x := newInjectAckFixture(t, "refused")
	intent := x.inject("refused")
	x.e.OnInject = func(context.Context, domain.ID, domain.Event) error { return extension.ErrNotAccepting }
	if err := x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatalf("a definitive refusal is not a dispatch failure: %v", err)
	}
	if err := x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if _, _, injects, _ := x.e.Counts(); injects != 1 {
		t.Fatalf("not-accepting intent retried (%d)", injects)
	}
	if st := x.status(intent); st != "not_accepting" {
		t.Fatalf("status %s", st)
	}
	// A proof naming it anyway grants nothing: it was never delivered.
	if err := x.s.Complete(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, ConsumedInputs: []domain.ID{"refused"}}); err != nil {
		t.Fatal(err)
	}
	if st := x.workState(); st != domain.WorkReady {
		t.Fatalf("work %s: retained input lost", st)
	}
	next, err := x.s.Start(context.Background(), x.work)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Request.Inputs) != 1 || next.Request.Inputs[0].ID != "refused" {
		t.Fatalf("N+1 inputs %+v", next.Request.Inputs)
	}
}

// TestInjectUndispatchedOrUnknownProofIgnored: an input whose intent was never
// dispatched, and an Event never injected, cannot be consumed by a proof; an
// old intent dispatched after completion goes stale instead of reaching the
// next attempt.
func TestInjectUndispatchedOrUnknownProofIgnored(t *testing.T) {
	x := newInjectAckFixture(t, "undispatched")
	intent := x.inject("queued")
	if err := x.s.Complete(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}, ConsumedInputs: []domain.ID{"queued", "trigger/undispatched", "invented"}}); err != nil {
		t.Fatal(err)
	}
	if p := x.pending(); !reflect.DeepEqual(p, []domain.ID{"queued"}) {
		t.Fatalf("pending %v", p)
	}
	next, err := x.s.Start(context.Background(), x.work)
	if err != nil {
		t.Fatal(err)
	}
	if err = x.s.DispatchControl(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if st := x.status(intent); st != "stale" {
		t.Fatalf("old intent %s", st)
	}
	x.e.Mu.Lock()
	targets := append([]domain.ID(nil), x.e.Injects...)
	x.e.Mu.Unlock()
	if len(targets) != 0 || next.Lease.ExecutionID == x.first.Lease.ExecutionID {
		t.Fatalf("old intent retargeted: %v", targets)
	}
	if len(next.Request.Inputs) != 1 || next.Request.Inputs[0].ID != "queued" {
		t.Fatalf("N+1 inputs %+v", next.Request.Inputs)
	}
}

// TestInjectCallIsBoundedAndATimeoutIsAmbiguous: the executor's Inject is
// given a deadline inside the dispatch claim's lease, so a call that hangs
// ends in time to record its outcome. Running out of time is ambiguous (the
// executor may have taken the input): the intent stays retryable and the
// input stays pending, never settled as refused.
func TestInjectCallIsBoundedAndATimeoutIsAmbiguous(t *testing.T) {
	x := newInjectAckFixture(t, "bounded")
	intent := x.inject("hung")
	var deadline time.Time
	var bounded bool
	x.e.OnInject = func(ctx context.Context, _ domain.ID, _ domain.Event) error {
		deadline, bounded = ctx.Deadline()
		// Stand in for a call that hung until its deadline, without
		// waiting for one.
		return context.DeadlineExceeded
	}
	before := time.Now()
	if err := x.s.DispatchControl(context.Background(), intent); !errors.Is(err, runtime.ErrControlDispatch) {
		t.Fatalf("dispatch = %v, want ErrControlDispatch", err)
	}
	if !bounded {
		t.Fatal("Inject was called without a deadline")
	}
	// The fixture's lease is a minute; the call gets at most half of it.
	if limit := before.Add(30*time.Second + time.Second); deadline.After(limit) {
		t.Fatalf("Inject deadline %s, want within half the lease of %s", deadline, before)
	}
	if st := x.status(intent); st != "retryable" {
		t.Fatalf("intent status %s, want retryable", st)
	}
	if p := x.pending(); !reflect.DeepEqual(p, []domain.ID{"hung"}) {
		t.Fatalf("pending %v, want the timed-out input kept", p)
	}
}

// declaredFixture is an injectAckFixture whose attempt can declare through the
// toolbelt, as an agent's turn does.
type declaredFixture struct {
	*injectAckFixture
	belt  *runtime.Toolbelt
	token string
}

func newDeclaredFixture(t *testing.T, name string) *declaredFixture {
	t.Helper()
	x := newInjectAckFixture(t, name)
	belt, err := runtime.NewToolbelt(x.f.Store, x.f.Clock.Now, x.f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{TakenIn: x.s.TakenIn})
	if err != nil {
		t.Fatal(err)
	}
	// fixture.wait waits for a comment on the Work's key through a dependency,
	// as an extension's wait does for news its types leave out.
	if err := belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{{Name: "fixture.wait", Summary: "Wait for a comment.", Input: []byte(`{"type":"object"}`),
		Wait: func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
			return extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Keys: []domain.CorrelationKey{x.key}, Types: []string{"fixture.applied"}}},
				Dependencies: []extension.Dependency{{ID: "comments", SourceKey: x.key, Types: []string{"fixture.comment"}, AliasType: "fixture.applied", FromNow: true}}}, nil
		}}}}); err != nil {
		t.Fatal(err)
	}
	token, err := belt.Issue(context.Background(), extension.Authority{ScopeID: "routing-scope", WorkID: x.work, ExecutionID: x.first.Lease.ExecutionID, Lease: x.first.Lease, ExpiresAt: x.f.Clock.Now().Add(time.Minute), Operations: []string{extension.Wait, extension.DeclareOutcome, "fixture.wait"}})
	if err != nil {
		t.Fatal(err)
	}
	return &declaredFixture{x, belt, token}
}

func (x *declaredFixture) declare(c extension.ToolCall) {
	x.t.Helper()
	if _, err := x.belt.Call(context.Background(), x.token, c); err != nil {
		x.t.Fatal(err)
	}
}

// waitFor declares a wait for one Event type on the Work's key.
func (x *declaredFixture) waitFor(typ string) {
	x.t.Helper()
	x.declare(extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{Match: domain.EventMatch{Keys: []domain.CorrelationKey{x.key}, Types: []string{typ}}}})
}

// arrive accepts and routes an Event of a type on the Work's key.
func (x *declaredFixture) arrive(id, typ string) {
	x.t.Helper()
	ev := routingEvent(x.f, id, &x.key)
	ev.Type = typ
	if err := x.f.Driver.Accept(ev); err != nil {
		x.t.Fatal(err)
	}
	requireRoute(x.t, x.f.Driver, domain.ID(id))
}

// injectTyped is inject for an Event of a type.
func (x *declaredFixture) injectTyped(id, typ string) string {
	x.t.Helper()
	x.arrive(id, typ)
	intents, err := x.f.Driver.(*schedulerDriver).Router.Intents(context.Background(), x.work)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, intent := range intents {
		if intent.EventID == domain.ID(id) {
			return intent.ID
		}
	}
	x.t.Fatalf("no inject intent for %s", id)
	return ""
}

func (x *declaredFixture) complete(kind domain.OutcomeKind, consumed ...domain.ID) {
	x.t.Helper()
	if err := x.s.Complete(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: kind}, ConsumedInputs: consumed}); err != nil {
		x.t.Fatal(err)
	}
}

// nextInputs starts the next attempt and returns the Events it is given.
func (x *declaredFixture) nextInputs() []domain.ID {
	x.t.Helper()
	next, err := x.s.Start(context.Background(), x.work)
	if err != nil {
		x.t.Fatal(err)
	}
	ids := []domain.ID{}
	for _, in := range next.Request.Inputs {
		ids = append(ids, in.ID)
	}
	return ids
}

// TestInjectNotDispatchedOnceDeclared (#1146): an Event that arrives between
// the turn's wait and its end is never injected into it, since the toolbelt
// refuses the turn's every call by then. One the wait is for wakes it; any
// other stays queued and is presented with the wake.
func TestInjectNotDispatchedOnceDeclared(t *testing.T) {
	for name, tc := range map[string]struct {
		typ   string
		state domain.WorkState
	}{
		"matching": {"fixture.applied", domain.WorkReady},
		"other":    {"fixture.comment", domain.WorkWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			x := newDeclaredFixture(t, "declared")
			x.waitFor("fixture.applied")
			intent := x.injectTyped("arrived", tc.typ)
			if err := x.s.DispatchControl(context.Background(), intent); err != nil {
				t.Fatal(err)
			}
			if _, _, injects, _ := x.e.Counts(); injects != 0 {
				t.Fatalf("injected into a turn that had declared its wait (%d)", injects)
			}
			if st := x.status(intent); st != "stale" {
				t.Fatalf("intent status %s, want stale", st)
			}
			x.complete(domain.OutcomeCompleted)
			if st := x.workState(); st != tc.state {
				t.Fatalf("work %s, want %s", st, tc.state)
			}
			if p := x.pending(); !reflect.DeepEqual(p, []domain.ID{"arrived"}) {
				t.Fatalf("pending %v, want the Event kept", p)
			}
			want := []domain.ID{"arrived"}
			if tc.state == domain.WorkWaiting {
				x.arrive("applied", "fixture.applied")
				want = append(want, "applied")
			}
			if ids := x.nextInputs(); !reflect.DeepEqual(ids, want) {
				t.Fatalf("next inputs %v, want %v", ids, want)
			}
		})
	}
}

// TestInjectTakenInAroundTheDeclaration (#1146): an injection dispatched just
// before the turn declares its wait can be taken in on either side of it. The
// host asks the executor as the turn declares: only what it had taken in by
// then is consumed. Anything else is kept, whatever the result says of it, and
// wakes the wait it matches.
func TestInjectTakenInAroundTheDeclaration(t *testing.T) {
	taken := func(ids ...domain.ID) func(context.Context, domain.ID) ([]domain.ID, error) {
		return func(context.Context, domain.ID) ([]domain.ID, error) { return ids, nil }
	}
	for name, tc := range map[string]struct {
		typ    string
		taken  func(context.Context, domain.ID) ([]domain.ID, error)
		state  domain.WorkState
		kept   bool
		status string
	}{
		"before":          {"fixture.applied", taken("raced"), domain.WorkWaiting, false, "consumed"},
		"after, matching": {"fixture.applied", taken(), domain.WorkReady, true, "accepted"},
		"after, other":    {"fixture.comment", taken(), domain.WorkWaiting, true, "accepted"},
		"another taken":   {"fixture.applied", taken("invented"), domain.WorkReady, true, "accepted"},
		"no answer": {"fixture.applied", func(context.Context, domain.ID) ([]domain.ID, error) {
			return []domain.ID{"raced"}, extension.ErrUnsupported
		}, domain.WorkReady, true, "accepted"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newDeclaredFixture(t, "race")
			x.e.OnTakenIn = tc.taken
			intent := x.injectTyped("raced", tc.typ)
			// The turn declares while the injection is on its way.
			x.e.OnInject = func(context.Context, domain.ID, domain.Event) error {
				x.waitFor("fixture.applied")
				return nil
			}
			if err := x.s.DispatchControl(context.Background(), intent); err != nil {
				t.Fatal(err)
			}
			x.complete(domain.OutcomeCompleted, "raced")
			if st := x.workState(); st != tc.state {
				t.Fatalf("work %s, want %s", st, tc.state)
			}
			if kept := len(x.pending()) == 1; kept != tc.kept {
				t.Fatalf("pending %v, want kept %v", x.pending(), tc.kept)
			}
			if st := x.status(intent); st != tc.status {
				t.Fatalf("intent status %s, want %s", st, tc.status)
			}
		})
	}
}

// TestInjectedInputWakesADependencyUnlessTakenIn (#1520): the turn waits
// for a comment through a dependency on its Work's own key, and one was
// injected before it asked. Taken in, it is consumed and is no news to the
// wait. Otherwise it is still unread, and the wait wakes for it.
func TestInjectedInputWakesADependencyUnlessTakenIn(t *testing.T) {
	for name, tc := range map[string]struct {
		taken []domain.ID
		state domain.WorkState
		kept  bool
	}{
		"taken in":     {[]domain.ID{"comment"}, domain.WorkWaiting, false},
		"not taken in": {nil, domain.WorkReady, true},
	} {
		t.Run(name, func(t *testing.T) {
			x := newDeclaredFixture(t, "dependency")
			x.e.OnTakenIn = func(context.Context, domain.ID) ([]domain.ID, error) { return tc.taken, nil }
			if err := x.s.DispatchControl(context.Background(), x.injectTyped("comment", "fixture.comment")); err != nil {
				t.Fatal(err)
			}
			x.declare(extension.ToolCall{Operation: "fixture.wait"})
			x.complete(domain.OutcomeCompleted, "comment")
			if err := x.s.ReconcileSubscriptions(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
			if st := x.workState(); st != tc.state {
				t.Fatalf("work %s, want %s", st, tc.state)
			}
			if kept := slices.Contains(x.pending(), "comment"); kept != tc.kept {
				t.Fatalf("pending %v, want the comment kept %v", x.pending(), tc.kept)
			}
		})
	}
}

// TestHintedFailureAfterADeclaredWaitStillWaits: a turn that declared a wait
// and then hit a usage limit waits; the hint never costs the result.
func TestHintedFailureAfterADeclaredWaitStillWaits(t *testing.T) {
	x := newDeclaredFixture(t, "hinted-wait")
	x.waitFor("fixture.applied")
	reset := x.f.Clock.Now().Add(time.Hour)
	if err := x.s.Complete(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "usage limit"}, RetryHint: &extension.RetryHint{ResetAt: &reset}}); err != nil {
		t.Fatal(err)
	}
	if st := x.workState(); st != domain.WorkWaiting {
		t.Fatalf("work %s, want waiting", st)
	}
}

// TestMisplacedHintDoesNotRefuseTheResult: a hint on a result that isn't a
// failure means nothing, and is dropped rather than costing the result.
func TestMisplacedHintDoesNotRefuseTheResult(t *testing.T) {
	x := newDeclaredFixture(t, "misplaced-hint")
	if err := x.s.Complete(context.Background(), x.first.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, RetryHint: &extension.RetryHint{}}); err != nil {
		t.Fatal(err)
	}
	if st := x.workState(); st != domain.WorkCompleted {
		t.Fatalf("work %s, want completed", st)
	}
}

// TestInjectAfterDeclaredOutcomeStartsTheNextTurn: the same for a declared
// outcome. Input that arrives, or is taken in, after it keeps the Work open
// and starts the next attempt.
func TestInjectAfterDeclaredOutcomeStartsTheNextTurn(t *testing.T) {
	x := newDeclaredFixture(t, "outcome")
	raced := x.injectTyped("raced", "fixture.comment")
	if err := x.s.DispatchControl(context.Background(), raced); err != nil {
		t.Fatal(err)
	}
	x.declare(extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done"}})
	late := x.injectTyped("late", "fixture.comment")
	if err := x.s.DispatchControl(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	if _, _, injects, _ := x.e.Counts(); injects != 1 {
		t.Fatalf("%d injects, want only the one before the outcome", injects)
	}
	x.complete(domain.OutcomeCompleted, "raced")
	if st := x.workState(); st != domain.WorkReady {
		t.Fatalf("work %s: input the turn could not act on was lost", st)
	}
	if ids := x.nextInputs(); !reflect.DeepEqual(ids, []domain.ID{"raced", "late"}) {
		t.Fatalf("next inputs %v", ids)
	}
}
