package runtime_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// peopleFixture is a scheduler over budgets whose every turn costs 2 usd. Work is
// asked for by whoever its ID begins with: "alice-1" by fixture:Alice, "ALICE-1"
// by fixture:ALICE, and "nobody-1" by nobody.
func peopleFixture(t *testing.T, budgets []runtime.Budget) (f conformanceFixture, s *runtime.Scheduler, work func(string) domain.ID, turn func(domain.ID) error) {
	t.Helper()
	asked := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := routingDecision(in)
		id, _, _ := strings.Cut(in.Event.Event.CorrelationKey.ExternalID, "-")
		if id != "nobody" {
			d.RequestedBy = extension.Person("fixture", strings.ToUpper(id[:1])+id[1:])
			d.Display = &domain.WorkDisplay{Title: "A task", Requester: "Dr " + id}
		}
		return d, err
	})
	f, e := schedulerFixture(t, "reopen", routingOptions(asked, "queue"))
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		cost := 2.0
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Cost: &cost, Currency: "USD"}}}, nil
	}
	o := schedulerDefaultOptions(f, e)
	o.Budgets = budgets
	s = newTestScheduler(t, f, o)
	ctx := context.Background()
	turn = func(id domain.ID) error {
		t.Helper()
		x, err := s.Start(ctx, id)
		if err != nil {
			return err
		}
		if err = s.Observe(ctx, x); err != nil {
			t.Fatal(err)
		}
		return s.SettleBudgets(ctx)
	}
	return f, s, func(id string) domain.ID { return seedSchedulerWork(t, f, id) }, turn
}

// personBudgets is what budgets on each person count, of person when it isn't "".
func personBudgets(t *testing.T, s *runtime.Scheduler, person string) string {
	t.Helper()
	budgets, err := s.Budgets(context.Background(), everyScope, person)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range budgets {
		for _, c := range b.Counts {
			out = append(out, c.Person+" ("+c.Name+") "+runtime.Budget{Max: c.Used, Unit: "of", Per: runtime.BudgetPerPerson, Period: b.Period}.Describe()+" "+runtime.Budget{Max: b.Max}.Describe()[:2])
		}
	}
	return strings.Join(out, "; ")
}

func budgetHoldOf(t *testing.T, f conformanceFixture, work domain.ID) (h runtime.Hold, held bool) {
	t.Helper()
	routingRead(t, f, func(tx storage.Tx) (err error) { h, held, err = runtime.HoldInTx(tx, work); return })
	return h, held
}

// TestBudgetOnEachPerson (#1933): what one person asked for is held once their own
// budget is used up, whichever of their Work used it, and the reason says whose
// and which. Nobody else's Work is, nor any that nobody asked for, which counts
// against no person.
func TestBudgetOnEachPerson(t *testing.T) {
	f, s, work, turn := peopleFixture(t, []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerPerson, Period: "month", Max: 3}})
	f.Clock.Advance(time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC).Sub(f.Clock.Now()))
	for _, id := range []string{"alice-1", "alice-2", "nobody-1", "nobody-2", "nobody-3", "bob-1"} {
		if err := turn(work(id)); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	// The same person, whatever the case their name is written in.
	third := work("ALICE-3")
	if err := turn(third); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("Alice's third turn: %v", err)
	}
	h, held := budgetHoldOf(t, f, third)
	if !held || h.Kind != runtime.HoldKindBudget || !strings.Contains(h.Reason, "4 usd used by fixture:ALICE of 3 usd per person per month") {
		t.Fatalf("held %v with %q", held, h.Reason)
	}
	if h.Person == nil || h.Person.Limit != "3 usd per month" || h.Person.ResetsAt == nil || !h.Person.ResetsAt.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("what its person is told: %+v", h.Person)
	}
	for _, id := range []string{"bob-2", "nobody-4"} {
		if err := turn(work(id)); err != nil {
			t.Fatalf("%s, once Alice's is used up: %v", id, err)
		}
	}
	if got := personBudgets(t, s, ""); got != "fixture:Alice (Dr alice) 4 of per person per month 3 ; fixture:Bob (Dr bob) 4 of per person per month 3 " {
		t.Fatalf("the counts: %s", got)
	}
	if got := personBudgets(t, s, "FIXTURE:bob"); got != "fixture:Bob (Dr bob) 4 of per person per month 3 " {
		t.Fatalf("Bob's alone: %s", got)
	}
	if got := personBudgets(t, s, "fixture:eve"); got != "fixture:eve () 0 of per person per month 3 " {
		t.Fatalf("somebody who has asked for nothing: %s", got)
	}
	// A new month counts from nothing, and forgets who the last one counted.
	f.Clock.Advance(24 * time.Hour)
	if err := turn(work("bob-3")); err != nil {
		t.Fatalf("Bob, in February: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		rows, err := tx.List("core.budget.people", "")
		if err != nil || len(rows) != 1 || !strings.Contains(string(rows[0].Value), "fixture:Bob") {
			t.Fatalf("whom it still names: %+v, %v", rows, err)
		}
		return nil
	})
	// The notice is no Work's, so it doesn't say who.
	for typ, notices := range budgetEvents(t, func(fn func(storage.Tx) error) { routingRead(t, f, fn) }) {
		for _, n := range notices {
			if typ != "core.budget.held" && strings.Contains(strings.ToLower(n.Budget), "alice") {
				t.Fatalf("%s names the person: %+v", typ, n)
			}
		}
	}
}

// One person's own budget stands in for the one on each person, higher or lower,
// and is nobody else's.
func TestBudgetOfOnePerson(t *testing.T) {
	_, s, work, turn := peopleFixture(t, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerPerson, Max: 3},
		{Unit: "usd", Per: runtime.BudgetPerPerson, Person: "fixture:alice", Max: 5},
		{Unit: "usd", Per: runtime.BudgetPerPerson, Person: "fixture:bob", Max: 1},
	})
	for _, c := range []struct {
		who   string
		turns int
	}{{"alice", 3}, {"bob", 1}, {"carol", 2}} {
		for n := range c.turns {
			if err := turn(work(c.who + "-" + string(rune('a'+n)))); err != nil {
				t.Fatalf("%s's turn %d: %v", c.who, n+1, err)
			}
		}
		if err := turn(work(c.who + "-z")); !errors.Is(err, runtime.ErrBudgetHeld) {
			t.Fatalf("%s's turn %d: %v", c.who, c.turns+1, err)
		}
	}
	if got := personBudgets(t, s, ""); got != "fixture:Carol (Dr carol) 4 of per person 3 ; fixture:Alice (Dr alice) 6 of per person 5 ; fixture:Bob (Dr bob) 2 of per person 1 " {
		t.Fatalf("the counts: %s", got)
	}
	if got := personBudgets(t, s, "fixture:alice"); got != "fixture:Alice (Dr alice) 6 of per person 5 " {
		t.Fatalf("Alice's alone: %s", got)
	}
}

// A budget on each person in one scope counts what they ask for there alone.
func TestBudgetOnEachPersonInOneScope(t *testing.T) {
	_, s, work, turn := peopleFixture(t, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerPerson, ScopeID: "other-scope", Max: 1},
		{Unit: "usd", Per: runtime.BudgetPerPerson, Max: 100},
	})
	for _, id := range []string{"alice-1", "alice-2"} {
		if err := turn(work(id)); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if got := personBudgets(t, s, ""); got != "fixture:Alice (Dr alice) 4 of per person 10" {
		t.Fatalf("the counts: %s", got)
	}
}

// What an agent hands on is asked for by whoever asked for its own Work, so a
// person's budget holds that too.
func TestHandedOnWorkIsItsPersonsToo(t *testing.T) {
	ctx := context.Background()
	db, _, clock, _ := causalFixture(t, runtime.CausalLimits{})
	router, err := runtime.NewRouter(db, clock.Now, runtime.RouterOptions{Generation: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "parent", Kind: "fixture.work", ScopeID: "scope_a", RequestedBy: "fixture:alice", State: domain.WorkReady}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	child, err := router.CreateChild(ctx, linkedClaim(t, db, clock.Now(), "parent", "root"), runtime.ChildRequest{ID: "child", Kind: "fixture.work", EventID: "child-event"})
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := router.CreateChild(ctx, linkedClaim(t, db, clock.Now(), child.ID, "child-event"), runtime.ChildRequest{ID: "grandchild", Kind: "fixture.work", EventID: "grandchild-event"})
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{child.RequestedBy, grandchild.RequestedBy}; !slices.Equal(got, []string{"fixture:alice", "fixture:alice"}) {
		t.Fatalf("asked for by %q", got)
	}
}

// Work somebody starts through the host is theirs, by the name their credential
// has, and a route can't name somebody by anything but kind:id.
func TestWhoAskedForWork(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := routingDecision(in)
		d.RequestedBy = "Alice"
		return d, err
	}), "queue"))
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, e))
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	for actor, want := range map[string]string{"operator:alice": "operator:alice", "": ""} {
		w, _, err := control.CreateWork(runtime.WithActor(context.Background(), actor), runtime.ManualWork{ScopeID: "routing-scope", Kind: "fixture.work", Binding: "fixture", DeliveryID: "by-" + actor})
		if err != nil || w.RequestedBy != want {
			t.Fatalf("%q started Work asked for by %q (%v)", actor, w.RequestedBy, err)
		}
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "nameless"}
	requireAccept(t, f, "nameless", &key)
	if err := f.Driver.Route("nameless"); err == nil || !strings.Contains(err.Error(), "requested_by") {
		t.Fatalf("a person with no kind: %v", err)
	}
}

// Erasing Work takes who asked for it out of the budgets on each person too, with
// a period or without. What they used still counts, nobody else is forgotten, and
// they are named again once they use something more.
func TestErasingWorkForgetsWhoItsBudgetCounted(t *testing.T) {
	f, s, work, turn := peopleFixture(t, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerPerson, Max: 9},
		{Unit: "usd", Per: runtime.BudgetPerPerson, Period: "month", Max: 9},
	})
	ctx := context.Background()
	named := func() string {
		t.Helper()
		var out []string
		routingRead(t, f, func(tx storage.Tx) error {
			out = nil // A read can run again; each run lists them afresh.
			rows, err := tx.List("core.budget.people", "")
			for _, row := range rows {
				out = append(out, string(row.Value))
			}
			return err
		})
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	const alice, bob = `{"person":"fixture:Alice","name":"Dr alice"}`, `{"person":"fixture:Bob","name":"Dr bob"}`
	first := work("alice-1")
	for _, id := range []domain.ID{first, work("bob-1")} {
		if err := turn(id); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := named(), strings.Join([]string{alice, alice, bob, bob}, " "); got != want {
		t.Fatalf("counted %s, want %s", got, want)
	}
	if _, err := s.RequestErasure(ctx, first, "operator:eve", true, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := named(), bob+" "+bob; got != want {
		t.Errorf("after the erasure it names %s, want %s", got, want)
	}
	if got := personBudgets(t, s, "fixture:alice"); strings.Count(got, "fixture:alice () 2 of") != 2 {
		t.Errorf("what she used no longer counts: %s", got)
	}
	if err := turn(work("alice-2")); err != nil {
		t.Fatal(err)
	}
	if got := personBudgets(t, s, ""); strings.Count(got, "fixture:Alice (Dr alice) 4 of") != 2 || strings.Count(got, "fixture:Bob (Dr bob) 2 of") != 2 {
		t.Errorf("once she used something more: %s", got)
	}
}
