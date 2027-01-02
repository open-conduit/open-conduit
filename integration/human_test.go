package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	hu "github.com/open-conduit/open-conduit/extensions/human"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// humanHarness runs human.ask on the production toolbelt and scheduler for
// a real attempt, with a scope whose first `human` entry is "decisions".
type humanHarness struct {
	*toolbeltHarness
	control    *runtime.Control
	actions    hu.Actions
	configured bool
	// deploys counts the runs of fixture.deploy, an operation a gate can
	// name; fixture.read is another.
	deploys *int
}

// humanRoute is the fixture route, except that, like every daemon route, it
// gives Events on an ask key no Work: they reach the asker only as aliases.
func humanRoute(in extension.RouteInput) (extension.RouteDecision, error) {
	if k := in.Event.Event.CorrelationKey; k != nil && k.Source == hu.Type {
		return extension.RouteDecision{}, nil
	}
	return routingDecision(in)
}

func newHumanHarness(t *testing.T, mode string, entries ...string) *humanHarness {
	t.Helper()
	var es hu.Entries
	for _, entry := range entries {
		var x struct {
			Name   string
			Config json.RawMessage
		}
		if err := json.Unmarshal([]byte(entry), &x); err != nil {
			t.Fatal(err)
		}
		cfg, err := hu.ParseConfig(x.Config)
		if err != nil {
			t.Fatal(err)
		}
		es = append(es, hu.Entry{Name: x.Name, Config: cfg})
	}
	o := routingOptions(routingHandlerFunc(humanRoute), "queue")
	o.Capabilities = domain.Capabilities{Toolbelt: extension.ToolbeltCLI}
	f, executor := schedulerFixture(t, mode, o)
	base := f.Driver.(*schedulerDriver)
	th := &toolbeltHarness{f: f, executor: executor, echoes: new(int), deny: new(bool), mu: &sync.Mutex{}}
	h := &humanHarness{toolbeltHarness: th, configured: true, deploys: new(int)}
	h.actions = hu.Actions{Store: f.Store, Entry: es[0], Now: f.Clock.Now}
	tools, err := hu.NewTools(hu.Options{Store: f.Store, Now: f.Clock.Now, Entries: func(scope domain.ID) hu.Entries {
		if scope != "routing-scope" || !h.configured {
			return nil
		}
		return es
	}})
	if err != nil {
		t.Fatal(err)
	}
	ops := []string{extension.Emit, extension.CreateWork, extension.Wait, extension.DeclareOutcome, extension.ReadContext, hu.OpAsk, "fixture.deploy", "fixture.read", "fixture.git.credential"}
	belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, base.Router, runtime.ToolbeltOptions{
		Grant: func(context.Context, runtime.AttemptState) (runtime.ToolbeltGrant, error) {
			return runtime.ToolbeltGrant{Operations: ops}, nil
		},
		Authorize: func(context.Context, runtime.AuthorityCheck) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = belt.Register(tools.Registration()); err != nil {
		t.Fatal(err)
	}
	ran := func(n *int) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
			if n != nil {
				*n++
			}
			return domain.Payload{Schema: "fixture.out.v1", Data: json.RawMessage(`{"ok":true}`)}, nil
		}
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{
		{Name: "fixture.deploy", Wants: "deploy to {env}", Handler: ran(h.deploys)}, {Name: "fixture.read", Handler: ran(nil)},
		// fixture.git.credential serves git.credential, so only the host's
		// git transport calls it; its runs count as deploys.
		{Name: "fixture.git.credential", Handler: ran(h.deploys), Serves: extension.CapabilityGitCredential}}}); err != nil {
		t.Fatal(err)
	}
	options := base.Options
	options.Toolbelt, options.ToolbeltEndpoints = belt, fixtureEndpoint("unix:///fixture/toolbelt.sock")
	options.AliasFilter = belt.DependencyFilter
	th.scheduler = newTestScheduler(t, f, options)
	th.belt = belt
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		th.mu.Lock()
		th.token = r.Context.ToolbeltToken
		th.mu.Unlock()
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		handle := &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}
		executor.Mu.Lock()
		if executor.Handles == nil {
			executor.Handles = map[domain.ID]extension.RunHandle{}
		}
		executor.Handles[r.Execution.ID] = handle
		executor.Mu.Unlock()
		return handle, nil
	}
	key := toolbeltKey
	requireAccept(t, f, "trigger", &key)
	requireRoute(t, f.Driver, "trigger")
	// A start gate may hold the Work: then there is no attempt yet.
	if th.attempt, err = th.scheduler.Start(context.Background(), "work/item"); err != nil && !errors.Is(err, runtime.ErrGateHeld) {
		t.Fatal(err)
	}
	if h.control, err = runtime.NewControl(f.Store, f.Clock.Now, base.Router, th.scheduler, runtime.CausalLimits{}); err != nil {
		t.Fatal(err)
	}
	return h
}

const decisions = `{"name":"decisions","type":"human","config":{}}`

func (h *humanHarness) target(t *testing.T) extension.ActionTarget {
	t.Helper()
	var tg extension.ActionTarget
	routingRead(t, h.f, func(tx storage.Tx) error {
		w, err := tx.Work("work/item")
		if err != nil {
			return err
		}
		tg.Work = &w
		tg.Scope, err = tx.Scope(w.ScopeID)
		return err
	})
	return tg
}

// ask calls human.ask and ends the attempt, so the wait registers.
func (h *humanHarness) ask(t *testing.T, input string) extension.ToolResult {
	t.Helper()
	out, err := h.belt.CallRequest(context.Background(), h.token, "ask-1", extension.ToolCall{Operation: hu.OpAsk, Input: domain.Payload{Schema: "human.ask.v1", Data: json.RawMessage(input)}})
	if err != nil || out.Wait == nil {
		t.Fatalf("human.ask: %+v %v", out, err)
	}
	if err = h.scheduler.Complete(context.Background(), h.attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "asked"}}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	return out
}

// answer invokes the action as caller and accepts its Event as the
// management API does.
func (h *humanHarness) answer(t *testing.T, caller extension.Caller, input, key string) (domain.AcceptedEvent, error) {
	t.Helper()
	tg := h.target(t)
	plan, err := h.actions.Invoke(context.Background(), extension.ActionCall{Target: tg, Action: hu.ActionAnswer, Input: input, Caller: caller})
	if err != nil {
		return domain.AcceptedEvent{}, err
	}
	// The plan names the ask key, so the host addresses the Event by it.
	a, _, err := h.control.SubmitAction(context.Background(), runtime.ActionEvent{ScopeID: tg.Scope.ID, Target: tg.Work.ID, Provider: "decisions", Action: hu.ActionAnswer, Key: key, Event: plan.Event})
	return a, err
}

func refusedWith(t *testing.T, err error, code string) {
	t.Helper()
	var oe *extension.OperationError
	if !errors.As(err, &oe) || oe.Code != code {
		t.Fatalf("want refusal %s, got %v", code, err)
	}
}

func (h *humanHarness) reconcile(t *testing.T) {
	t.Helper()
	if err := h.scheduler.ReconcileSubscriptions(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
}

func (h *humanHarness) eventsOfType(t *testing.T, typ string) []domain.AcceptedEvent {
	t.Helper()
	var out []domain.AcceptedEvent
	routingRead(t, h.f, func(tx storage.Tx) error {
		all, err := tx.Events(0, 0)
		for _, a := range all {
			if a.Event.Type == typ {
				out = append(out, a)
			}
		}
		return err
	})
	return out
}

// An ask parks the Work; only the authorised answer action, from one of
// the ask's responders, with a valid option, wakes it, and exactly once.
// A posted Event of the same family and key is not an answer.
func TestHumanAskAnsweredThroughTheAction(t *testing.T) {
	for _, mode := range []string{"persistent", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			h := newHumanHarness(t, mode, decisions)
			ctx := context.Background()
			out := h.ask(t, `{"question":"Ship the migration tonight?","options":["yes","no"],"context":"private"}`)
			var told map[string]any
			if json.Unmarshal(out.Output.Data, &told) != nil || told["asked"] != true {
				t.Fatalf("output: %s", out.Output.Data)
			}
			if _, leaked := told["ask"]; leaked {
				t.Fatalf("the ask key reached the agent: %s", out.Output.Data)
			}
			w, work := waitState(t, h.toolbeltHarness, out.Wait.ID)
			if w.State != domain.WaitActive || work.State != domain.WorkWaiting {
				t.Fatalf("not parked: %v %v", w.State, work.State)
			}
			// The ask key is not the Work's.
			for _, k := range work.CorrelationKeys {
				if k.Source == hu.Type {
					t.Fatalf("the Work owns the ask key: %+v", k)
				}
			}

			acts, err := h.actions.Actions(ctx, h.target(t))
			if err != nil || len(acts) != 1 || acts[0].ID != hu.ActionAnswer || acts[0].Prompt == "" || strings.Join(acts[0].Choices, ",") != "yes,no" || !acts[0].Awaited {
				t.Fatalf("answer not offered: %+v %v", acts, err)
			}
			if lines, ok := hu.Annotate(ctx, h.f.Store, h.actions.Entry, work, h.f.Clock.Now()); !ok || lines[0].Value != "Ship the migration tonight?" {
				t.Fatalf("annotation: %+v %v", lines, ok)
			}
			panels, err := h.actions.Panels(ctx, h.target(t))
			if err != nil || len(panels) != 1 || panels[0].Sections[0].Text != "Ship the migration tonight?" {
				t.Fatalf("question panel: %+v %v", panels, err)
			}
			if last := panels[0].Sections[len(panels[0].Sections)-1]; len(last.Actions) != 1 || last.Actions[0] != hu.ActionAnswer {
				t.Fatalf("question panel lacks the answer button: %+v", last)
			}

			_, err = h.answer(t, extension.Caller{Kind: "slack_user", ID: "U1"}, "yes", "stranger")
			refusedWith(t, err, "not_allowed")
			_, err = h.answer(t, extension.LocalOperator, "maybe", "bad")
			refusedWith(t, err, "invalid_input")

			// A posted Event with the answer's family, key and data.
			var rec struct{ ID string }
			routingRead(t, h.f, func(tx storage.Tx) error {
				id, err := tx.Get(hu.Namespace, "work/work/item")
				rec.ID = string(id)
				return err
			})
			key := domain.CorrelationKey{Source: hu.Type, ExternalID: "ask/" + rec.ID}
			forged, _ := json.Marshal(hu.AnswerPayload{Ask: rec.ID, Answer: "yes", Responder: "operator:local"})
			if _, _, err = h.control.SubmitEvent(ctx, runtime.ManualEvent{ScopeID: "routing-scope", Type: hu.TypeAnswer, DeliveryID: "forged", CorrelationKey: &key, Data: domain.Payload{Schema: hu.SchemaAnswer, Data: forged}}); err != nil {
				t.Fatal(err)
			}
			h.reconcile(t)
			if w, _ := waitState(t, h.toolbeltHarness, out.Wait.ID); w.State != domain.WaitActive {
				t.Fatalf("a posted Event answered the ask: %v", w.State)
			}
			if len(h.eventsOfType(t, hu.TypeAnswered)) != 0 {
				t.Fatal("a posted Event was aliased")
			}

			first, err := h.answer(t, extension.LocalOperator, "2", "a1")
			if err != nil {
				t.Fatal(err)
			}
			var p hu.AnswerPayload
			if first.Event.Source != extension.ActionSource || json.Unmarshal(first.Event.Data.Data, &p) != nil || p.Answer != "no" || p.Option != 2 || p.Responder != "operator:local" {
				t.Fatalf("answer event: %+v %s", first.Event, first.Event.Data.Data)
			}
			// Accepted but not yet woken: a second answer is refused.
			_, err = h.answer(t, extension.LocalOperator, "yes", "a2")
			refusedWith(t, err, "not_outstanding")

			h.reconcile(t)
			h.reconcile(t)
			w, work = waitState(t, h.toolbeltHarness, out.Wait.ID)
			if w.State != domain.WaitWoken || work.State != domain.WorkReady {
				t.Fatalf("answer did not wake: %v %v", w.State, work.State)
			}
			aliases := h.eventsOfType(t, hu.TypeAnswered)
			if len(aliases) != 1 || aliases[0].Event.CausationID != first.Event.ID || aliases[0].Event.ID != w.WakeEventID {
				t.Fatalf("aliases: %+v wake %s", aliases, w.WakeEventID)
			}
			var alias struct{ Label string }
			if json.Unmarshal(aliases[0].Event.Data.Data, &alias) != nil || alias.Label != "a person's answer" {
				t.Fatalf("alias payload: %s", aliases[0].Event.Data.Data)
			}

			// Closed: no action, refused, recorded as answered.
			if acts, _ := h.actions.Actions(ctx, h.target(t)); len(acts) != 0 {
				t.Fatalf("answer offered on a closed ask: %+v", acts)
			}
			_, err = h.answer(t, extension.LocalOperator, "yes", "a3")
			refusedWith(t, err, "not_outstanding")
			res, err := hu.Sync(ctx, h.f.Store, h.f.Clock.Now())
			if err != nil || res.Answered != 1 {
				t.Fatalf("sync: %+v %v", res, err)
			}
			a, err := hu.Settle(ctx, h.f.Store, rec.ID, h.f.Clock.Now())
			if err != nil || a.State != hu.StateAnswered || a.Answer == nil || a.Answer.Event != first.Event.ID || a.Answer.Answer != "no" {
				t.Fatalf("record: %+v %v", a, err)
			}
			if len(h.eventsOfType(t, hu.TypeAnswer)) != 2 {
				t.Fatal("expected the forged Event and one answer, nothing more")
			}
		})
	}
}

// Two answers that race both land; the lowest sequence wakes the asker and
// is the answer, the other is audited as late and rendered as not counting.
func TestHumanAskFirstAnswerWins(t *testing.T) {
	h := newHumanHarness(t, "persistent", decisions)
	ctx := context.Background()
	out := h.ask(t, `{"question":"Which region?"}`)
	tg := h.target(t)
	var plans []extension.ActionPlan
	for _, in := range []string{"eu-west", "us-east"} {
		plan, err := h.actions.Invoke(ctx, extension.ActionCall{Target: tg, Action: hu.ActionAnswer, Input: in, Caller: extension.LocalOperator})
		if err != nil {
			t.Fatal(err)
		}
		plans = append(plans, plan)
	}
	var accepted []domain.AcceptedEvent
	for i, plan := range plans {
		a, _, err := h.control.SubmitAction(ctx, runtime.ActionEvent{ScopeID: tg.Scope.ID, Target: tg.Work.ID, Provider: "decisions", Action: hu.ActionAnswer, Key: []string{"r1", "r2"}[i], Event: plan.Event})
		if err != nil {
			t.Fatal(err)
		}
		accepted = append(accepted, a)
	}
	h.reconcile(t)
	w, _ := waitState(t, h.toolbeltHarness, out.Wait.ID)
	aliases := h.eventsOfType(t, hu.TypeAnswered)
	if w.State != domain.WaitWoken || len(aliases) != 1 || aliases[0].Event.CausationID != accepted[0].Event.ID {
		t.Fatalf("wake: %v %+v", w.State, aliases)
	}
	if _, err := hu.Sync(ctx, h.f.Store, h.f.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	// The asker is told the answer that woke it, and only that one.
	text, ok := hu.RenderEvent(aliases[0].Event, hu.Lookup(ctx, h.f.Store, h.f.Clock.Now))
	if !ok || !strings.Contains(text, "Which region?") || !strings.Contains(text, "eu-west") || strings.Contains(text, "us-east") {
		t.Fatalf("render: %s", text)
	}
	if d, ok := hu.DescribeEvent(aliases[0].Event, hu.Lookup(ctx, h.f.Store, h.f.Clock.Now)); !ok || d.Validate() != nil || d.Speaker != extension.SpeakerPerson || d.By != extension.LocalOperator.String() || !strings.Contains(d.Text, "Which region?") || !strings.Contains(d.Text, "eu-west") {
		t.Fatalf("description: %+v %v", d, ok)
	}
	routingRead(t, h.f, func(tx storage.Tx) error {
		for _, a := range accepted {
			if _, err := tx.WorkByCorrelation(*a.Event.CorrelationKey); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("an answer gave the ask key Work: %v", err)
			}
		}
		return nil
	})
	var rec struct{ ID string }
	routingRead(t, h.f, func(tx storage.Tx) error {
		id, err := tx.Get(hu.Namespace, "work/work/item")
		rec.ID = string(id)
		return err
	})
	a, err := hu.Settle(ctx, h.f.Store, rec.ID, h.f.Clock.Now())
	if err != nil || a.Answer == nil || a.Answer.Event != accepted[0].Event.ID || len(a.Late) != 1 || a.Late[0].Event != accepted[1].Event.ID {
		t.Fatalf("audit: %+v %v", a, err)
	}
}

// An Event accepted while the turn runs puts the ask after the attempt's
// acknowledged input, the watermark its wait registers with. The ask is
// still answerable from its panel and its action (issue #99).
func TestHumanAskAfterInputDuringTheTurn(t *testing.T) {
	h := newHumanHarness(t, "persistent", decisions)
	ctx := context.Background()
	elsewhere := domain.CorrelationKey{Source: "fixture/account", ExternalID: "elsewhere"}
	requireAccept(t, h.f, "mid-turn", &elsewhere)
	out := h.ask(t, `{"question":"Approve?","options":["Approve","Deny"]}`)
	var asked uint64
	routingRead(t, h.f, func(tx storage.Tx) error {
		var err error
		asked, err = tx.LatestSequence()
		return err
	})
	if out.Wait.AfterSequence >= asked {
		t.Fatalf("fixture: wait watermark %d is not before the ask's %d", out.Wait.AfterSequence, asked)
	}
	acts, err := h.actions.Actions(ctx, h.target(t))
	if err != nil || len(acts) != 1 || acts[0].ID != hu.ActionAnswer {
		t.Fatalf("answer not offered: %+v %v", acts, err)
	}
	panels, err := h.actions.Panels(ctx, h.target(t))
	if err != nil || len(panels) != 1 {
		t.Fatalf("question panel: %+v %v", panels, err)
	}
	if last := panels[0].Sections[len(panels[0].Sections)-1]; len(last.Actions) != 1 || last.Actions[0] != hu.ActionAnswer {
		t.Fatalf("question panel lacks the answer button: %+v", last)
	}
	if _, err = h.answer(t, extension.LocalOperator, "1", "a1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	if w, _ := waitState(t, h.toolbeltHarness, out.Wait.ID); w.State != domain.WaitWoken {
		t.Fatalf("answer did not wake: %v", w.State)
	}
}

// An ask whose entry does not let the local operator answer refuses it;
// an ask past its deadline wakes the asker without an answer and expires.
func TestHumanAskWrongResponderAndDeadline(t *testing.T) {
	h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"responders":["slack_user:U1"]}}`)
	ctx := context.Background()
	deadline := h.f.Clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	out := h.ask(t, `{"question":"Approve?","deadline":"`+deadline+`"}`)
	_, err := h.answer(t, extension.LocalOperator, "yes", "op")
	refusedWith(t, err, "not_allowed")
	if len(h.eventsOfType(t, hu.TypeAnswer)) != 0 {
		t.Fatal("a refused answer left an Event")
	}
	h.f.Clock.Advance(2 * time.Hour)
	// The due timeout wakes the asker without an answer.
	if err := h.scheduler.Wake(ctx, out.Wait.ID); err != nil {
		t.Fatal(err)
	}
	if w, _ := waitState(t, h.toolbeltHarness, out.Wait.ID); w.State != domain.WaitWoken {
		t.Fatalf("deadline did not wake: %v", w.State)
	}
	if acts, _ := h.actions.Actions(ctx, h.target(t)); len(acts) != 0 {
		t.Fatalf("answer offered after the deadline: %+v", acts)
	}
	res, err := hu.Sync(ctx, h.f.Store, h.f.Clock.Now())
	if err != nil || res.Expired != 1 {
		t.Fatalf("sync: %+v %v", res, err)
	}
}

// A scope without a `human` entry refuses the ask and keeps authority.
func TestHumanAskNeedsAnEntry(t *testing.T) {
	h := newHumanHarness(t, "persistent", decisions)
	h.configured = false
	_, err := h.belt.Call(context.Background(), h.token, extension.ToolCall{Operation: hu.OpAsk, Input: domain.Payload{Schema: "human.ask.v1", Data: json.RawMessage(`{"question":"?"}`)}})
	refusedWith(t, err, "not_configured")
	if _, err = h.belt.Call(context.Background(), h.token, extension.ToolCall{Operation: extension.ReadContext}); err != nil {
		t.Fatalf("refusal released authority: %v", err)
	}
}

// The answer action meets the shared action contract.
func TestHumanAnswerActionContract(t *testing.T) {
	bad := "maybe"
	conformance.RunActions(t, func() conformance.ActionFixture {
		h := newHumanHarness(t, "persistent", decisions)
		h.ask(t, `{"question":"Go?","options":["yes","no"]}`)
		other := h.target(t)
		other.Work = nil
		return conformance.ActionFixture{Provider: h.actions, Available: h.target(t), Unavailable: other, Action: hu.ActionAnswer, Input: "yes", BadInput: &bad,
			Caller: extension.LocalOperator, Stranger: extension.Caller{Kind: "slack_user", ID: "U9"}, EventType: hu.TypeAnswer}
	})
}

// The asks meet the shared request contract (issue #681), also in the
// window before Sync settles an answered ask: ask A is approved and the
// call runs, then the Work asks B before any pass. A is reported answered
// without an action, and only B names the answer action, so a surface
// can't pair A's responders with B's buttons.
func TestHumanRequestsContract(t *testing.T) {
	conformance.RunRequests(t, func() conformance.RequestFixture {
		h := newHumanHarness(t, "persistent", gated)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.park(t, out)
		if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
			t.Fatal(err)
		}
		h.reconcile(t)
		h.reconcile(t)
		h.resume(t)
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil {
			t.Fatalf("the approved call did not run: %+v %v", out, err)
		}
		if out, err = h.deploy(t, `{"env":"staging"}`); err != nil || out.Wait == nil {
			t.Fatalf("the second call was not held: %+v %v", out, err)
		}
		h.park(t, out)
		rs, err := h.actions.Requests(context.Background(), h.target(t))
		if err != nil || len(rs) != 2 || rs[0].State != extension.RequestAnswered || rs[0].Action != "" || rs[1].State != extension.RequestOpen || rs[1].Action != hu.ActionAnswer {
			t.Fatalf("requests before Sync: %+v %v", rs, err)
		}
		scope := h.target(t)
		scope.Work = nil
		return conformance.RequestFixture{Provider: h.actions, Answerable: h.target(t), Others: []extension.ActionTarget{scope}}
	})
}

// The question panel meets the shared panel contract: shown with its answer
// button on Work parked on an ask, and not on the scope.
func TestHumanQuestionPanelContract(t *testing.T) {
	conformance.RunPanels(t, func() conformance.PanelFixture {
		h := newHumanHarness(t, "persistent", decisions)
		h.ask(t, `{"question":"Go?","options":["yes","no"],"context":"the migration"}`)
		other := h.target(t)
		other.Work = nil
		return conformance.PanelFixture{Provider: h.actions, Shown: h.target(t), Hidden: other}
	})
}

// gated is a `human` entry whose gate names fixture.deploy.
const gated = `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.deploy"],"timeout":"2h"}]}}`

// deploy calls fixture.deploy with input under the attempt's token.
func (h *humanHarness) deploy(t *testing.T, input string) (extension.ToolResult, error) {
	t.Helper()
	return h.belt.Call(context.Background(), h.token, extension.ToolCall{Operation: "fixture.deploy", Input: domain.Payload{Schema: "fixture.deploy.v1", Data: json.RawMessage(input)}})
}

// park ends the attempt after a gate parked a call, so the wait registers.
func (h *humanHarness) park(t *testing.T, out extension.ToolResult) {
	t.Helper()
	if out.Wait == nil {
		t.Fatalf("not parked: %+v", out)
	}
	if err := h.scheduler.Complete(context.Background(), h.attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "gated"}}); err != nil {
		t.Fatalf("complete: %v", err)
	}
}

// resume starts the Work's next attempt once its wait has woken.
func (h *humanHarness) resume(t *testing.T) {
	t.Helper()
	var err error
	if h.attempt, err = h.scheduler.Start(context.Background(), "work/item"); err != nil {
		t.Fatalf("resume: %v", err)
	}
}

// A gated operation never runs on its first call: the host parks the caller
// on an approval request. An approval lets the same call (the same input,
// in any key order) through exactly once; the next identical call asks
// again. Operations the gate doesn't name pass untouched.
func TestHumanGateApprovesTheSameCallOnce(t *testing.T) {
	for _, mode := range []string{"persistent", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			h := newHumanHarness(t, mode, gated)
			ctx := context.Background()
			if _, err := h.belt.Call(ctx, h.token, extension.ToolCall{Operation: "fixture.read", Input: domain.Payload{Schema: "fixture.read.v1", Data: json.RawMessage(`{}`)}}); err != nil {
				t.Fatalf("an ungated operation was stopped: %v", err)
			}
			out, err := h.deploy(t, `{"env":"prod","version":"1.2"}`)
			if err != nil {
				t.Fatal(err)
			}
			var told map[string]any
			if json.Unmarshal(out.Output.Data, &told) != nil || told["approval_required"] != true || told["operation"] != "fixture.deploy" {
				t.Fatalf("output: %s", out.Output.Data)
			}
			if *h.deploys != 0 {
				t.Fatal("the gated operation ran before approval")
			}
			// The parked call released authority, like any wait.
			if _, err = h.belt.Call(ctx, h.token, extension.ToolCall{Operation: extension.ReadContext}); !errors.Is(err, extension.ErrUnauthorized) {
				t.Fatalf("authority kept after parking: %v", err)
			}
			h.park(t, out)
			w, work := waitState(t, h.toolbeltHarness, out.Wait.ID)
			if w.State != domain.WaitActive || work.State != domain.WorkWaiting || w.Owner != hu.Type || w.TimeoutTimerID == "" {
				t.Fatalf("not parked on a timed approval: %+v %v", w, work.State)
			}

			acts, err := h.actions.Actions(ctx, h.target(t))
			if err != nil || len(acts) != 1 || strings.Join(acts[0].Choices, ",") != "approve,refuse" || !strings.Contains(acts[0].Label, "fixture.deploy") || !acts[0].Awaited {
				t.Fatalf("approval not offered: %+v %v", acts, err)
			}
			// What a surface away from the panel shows: the call and its input.
			if !strings.Contains(acts[0].Detail, "Allow fixture.deploy?") || !strings.Contains(acts[0].Detail, `"env": "prod"`) {
				t.Fatalf("approval detail: %q", acts[0].Detail)
			}
			panels, err := h.actions.Panels(ctx, h.target(t))
			if err != nil || len(panels) != 1 || panels[0].Title != "Approval needed" || !strings.Contains(panels[0].Sections[1].Text, `"env": "prod"`) {
				t.Fatalf("approval panel: %+v %v", panels, err)
			}
			_, err = h.answer(t, extension.Caller{Kind: "slack_user", ID: "U1"}, "approve", "stranger")
			refusedWith(t, err, "not_allowed")
			if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
				t.Fatal(err)
			}
			h.reconcile(t)
			h.reconcile(t)
			if w, _ = waitState(t, h.toolbeltHarness, out.Wait.ID); w.State != domain.WaitWoken {
				t.Fatalf("approval did not wake: %v", w.State)
			}
			aliases := h.eventsOfType(t, hu.TypeAnswered)
			if text, ok := hu.RenderEvent(aliases[0].Event, hu.Lookup(ctx, h.f.Store, h.f.Clock.Now)); !ok || !strings.Contains(text, "approved your call to fixture.deploy") {
				t.Fatalf("render: %s", text)
			}

			h.resume(t)
			// Another input is another call: it asks for itself.
			if out, err = h.deploy(t, `{"env":"staging","version":"1.2"}`); err != nil || out.Wait == nil || *h.deploys != 0 {
				t.Fatalf("a different call rode the approval: %+v %v", out, err)
			}
			h.park(t, out)
			if _, err = h.answer(t, extension.LocalOperator, "approve", "a2"); err != nil {
				t.Fatal(err)
			}
			h.reconcile(t)
			h.reconcile(t)
			h.resume(t)
			// The approved call, its keys reordered, goes through once.
			if out, err = h.deploy(t, ` {"version":"1.2", "env":"staging"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
				t.Fatalf("the approved call did not run: %+v %v (runs %d)", out, err, *h.deploys)
			}
			if out, err = h.deploy(t, `{"env":"staging","version":"1.2"}`); err != nil || out.Wait == nil || *h.deploys != 1 {
				t.Fatalf("an approval let a second call through: %+v %v (runs %d)", out, err, *h.deploys)
			}
		})
	}
}

// A gated call the host's git transport made for the agent is told to the
// agent in its own terms: held, git's sign-in waits for approval; approved,
// the agent is told to run the same git command again, not to call the
// operation, whose direct call is refused gated or not, so its token never
// reaches the agent. The approval lets one helper call with the same host
// and path through, and the next asks again.
func TestHumanGateOnACapabilityTellsTheAgentWhatToRun(t *testing.T) {
	h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.git.credential"],"timeout":"2h"}]}}`)
	ctx := context.Background()
	in := domain.Payload{Data: json.RawMessage(`{"host":"github.com","path":"acme/app.git","protocol":"https"}`)}
	helper := extension.ToolCall{Operation: "fixture.git.credential", Input: in, Capability: extension.CapabilityGitCredential}
	direct := extension.ToolCall{Operation: "fixture.git.credential", Input: in}
	_, err := h.belt.Call(ctx, h.token, direct)
	refusedWith(t, err, extension.CodeCapabilityOnly)
	if !strings.Contains(err.Error(), "git signs in by itself") {
		t.Fatalf("direct refusal: %v", err)
	}
	out, err := h.belt.Call(ctx, h.token, helper)
	if err != nil {
		t.Fatal(err)
	}
	var told struct{ Next string }
	if json.Unmarshal(out.Output.Data, &told) != nil || !strings.Contains(told.Next, "git's sign-in to github.com/acme/app.git needs a person's approval") || !strings.Contains(told.Next, "run the same git command again") {
		t.Fatalf("held: %s", out.Output.Data)
	}
	h.park(t, out)
	if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	aliases := h.eventsOfType(t, hu.TypeAnswered)
	text, ok := hu.RenderEvent(aliases[0].Event, hu.Lookup(ctx, h.f.Store, h.f.Clock.Now))
	if want := "### A person approved git's sign-in to github.com/acme/app.git\nRun the same git command again: it goes through once."; !ok || text != want {
		t.Fatalf("render = %q, want %q", text, want)
	}
	h.resume(t)
	// The agent does as it's told to with the operation, and is refused
	// without using up the approval.
	_, err = h.belt.Call(ctx, h.token, direct)
	refusedWith(t, err, extension.CodeCapabilityOnly)
	if out, err = h.belt.Call(ctx, h.token, helper); err != nil || out.Wait != nil || *h.deploys != 1 {
		t.Fatalf("the approved sign-in did not go through: %+v %v (runs %d)", out, err, *h.deploys)
	}
	if acts, err := h.actions.Actions(ctx, h.target(t)); err != nil || len(acts) != 0 {
		t.Fatalf("a second approval request opened: %+v %v", acts, err)
	}
	if out, err = h.belt.Call(ctx, h.token, helper); err != nil || out.Wait == nil || *h.deploys != 1 {
		t.Fatalf("an approval let a second sign-in through: %+v %v (runs %d)", out, err, *h.deploys)
	}
}

// A refusal, or no answer by the gate's timeout, refuses the call once with
// a code the caller can act on; the operation never runs.
func TestHumanGateRefusalAndTimeout(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	ctx := context.Background()
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	if _, err = h.answer(t, extension.LocalOperator, "refuse", "r1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.resume(t)
	_, err = h.deploy(t, `{"env":"prod"}`)
	refusedWith(t, err, hu.CodeApprovalRefused)
	var gr *extension.GateRefusal
	if !errors.As(err, &gr) || gr.Gate != hu.Type {
		t.Fatalf("the refusal does not name its gate: %v", err)
	}
	if !strings.Contains(err.Error(), "operator:local") {
		t.Fatalf("the refusal does not say who refused: %v", err)
	}
	// The refusal is the call's answer; authority stays for other calls.
	if _, err = h.belt.Call(ctx, h.token, extension.ToolCall{Operation: extension.ReadContext}); err != nil {
		t.Fatalf("a refusal released authority: %v", err)
	}

	// Asked again, and left unanswered past the gate's timeout.
	out, err = h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	h.f.Clock.Advance(3 * time.Hour)
	if err = h.scheduler.Wake(ctx, out.Wait.ID); err != nil {
		t.Fatal(err)
	}
	h.resume(t)
	_, err = h.deploy(t, `{"env":"prod"}`)
	refusedWith(t, err, hu.CodeApprovalTimedOut)
	if *h.deploys != 0 {
		t.Fatalf("a refused call ran %d times", *h.deploys)
	}
}

// A gate's requests say who may answer each and how it ended (issue #681):
// open while held, refused when refused, expired when nobody answered in
// time, and answered once approved. Each new hold is a new request, and the
// earlier ones are still reported.
func TestHumanGateRequestsSayHowEachEnded(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	ctx := context.Background()
	states := func() []extension.Request {
		t.Helper()
		rs, err := h.actions.Requests(ctx, h.target(t))
		if err != nil {
			t.Fatal(err)
		}
		return rs
	}
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	rs := states()
	if len(rs) != 1 || rs[0].State != extension.RequestOpen || rs[0].Action != hu.ActionAnswer || !strings.Contains(rs[0].Label, "fixture.deploy") || len(rs[0].Responders) == 0 {
		t.Fatalf("held: %+v", rs)
	}
	if _, err = h.answer(t, extension.LocalOperator, "refuse", "r1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.resume(t)
	_, err = h.deploy(t, `{"env":"prod"}`)
	refusedWith(t, err, hu.CodeApprovalRefused)
	if rs = states(); len(rs) != 1 || rs[0].State != extension.RequestRefused || rs[0].By != "operator:local" {
		t.Fatalf("refused: %+v", rs)
	}

	out, err = h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	h.f.Clock.Advance(3 * time.Hour)
	if rs = states(); len(rs) != 2 || rs[0].State != extension.RequestRefused || rs[1].State != extension.RequestExpired || rs[1].ID == rs[0].ID {
		t.Fatalf("timed out: %+v", rs)
	}
	if err = h.scheduler.Wake(ctx, out.Wait.ID); err != nil {
		t.Fatal(err)
	}
	h.resume(t)
	_, err = h.deploy(t, `{"env":"prod"}`)
	refusedWith(t, err, hu.CodeApprovalTimedOut)

	out, err = h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
		t.Fatal(err)
	}
	// Reported answered at once, before Sync settles the record.
	if rs = states(); len(rs) != 3 || rs[1].State != extension.RequestExpired || rs[2].State != extension.RequestAnswered || rs[2].By != "operator:local" {
		t.Fatalf("approved: %+v", rs)
	}
}

// A gate's request reads in a person's words (issue #762): what the call
// does in the operation's own sentence, else the gate's label, with the
// input's values filled in; the input's top-level values as named fields;
// approve and refuse with their tones, and a confirmation on the choice the
// gate names; and once settled, when.
func TestHumanGateRequestsAreWorded(t *testing.T) {
	for _, tc := range []struct {
		name, entry, wants string
		fields             []extension.WordingField
		confirm            string
	}{
		{"the operation's sentence", gated, "deploy to prod", []extension.WordingField{{Name: "Env", Value: "prod"}, {Name: "Version", Value: "1.2"}}, ""},
		{"the gate's label", `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.deploy"],"label":"Ship {version} to {env}","fields":{"version":"Release"},"confirm":"approve"}]}}`,
			"ship 1.2 to prod", []extension.WordingField{{Name: "Release", Value: "1.2"}}, hu.OptionApprove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHumanHarness(t, "persistent", tc.entry)
			out, err := h.deploy(t, `{"env":"prod","version":"1.2"}`)
			if err != nil {
				t.Fatal(err)
			}
			h.park(t, out)
			rs, err := h.actions.Requests(context.Background(), h.target(t))
			if err != nil || len(rs) != 1 || rs[0].Wording == nil {
				t.Fatalf("requests: %+v %v", rs, err)
			}
			w := rs[0].Wording
			if w.Wants != tc.wants || !slices.Equal(w.Fields, tc.fields) || w.Input != "" || !rs[0].SettledAt.IsZero() {
				t.Fatalf("wording: %+v", w)
			}
			approve, refuse := w.ChoiceWording(hu.OptionApprove), w.ChoiceWording(hu.OptionRefuse)
			if approve.Tone != extension.ToneAffirm || refuse.Tone != extension.ToneDanger || (approve.Confirm != "") != (tc.confirm == hu.OptionApprove) || refuse.Confirm != "" {
				t.Fatalf("choices: %+v %+v", approve, refuse)
			}
			if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
				t.Fatal(err)
			}
			if rs, _ = h.actions.Requests(context.Background(), h.target(t)); rs[0].State != extension.RequestAnswered || !rs[0].SettledAt.Equal(h.f.Clock.Now()) {
				t.Fatalf("settled: %+v", rs[0])
			}
		})
	}
}

// A gate with for_bindings holds a call only from a run on one of its
// bindings, read from the stored Execution (the harness runs on "fixture"):
// a gate for another binding lets the call through, and its responders
// can't answer for this one. Two gates that hold one call ask once, and
// either gate's responders may answer.
func TestHumanGateForBindings(t *testing.T) {
	alice, bob, carol := extension.Caller{Kind: "operator", ID: "alice"}, extension.Caller{Kind: "operator", ID: "bob"}, extension.Caller{Kind: "operator", ID: "carol"}
	t.Run("another binding passes", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.deploy"],"for_bindings":["trusted"],"responders":["operator:bob"]}]}}`)
		if out, err := h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
			t.Fatalf("a gate for another binding held the call: %+v %v", out, err)
		}
	})
	t.Run("its binding waits", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[`+
			`{"operations":["fixture.deploy"],"for_bindings":["fixture"],"responders":["operator:alice"]},`+
			`{"operations":["fixture.deploy"],"for_bindings":["trusted"],"responders":["operator:bob"]}]}}`)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil || out.Wait == nil || *h.deploys != 0 {
			t.Fatalf("the named binding's call was not held: %+v %v", out, err)
		}
		h.park(t, out)
		_, err = h.answer(t, bob, "approve", "bob")
		refusedWith(t, err, "not_allowed")
		if _, err = h.answer(t, alice, "approve", "alice"); err != nil {
			t.Fatal(err)
		}
		h.reconcile(t)
		h.reconcile(t)
		h.resume(t)
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
			t.Fatalf("the approved call did not run: %+v %v", out, err)
		}
	})
	t.Run("two gates ask once", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[`+
			`{"operations":["fixture.deploy"],"for_bindings":["fixture"],"responders":["operator:alice"]},`+
			`{"operations":["fixture.*"],"responders":["operator:carol"]}]}}`)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.park(t, out)
		if acts, err := h.actions.Actions(context.Background(), h.target(t)); err != nil || len(acts) != 1 {
			t.Fatalf("one call, asked %d times: %v", len(acts), err)
		}
		_, err = h.answer(t, bob, "approve", "bob")
		refusedWith(t, err, "not_allowed")
		if _, err = h.answer(t, carol, "approve", "carol"); err != nil {
			t.Fatalf("the second gate's responder could not answer: %v", err)
		}
	})
}

// Without a `human` entry, gates are off and every call passes.
func TestHumanGateNeedsAnEntry(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	h.configured = false
	if out, err := h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
		t.Fatalf("an unconfigured gate stopped the call: %+v %v", out, err)
	}
}

// An approval holds only for the gate's timeout after it was given: the
// same call made later asks again rather than riding an old approval.
func TestHumanGateApprovalExpires(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.f.Clock.Advance(3 * time.Hour) // the gate's timeout is 2h
	h.resume(t)
	if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait == nil || *h.deploys != 0 {
		t.Fatalf("a stale approval let the call through: %+v %v (runs %d)", out, err, *h.deploys)
	}
}

// A gate's responders can be people on another surface ("github:<login>"),
// which that surface's extension vouches for through Host.Act: only the
// listed login may answer, and the local operator no longer can.
func TestHumanGateAnsweredFromAnotherSurface(t *testing.T) {
	h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.deploy"],"responders":["github:octocat"]}]}}`)
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	_, err = h.answer(t, extension.LocalOperator, "approve", "local")
	refusedWith(t, err, "not_allowed")
	_, err = h.answer(t, extension.Caller{Kind: "github", ID: "mallory"}, "approve", "mallory")
	refusedWith(t, err, "not_allowed")
	_, err = h.answer(t, extension.Caller{Kind: "slack", ID: "octocat"}, "approve", "slack")
	refusedWith(t, err, "not_allowed")
	if _, err = h.answer(t, extension.Caller{Kind: "github", ID: "octocat"}, "approve", "octocat"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.resume(t)
	if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
		t.Fatalf("the approved call did not run: %+v %v", out, err)
	}
	answers := h.eventsOfType(t, hu.TypeAnswer)
	var p hu.AnswerPayload
	if len(answers) != 1 || json.Unmarshal(answers[0].Event.Data.Data, &p) != nil || p.Responder != "github:octocat" {
		t.Fatalf("answer trail: %+v", answers)
	}
}

// The action path returns a replay's first Event without asking the
// provider again: once the question is answered, the provider would refuse
// a second answer, but the same request (a retried GitHub comment) is the
// same answer, not a second one.
func TestActReplayReturnsTheFirstAnswer(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	ctx := context.Background()
	call := extension.ActionCall{Target: h.target(t), Action: hu.ActionAnswer, Input: "approve", Caller: extension.LocalOperator}
	first, added, msg, err := h.control.Act(ctx, "decisions", h.actions, call, "github:issue_comment/7")
	if err != nil || !added || msg == "" {
		t.Fatalf("act: %v %v %q", err, added, msg)
	}
	again, added, _, err := h.control.Act(ctx, "decisions", h.actions, call, "github:issue_comment/7")
	if err != nil || added || again.Event.ID != first.Event.ID {
		t.Fatalf("replay: %+v %v %v", again, added, err)
	}
	// A new request is a second answer, which the provider refuses.
	_, _, _, err = h.control.Act(ctx, "decisions", h.actions, call, "github:issue_comment/8")
	refusedWith(t, err, "not_outstanding")
	if old, ok, err := h.control.PriorAction(ctx, h.target(t).Scope.ID, h.target(t).Work.ID, "decisions", hu.ActionAnswer, "github:issue_comment/7"); err != nil || !ok || old.Event.ID != first.Event.ID {
		t.Fatalf("prior: %+v %v %v", old, ok, err)
	}
}

// escalating is a `human` entry whose gate escalates to github:octocat
// after an hour unanswered, and refuses an hour after that.
const escalating = `{"name":"decisions","type":"human","config":{"gates":[{"operations":["fixture.deploy"],"timeout":"1h","escalate":{"responders":["github:octocat"],"timeout":"1h"}}]}}`

// A gate that escalates doesn't refuse at its timeout: the caller stays
// parked, and the request widens to the escalation's responders, who can
// then approve it. Surfaces see the change in what is offered. Only when
// the escalation's timeout passes as well is the call refused.
func TestHumanGateEscalatesBeforeRefusing(t *testing.T) {
	h := newHumanHarness(t, "persistent", escalating)
	ctx := context.Background()
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	w, _ := waitState(t, h.toolbeltHarness, out.Wait.ID)
	before, err := h.actions.Actions(ctx, h.target(t))
	if err != nil || len(before) != 1 || strings.Contains(before[0].Label, "escalated") {
		t.Fatalf("offered before escalating: %+v %v", before, err)
	}
	// Not yet escalated: the escalation's responder can't answer.
	_, err = h.answer(t, extension.Caller{Kind: "github", ID: "octocat"}, "approve", "early")
	refusedWith(t, err, "not_allowed")

	h.f.Clock.Advance(90 * time.Minute)
	res, err := hu.Sync(ctx, h.f.Store, h.f.Clock.Now())
	if err != nil || len(res.Escalated) != 1 || res.Expired != 0 {
		t.Fatalf("sync: %+v %v", res, err)
	}
	if again, _ := hu.Sync(ctx, h.f.Store, h.f.Clock.Now()); len(again.Escalated) != 0 {
		t.Fatalf("escalated twice: %+v", again)
	}
	// The caller is still parked: its wait lasts through both timeouts.
	if w2, work := waitState(t, h.toolbeltHarness, out.Wait.ID); w2.State != domain.WaitActive || work.State != domain.WorkWaiting || w2.TimeoutTimerID != w.TimeoutTimerID {
		t.Fatalf("not still parked: %+v %v", w2, work.State)
	}
	acts, err := h.actions.Actions(ctx, h.target(t))
	if err != nil || len(acts) != 1 || !strings.Contains(acts[0].Label, "(escalated)") || !strings.Contains(acts[0].Detail, "now also goes to github:octocat") {
		t.Fatalf("escalation not offered: %+v %v", acts, err)
	}
	panels, _ := h.actions.Panels(ctx, h.target(t))
	if len(panels) != 1 || !strings.Contains(fmt.Sprint(panels[0].Sections), "github:octocat") {
		t.Fatalf("panel does not show who it escalated to: %+v", panels)
	}
	if _, err = h.answer(t, extension.Caller{Kind: "github", ID: "octocat"}, "approve", "octocat"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.resume(t)
	if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
		t.Fatalf("the escalated approval did not let the call through: %+v %v", out, err)
	}

	// Asked again and left unanswered through both timeouts: refused.
	if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait == nil {
		t.Fatalf("not parked: %+v %v", out, err)
	}
	h.park(t, out)
	h.f.Clock.Advance(150 * time.Minute)
	if err = h.scheduler.Wake(ctx, out.Wait.ID); err != nil {
		t.Fatal(err)
	}
	h.resume(t)
	_, err = h.deploy(t, `{"env":"prod"}`)
	refusedWith(t, err, hu.CodeApprovalTimedOut)
	if *h.deploys != 1 {
		t.Fatalf("a timed-out call ran: %d", *h.deploys)
	}
}

// The extension's own `asks` task leaves the escalation's trail: one
// human_gate_escalated telemetry event linked to the Work, its attempt,
// the request and who it went to, and nothing on a later pass.
func TestHumanGateEscalationIsCaptured(t *testing.T) {
	h := newHumanHarness(t, "persistent", escalating)
	ctx := context.Background()
	type captured struct {
		scope, name string
		props       map[string]any
	}
	var got []captured
	x := hu.New()
	if err := x.Start(ctx, inproc.Host{Store: h.f.Store, Now: h.f.Clock.Now, Capture: func(_ context.Context, scope, name string, _ time.Time, props map[string]any) error {
		got = append(got, captured{scope, name, props})
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	x.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "routing-scope", Type: hu.Type, Name: "decisions",
		Config: json.RawMessage(`{"gates":[{"operations":["fixture.deploy"],"timeout":"1h","escalate":{"responders":["github:octocat"],"timeout":"1h"}}]}`)}}})
	tasks := x.Tasks()
	if len(tasks) != 1 || tasks[0].Name != "asks" {
		t.Fatalf("tasks: %+v", tasks)
	}
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil {
		t.Fatal(err)
	}
	h.park(t, out)
	if err = tasks[0].Run(ctx); err != nil || len(got) != 0 {
		t.Fatalf("captured before escalating: %+v %v", got, err)
	}
	h.f.Clock.Advance(90 * time.Minute)
	if err = tasks[0].Run(ctx); err != nil || len(got) != 1 {
		t.Fatalf("escalation not captured once: %+v %v", got, err)
	}
	c := got[0]
	if c.scope != "routing-scope" || c.name != hu.EventGateEscalated || c.props["work_id"] != "work/item" || c.props["execution_id"] != string(h.attempt.Lease.ExecutionID) ||
		c.props["ask_id"] == "" || c.props["operation"] != "fixture.deploy" || fmt.Sprint(c.props["escalated_to"]) != "[github:octocat]" {
		t.Fatalf("captured: %+v", c)
	}
	if err = tasks[0].Run(ctx); err != nil || len(got) != 1 {
		t.Fatalf("captured again on a later pass: %+v %v", got, err)
	}
}

// startGated is a `human` entry whose gate holds fixture.* Work before it
// first starts, for github:octocat to approve within an hour.
const startGated = `{"name":"decisions","type":"human","config":{"gates":[{"kinds":["fixture.*"],"responders":["github:octocat"],"timeout":"1h"}]}}`

// settleStarts runs the asks task's settlement against the harness's
// control, as the human registration.
func (h *humanHarness) settleStarts(t *testing.T) int {
	t.Helper()
	ctx := context.Background()
	if _, err := hu.Sync(ctx, h.f.Store, h.f.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	n, err := hu.SettleStarts(ctx, h.f.Store, h.f.Clock.Now(), func(ctx context.Context, work domain.ID, admit bool, reason, key string) (domain.ID, error) {
		return h.control.SettleGateHold(ctx, hu.Type, work, admit, reason, key)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *humanHarness) work(t *testing.T) domain.Work {
	t.Helper()
	var w domain.Work
	routingRead(t, h.f, func(tx storage.Tx) error {
		var err error
		w, err = tx.Work("work/item")
		return err
	})
	return w
}

// Work of a kind a gate names doesn't start until a responder approves it:
// the first start holds it and records an approval request on it, offered
// with what would start; only a listed responder can approve; once
// approved, it starts exactly once without being asked again.
func TestHumanGateHoldsAStartUntilApproved(t *testing.T) {
	h := newHumanHarness(t, "persistent", startGated)
	ctx := context.Background()
	if h.attempt.Lease.ExecutionID != "" {
		t.Fatal("gated Work started before approval")
	}
	var hold runtime.Hold
	routingRead(t, h.f, func(tx storage.Tx) error {
		var held bool
		var err error
		hold, held, err = runtime.HoldInTx(tx, "work/item")
		if !held {
			t.Fatal("gated Work not held")
		}
		return err
	})
	if hold.Kind != runtime.HoldKindGate || hold.Holder != hu.Type || !strings.Contains(hold.Reason, "approval before the fixture.work Work starts") {
		t.Fatalf("hold: %+v", hold)
	}
	acts, err := h.actions.Actions(ctx, h.target(t))
	if err != nil || len(acts) != 1 || strings.Join(acts[0].Choices, ",") != "approve,refuse" || !strings.Contains(acts[0].Label, "the fixture.work Work") ||
		!strings.Contains(acts[0].Detail, "Allow the fixture.work Work to start?") || !strings.Contains(acts[0].Detail, "Work: work/item") {
		t.Fatalf("start approval not offered: %+v %v", acts, err)
	}
	panels, err := h.actions.Panels(ctx, h.target(t))
	if err != nil || len(panels) != 1 || panels[0].Title != "Approval needed" {
		t.Fatalf("panel: %+v %v", panels, err)
	}
	// Nothing to settle while it is unanswered, and it stays held.
	if n := h.settleStarts(t); n != 0 {
		t.Fatalf("settled %d before an answer", n)
	}
	if _, err = h.scheduler.Start(ctx, "work/item"); !errors.Is(err, runtime.ErrNotEligible) {
		t.Fatalf("held Work started: %v", err)
	}
	_, err = h.answer(t, extension.LocalOperator, "approve", "local")
	refusedWith(t, err, "not_allowed")
	if _, err = h.answer(t, extension.Caller{Kind: "github", ID: "octocat"}, "approve", "octocat"); err != nil {
		t.Fatal(err)
	}
	if n := h.settleStarts(t); n != 1 {
		t.Fatalf("settled %d", n)
	}
	if n := h.settleStarts(t); n != 0 {
		t.Fatalf("settled again: %d", n)
	}
	if h.attempt, err = h.scheduler.Start(ctx, "work/item"); err != nil {
		t.Fatalf("approved Work did not start: %v", err)
	}
	if _, err = h.belt.Call(ctx, h.token, extension.ToolCall{Operation: extension.ReadContext}); err != nil {
		t.Fatalf("the approved attempt has no toolbelt: %v", err)
	}
	if got := h.eventsOfType(t, "core.gate.released"); len(got) != 1 || !strings.Contains(string(got[0].Event.Data.Data), "github:octocat approved the start") {
		t.Fatalf("release trail: %+v", got)
	}
}

// A refusal, or no answer by the gate's timeout, cancels the held Work.
func TestHumanGateRefusedOrUnansweredStartCancels(t *testing.T) {
	for name, act := range map[string]func(h *humanHarness){
		"refused": func(h *humanHarness) {
			if _, err := h.answer(t, extension.Caller{Kind: "github", ID: "octocat"}, "refuse", "no"); err != nil {
				t.Fatal(err)
			}
		},
		"timed out": func(h *humanHarness) { h.f.Clock.Advance(2 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHumanHarness(t, "persistent", startGated)
			act(h)
			if n := h.settleStarts(t); n != 1 {
				t.Fatalf("settled %d", n)
			}
			if w := h.work(t); w.State != domain.WorkCancelled {
				t.Fatalf("Work %s, want cancelled", w.State)
			}
			if got := h.eventsOfType(t, "core.gate.refused"); len(got) != 1 {
				t.Fatalf("refusal trail: %+v", got)
			}
		})
	}
}

// Work the scope's gates don't name starts without asking anyone: the
// negative control for the kind gate.
func TestHumanStartGateSkipsOtherKinds(t *testing.T) {
	h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":{"gates":[{"kinds":["deploy.*"]},{"operations":["fixture.deploy"]}]}}`)
	if h.attempt.Lease.ExecutionID == "" {
		t.Fatal("ungated Work was held")
	}
}

// With valid_for, an approval is a grant: once the approved call goes
// through, the same call from the same Work passes without asking until
// the grant ends, counted from that call. Another input, another Work and
// an expired grant are each held again (the negative controls); without
// valid_for the same harness asks again on the second call (see
// TestHumanGateApprovesTheSameCallOnce).
func TestHumanGateGrant(t *testing.T) {
	cfg := `{"gates":[{"operations":["fixture.deploy"],"timeout":"2h","valid_for":"15m"}]}`
	h := newHumanHarness(t, "persistent", `{"name":"decisions","type":"human","config":`+cfg+`}`)
	ctx := context.Background()
	out, err := h.deploy(t, `{"env":"prod"}`)
	if err != nil || out.Wait == nil {
		t.Fatalf("the first call was not held: %+v %v", out, err)
	}
	h.park(t, out)
	if _, err = h.answer(t, extension.LocalOperator, "approve", "a1"); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.f.Clock.Advance(10 * time.Minute)
	h.resume(t)
	// Time passes in a live run: the attempt renews its lease as it goes.
	pass := func(d time.Duration) {
		t.Helper()
		for step := conformance.RuntimeLease / 2; d > 0; d -= step {
			h.f.Clock.Advance(min(step, d))
			if err := h.scheduler.Renew(ctx, h.attempt.Lease); err != nil {
				t.Fatalf("renew: %v", err)
			}
		}
	}
	for i, at := range []time.Duration{0, 14 * time.Minute} {
		pass(at)
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != i+1 {
			t.Fatalf("call %d within the grant: %+v %v (runs %d)", i+1, out, err, *h.deploys)
		}
	}
	// Another input asks for itself (and parks this attempt).
	if out, err = h.deploy(t, `{"env":"staging"}`); err != nil || out.Wait == nil || *h.deploys != 2 {
		t.Fatalf("another input rode the grant: %+v %v", out, err)
	}

	// The gate itself, for calls the parked attempt can't make: another
	// Work of the scope, and the same Work once the grant has ended.
	scope := h.work(t).ScopeID
	if err = h.f.Store.Transact(ctx, storage.Guard{Now: h.f.Clock.Now()}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "work/other", Kind: "fixture.task", ScopeID: scope, State: domain.WorkReady, Context: domain.Payload{Schema: "fixture.v1", Data: json.RawMessage(`{}`)}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	c, err := hu.ParseConfig(json.RawMessage(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var used []hu.Grant
	tools, err := hu.NewTools(hu.Options{Store: h.f.Store, Now: h.f.Clock.Now, Entries: func(domain.ID) hu.Entries { return hu.Entries{{Name: "decisions", Config: c}} },
		Granted: func(_ context.Context, _ extension.Authority, g hu.Grant) { used = append(used, g) }})
	if err != nil {
		t.Fatal(err)
	}
	held := func(work domain.ID) bool {
		t.Helper()
		plan, err := tools.Gate(ctx, extension.Authority{ScopeID: scope, WorkID: work, ExecutionID: "x"},
			extension.GateCall{Operation: "fixture.deploy", Owner: "fixture", Input: domain.Payload{Schema: "fixture.deploy.v1", Data: json.RawMessage(`{"env":"prod"}`)}})
		if err != nil {
			t.Fatalf("gate: %v", err)
		}
		return plan != nil
	}
	if held("work/item") || len(used) != 1 || used[0].Ask == "" || used[0].Responder != "operator:local" {
		t.Fatalf("control: the grant no longer holds (%+v)", used)
	}
	if !held("work/other") {
		t.Fatal("another Work rode the grant")
	}
	h.f.Clock.Advance(2 * time.Minute)
	if !held("work/item") {
		t.Fatal("an expired grant let the call through")
	}
}

// conflicting is a store whose next n transactions abort as one that
// loses a race with a concurrent writer (the extension's own sync settling
// the same ask) does over the protocol: nothing is applied, and the abort
// is storage.ErrTransient.
type conflicting struct {
	storage.Store
	n int
}

func (c *conflicting) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if c.n > 0 {
		c.n--
		return storage.ErrTransient
	}
	return c.Store.Transact(ctx, g, fn)
}

// A gate whose transaction loses a race with a concurrent write runs again
// under the host's storage.Retry rather than refusing the call as
// gate_failed; one that keeps losing still fails closed.
func TestHumanGateRetriesAConflict(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	ctx := context.Background()
	c, err := hu.ParseConfig(json.RawMessage(`{"gates":[{"operations":["fixture.deploy"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	store := &conflicting{Store: h.f.Store, n: 2}
	tools, err := hu.NewTools(hu.Options{Store: storage.Retry(store, storage.RetryPolicy{Attempts: 5}), Now: h.f.Clock.Now, Entries: func(domain.ID) hu.Entries { return hu.Entries{{Name: "decisions", Config: c}} }})
	if err != nil {
		t.Fatal(err)
	}
	call := extension.GateCall{Operation: "fixture.deploy", Owner: "fixture", Input: domain.Payload{Schema: "fixture.deploy.v1", Data: json.RawMessage(`{"env":"prod"}`)}}
	a := extension.Authority{ScopeID: h.work(t).ScopeID, WorkID: "work/item", ExecutionID: "x"}
	if plan, err := tools.Gate(ctx, a, call); err != nil || plan == nil {
		t.Fatalf("a gate that lost two races: %+v %v", plan, err)
	}
	store.n = 100
	if _, err := tools.Gate(ctx, a, call); !errors.Is(err, storage.ErrTransient) {
		t.Fatalf("control: a gate that never wins: %v", err)
	}
}

// A gated call whose input repeats a key, under any case and at any depth,
// is refused before anyone is asked, and an approval of the same call with
// one of its values doesn't let it through.
func TestHumanGateRefusesRepeatedKeys(t *testing.T) {
	h := newHumanHarness(t, "persistent", gated)
	for _, in := range []string{`{"env":"staging","Env":"prod"}`, `{"env":"staging","env":"prod"}`, `{"env":"staging","with":[{"a":1,"A":2}]}`} {
		_, err := h.deploy(t, in)
		refusedWith(t, err, "ambiguous_input")
	}
	if acts, err := h.actions.Actions(context.Background(), h.target(t)); err != nil || len(acts) != 0 || *h.deploys != 0 {
		t.Fatalf("asked, or ran: %+v %v (runs %d)", acts, err, *h.deploys)
	}
}

// inherited and own are a parent scope's `human` entry and the one a child
// scope adds, as the child has them: both hold fixture.deploy, for different
// people, and own alone holds fixture.read.
const (
	inherited = `{"name":"decisions","type":"human","config":{"responders":["operator:boss"],"gates":[{"operations":["fixture.deploy"]}]}}`
	own       = `{"name":"team","type":"human","config":{"responders":["operator:dev"],"gates":[{"operations":["fixture.*"],"timeout":"2h"}]}}`
)

var boss, dev = extension.Caller{Kind: "operator", ID: "boss"}, extension.Caller{Kind: "operator", ID: "dev"}

// approved answers the open request as who and resumes the caller.
func (h *humanHarness) approved(t *testing.T, out extension.ToolResult, who extension.Caller, key string) {
	t.Helper()
	h.park(t, out)
	if _, err := h.answer(t, who, "approve", key); err != nil {
		t.Fatalf("%s approves: %v", who.ID, err)
	}
	h.reconcile(t)
	h.reconcile(t)
	h.resume(t)
}

// Every entry's gates hold, each for its own responders. An operation only
// the second entry names waits for that entry's default responders. One both
// name needs both approvals: the second entry's people can't approve what the
// first keeps for its own, and once both are in, the call goes through once.
func TestHumanGatesOfEveryEntryHold(t *testing.T) {
	t.Run("the second entry's gate", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", inherited, own)
		read := func() (extension.ToolResult, error) {
			return h.belt.Call(context.Background(), h.token, extension.ToolCall{Operation: "fixture.read", Input: domain.Payload{Schema: "fixture.read.v1", Data: json.RawMessage(`{}`)}})
		}
		out, err := read()
		if err != nil || out.Wait == nil {
			t.Fatalf("the second entry's gate didn't hold: %+v %v", out, err)
		}
		h.park(t, out)
		_, err = h.answer(t, boss, "approve", "boss")
		refusedWith(t, err, "not_allowed")
		if _, err = h.answer(t, dev, "approve", "dev"); err != nil {
			t.Fatal(err)
		}
		h.reconcile(t)
		h.reconcile(t)
		h.resume(t)
		if out, err = read(); err != nil || out.Wait != nil {
			t.Fatalf("the approved call was held: %+v %v", out, err)
		}
	})
	t.Run("both entries' gates", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", inherited, own)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.park(t, out)
		_, err = h.answer(t, dev, "approve", "dev-early")
		refusedWith(t, err, "not_allowed")
		if _, err = h.answer(t, boss, "approve", "boss"); err != nil {
			t.Fatal(err)
		}
		h.reconcile(t)
		h.reconcile(t)
		h.resume(t)
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait == nil || *h.deploys != 0 || !strings.Contains(string(out.Output.Data), "needs another approval as well") {
			t.Fatalf("one entry's approval let the call through: %+v %v (runs %d)", out, err, *h.deploys)
		}
		h.approved(t, out, dev, "dev")
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
			t.Fatalf("the call both approved didn't run: %+v %v", out, err)
		}
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait == nil || *h.deploys != 1 {
			t.Fatalf("the approvals let a second call through: %+v %v", out, err)
		}
	})
	t.Run("the second refuses", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", inherited, own)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.approved(t, out, boss, "boss")
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil {
			t.Fatal(err)
		}
		h.park(t, out)
		if _, err = h.answer(t, dev, "refuse", "dev"); err != nil {
			t.Fatal(err)
		}
		h.reconcile(t)
		h.reconcile(t)
		h.resume(t)
		_, err = h.deploy(t, `{"env":"prod"}`)
		refusedWith(t, err, hu.CodeApprovalRefused)
		// The refusal took the first approval with it.
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil {
			t.Fatal(err)
		}
		h.park(t, out)
		_, err = h.answer(t, dev, "approve", "dev-again")
		refusedWith(t, err, "not_allowed")
		if *h.deploys != 0 {
			t.Fatal("a refused call ran")
		}
	})
	t.Run("one person both entries name", func(t *testing.T) {
		both := strings.Replace(own, `["operator:dev"]`, `["operator:dev","operator:boss"]`, 1)
		h := newHumanHarness(t, "persistent", inherited, both)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.approved(t, out, boss, "boss")
		if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != 1 {
			t.Fatalf("one person was asked twice: %+v %v", out, err)
		}
	})
	// A grant satisfies its own entry only: the other still asks each time.
	t.Run("one entry's grant", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", strings.Replace(inherited, `["fixture.deploy"]`, `["fixture.deploy"],"valid_for":"1h"`, 1), own)
		out, err := h.deploy(t, `{"env":"prod"}`)
		if err != nil {
			t.Fatal(err)
		}
		h.approved(t, out, boss, "boss")
		for run := 1; run <= 2; run++ {
			if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait == nil || *h.deploys != run-1 {
				t.Fatalf("run %d without the second entry's approval: %+v %v (runs %d)", run, out, err, *h.deploys)
			}
			h.approved(t, out, dev, fmt.Sprint("dev-", run))
			if out, err = h.deploy(t, `{"env":"prod"}`); err != nil || out.Wait != nil || *h.deploys != run {
				t.Fatalf("run %d: %+v %v (runs %d)", run, out, err, *h.deploys)
			}
		}
	})
}

// A question goes to the first entry's responders, whatever gates a later
// entry adds.
func TestHumanAskGoesToTheFirstEntry(t *testing.T) {
	h := newHumanHarness(t, "persistent", inherited, own)
	h.ask(t, `{"question":"Ship it?"}`)
	_, err := h.answer(t, dev, "yes", "dev")
	refusedWith(t, err, "not_allowed")
	if _, err = h.answer(t, boss, "yes", "boss"); err != nil {
		t.Fatal(err)
	}
}

// A start several entries hold waits for each one's approval, asked for one
// after another with its own timeout from then; a refusal at any of them
// cancels it, and a person both let approve is asked once.
func TestHumanStartGatesOfEveryEntryHold(t *testing.T) {
	start := func(name, who string) string {
		return `{"name":"` + name + `","type":"human","config":{"responders":[` + who + `],"gates":[{"kinds":["fixture.*"],"timeout":"1h"}]}}`
	}
	first, second := start("decisions", `"operator:boss"`), start("team", `"operator:dev"`)
	started := func(t *testing.T, h *humanHarness) bool {
		t.Helper()
		_, err := h.scheduler.Start(context.Background(), "work/item")
		if err != nil && !errors.Is(err, runtime.ErrNotEligible) {
			t.Fatal(err)
		}
		return err == nil
	}
	answer := func(t *testing.T, h *humanHarness, who extension.Caller, what string) {
		t.Helper()
		if _, err := h.answer(t, who, what, who.ID); err != nil {
			t.Fatalf("%s: %v", who.ID, err)
		}
		if n := h.settleStarts(t); n != 1 {
			t.Fatalf("settled %d", n)
		}
	}
	t.Run("both approve", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", first, second)
		_, err := h.answer(t, dev, "approve", "early")
		refusedWith(t, err, "not_allowed")
		h.f.Clock.Advance(50 * time.Minute)
		answer(t, h, boss, "approve")
		if started(t, h) {
			t.Fatal("one entry's approval started the Work")
		}
		h.f.Clock.Advance(50 * time.Minute) // past the first request's hour
		answer(t, h, dev, "approve")
		if !started(t, h) {
			t.Fatal("the Work both approved didn't start")
		}
	})
	t.Run("the second refuses", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", first, second)
		answer(t, h, boss, "approve")
		answer(t, h, dev, "refuse")
		if w := h.work(t); w.State != domain.WorkCancelled {
			t.Fatalf("Work %s, want cancelled", w.State)
		}
	})
	t.Run("one person both entries name", func(t *testing.T) {
		h := newHumanHarness(t, "persistent", first, start("team", `"operator"`))
		answer(t, h, boss, "approve")
		if !started(t, h) {
			t.Fatal("one person was asked twice")
		}
	})
}
