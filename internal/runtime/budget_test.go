package runtime_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// budgetEvents lists the core.budget.* Events accepted so far, by type.
func budgetEvents(t *testing.T, read func(func(storage.Tx) error)) map[string][]runtime.BudgetNotice {
	t.Helper()
	var out map[string][]runtime.BudgetNotice
	read(func(tx storage.Tx) error {
		out = map[string][]runtime.BudgetNotice{}
		events, err := tx.Events(0, 0)
		for _, a := range events {
			if !strings.HasPrefix(a.Event.Type, "core.budget.") {
				continue
			}
			var n runtime.BudgetNotice
			_ = json.Unmarshal(a.Event.Data.Data, &n)
			out[a.Event.Type] = append(out[a.Event.Type], n)
		}
		return err
	})
	return out
}

// TestProductionSchedulerBudgets: an executor's reported cost is charged to
// the Work's budget; crossing the warning threshold and the limit accept
// routable notices; the next start is refused and the Work held with the
// reason; releasing the hold lets exactly one more turn start.
func TestProductionSchedulerBudgets(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "budget")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "budget"}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		cost := 0.6
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Cost: &cost, Currency: "USD"}}}, nil
	}
	o := schedulerDefaultOptions(f, e)
	o.Budgets = []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerWork, Max: 1, WarnAt: 0.5},
		{Unit: "attempts", Per: runtime.BudgetPerWork, Max: 10},
	}
	s := newTestScheduler(t, f, o)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	read := func(fn func(storage.Tx) error) { routingRead(t, f, fn) }
	ctx := context.Background()
	turn := func(next string) error {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			return err
		}
		// Queue the next input while the turn runs, so the Work stays ready.
		if next != "" {
			requireAccept(t, f, next, &key)
			requireRoute(t, f.Driver, domain.ID(next))
		}
		return s.Observe(ctx, a)
	}
	if err := turn("budget-2"); err != nil {
		t.Fatal(err)
	}
	if err := turn("budget-3"); err != nil {
		t.Fatalf("a turn under budget was refused: %v", err)
	}
	if got := budgetEvents(t, read)["core.budget.warning"]; len(got) != 1 || got[0].Unit != "usd" || got[0].WorkID != work {
		t.Fatalf("crossing the warning threshold accepted %+v", got)
	}
	if err := turn(""); !errors.Is(err, runtime.ErrBudgetHeld) || !errors.Is(err, runtime.ErrNotEligible) {
		t.Fatalf("a start over budget was not refused: %v", err)
	}
	if got := budgetEvents(t, read)["core.budget.exceeded"]; len(got) != 1 || got[0].Used < 1.2-1e-9 || got[0].Max != 1 {
		t.Fatalf("crossing the limit accepted %+v", got)
	}
	var w domain.Work
	read(func(tx storage.Tx) error {
		h, held, err := runtime.HoldInTx(tx, work)
		if err != nil {
			return err
		}
		if !held || h.Kind != runtime.HoldKindBudget || !strings.Contains(h.Reason, "1.2 usd used of 1 usd per Work") {
			t.Fatalf("over-budget Work not held with the reason: %v %+v", held, h)
		}
		w, err = tx.Work(work)
		return err
	})
	if got := budgetsUsed(t, s, everyScope); got != "usd per work: work/budget 1.2 | attempts per work: work/budget 2" {
		t.Fatalf("the budgets: %s", got)
	}
	if _, err := control.ReleaseWork(ctx, work, w.Revision, "one more", "budget-release"); err != nil {
		t.Fatal(err)
	}
	// The release lets one turn past the limit; the one after is held again.
	if err := turn("budget-4"); err != nil {
		t.Fatalf("a released Work did not start: %v", err)
	}
	if err := turn(""); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("the turn after a released one was not checked again: %v", err)
	}
}

// TestProductionSchedulerBudgetsOffByDefault is the negative control: with
// no budgets the same usage never holds the Work.
func TestProductionSchedulerBudgetsOffByDefault(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "unbudgeted")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "unbudgeted"}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Units: map[string]float64{"minutes": 100}}}}, nil
	}
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, e))
	for i, next := range []string{"unbudgeted-2", "unbudgeted-3", ""} {
		a, err := s.Start(context.Background(), work)
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		if next != "" {
			requireAccept(t, f, next, &key)
			requireRoute(t, f.Driver, domain.ID(next))
		}
		if err = s.Observe(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SettleBudgets(context.Background()); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		if _, held, err := runtime.HoldInTx(tx, work); err != nil || held {
			t.Fatalf("Work held without budgets: %v %v", held, err)
		}
		rows, err := tx.List("core.budget.pending", "")
		if len(rows) != 0 {
			t.Fatalf("staged usage kept without budgets: %d rows", len(rows))
		}
		return err
	})
}

// TestUsageUnitsContract: named units are validated, the names core counts
// are refused, and cost and tokens become units.
func TestUsageUnitsContract(t *testing.T) {
	ok := extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Units: map[string]float64{"minutes": 2.5}}}
	if err := extension.ValidateResult(ok); err != nil {
		t.Fatal(err)
	}
	turnsCost := 5.0
	if err := extension.ValidateResult(extension.Result{Outcome: ok.Outcome, Usage: extension.Usage{Cost: &turnsCost, Currency: "TURNS"}}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatal("a currency naming a reserved unit was accepted")
	}
	if got := (extension.Usage{Cost: &turnsCost, Currency: "Turns"}).Amounts(); len(got) != 0 {
		t.Fatalf("a reserved currency was charged as a unit: %v", got)
	}
	for _, units := range []map[string]float64{{"turns": 1}, {"attempts": 1}, {extension.UnitActiveSeconds: 1}, {"Bad Unit": 1}, {"usd": -1}} {
		bad := ok
		bad.Usage.Units = units
		if err := extension.ValidateResult(bad); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("units %v accepted", units)
		}
	}
	cost, in, out := 0.25, uint64(10), uint64(5)
	got := extension.Usage{Cost: &cost, Currency: "USD", InputTokens: &in, OutputTokens: &out, Units: map[string]float64{"minutes": 1}}.Amounts()
	if got["usd"] != 0.25 || got["tokens"] != 15 || got["minutes"] != 1 {
		t.Fatalf("amounts %v", got)
	}
}

// budgetFixture seeds Work in two scopes whose executor reports cost each
// turn, and a scheduler over the given budgets.
func budgetFixture(t *testing.T, cost float64, budgets []runtime.Budget) (f conformanceFixture, s *runtime.Scheduler, control *runtime.Control, a, b domain.ID) {
	t.Helper()
	fx, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	a = seedSchedulerWork(t, fx, "scope-a")
	routingRead(t, fx, func(tx storage.Tx) error {
		sc, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		sc.ID, sc.Name = "other-scope", "other"
		return tx.PutScope(sc, 0)
	})
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "scope-b"}
	event := routingEvent(fx, "scope-b-trigger", &key)
	if _, _, err := fx.Driver.(*schedulerDriver).Ingress.Accept(context.Background(), "other-scope", event); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, fx.Driver, event.ID)
	b = "work/scope-b"
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		c := cost
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Cost: &c, Currency: "USD"}}}, nil
	}
	o := schedulerDefaultOptions(fx, e)
	o.Budgets = budgets
	s = newTestScheduler(t, fx, o)
	var err error
	if control, err = runtime.NewControl(fx.Store, fx.Clock.Now, fx.Driver.(*schedulerDriver).Router, s, runtime.CausalLimits{}); err != nil {
		t.Fatal(err)
	}
	return fx, s, control, a, b
}

type conformanceFixture = conformance.RuntimeFixture

// requeue routes another input to Work so it is ready for another turn.
func requeue(t *testing.T, f conformanceFixture, external, id string) {
	t.Helper()
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: external}
	event := routingEvent(f, id, &key)
	scope := domain.ID("routing-scope")
	if external == "scope-b" {
		scope = "other-scope"
	}
	if _, _, err := f.Driver.(*schedulerDriver).Ingress.Accept(context.Background(), scope, event); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, event.ID)
}

// TestProductionSchedulerBudgetAcrossScopes: one per: all budget holds Work
// in a second scope once Work in the first used it up, with each scope's
// own exceeded notice, rather than failing the claim.
func TestProductionSchedulerBudgetAcrossScopes(t *testing.T) {
	f, s, _, a, b := budgetFixture(t, 2, []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerAll, Period: "week", Max: 1, WarnAt: 0.5}})
	ctx := context.Background()
	x, err := s.Start(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Observe(ctx, x); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleBudgets(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(ctx, b); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("Work in a second scope over a per: all budget: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		h, held, err := runtime.HoldInTx(tx, b)
		if !held || h.Kind != runtime.HoldKindBudget {
			t.Fatalf("second scope's Work not held: %v %+v", held, h)
		}
		return err
	})
	scopes := map[domain.ID]bool{}
	for _, n := range budgetEvents(t, func(fn func(storage.Tx) error) { routingRead(t, f, fn) })["core.budget.exceeded"] {
		scopes[n.ScopeID] = true
	}
	if !scopes["routing-scope"] || !scopes["other-scope"] || len(scopes) != 2 {
		t.Fatalf("exceeded notices by scope: %v", scopes)
	}
}

// TestProductionSchedulerBudgetPassIsSpentOnce: a release whose limit was
// then raised spends its pass on the next turn, so the Work is held when it
// goes over the new limit.
func TestProductionSchedulerBudgetPassIsSpentOnce(t *testing.T) {
	f, s, control, a, _ := budgetFixture(t, 0.6, []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerWork, Max: 0.5}})
	ctx := context.Background()
	turn := func(next string) error {
		t.Helper()
		x, err := s.Start(ctx, a)
		if err != nil {
			return err
		}
		if next != "" {
			requeue(t, f, "scope-a", next)
		}
		return s.Observe(ctx, x)
	}
	if err := turn("pass-2"); err != nil {
		t.Fatal(err)
	}
	if err := turn(""); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("over budget not held: %v", err)
	}
	var w domain.Work
	routingRead(t, f, func(tx storage.Tx) (err error) { w, err = tx.Work(a); return })
	if _, err := control.ReleaseWork(ctx, a, w.Revision, "raised", "pass-release"); err != nil {
		t.Fatal(err)
	}
	// The operator also raises the limit: the next turn is within it, and
	// still spends the pass.
	raised := newTestScheduler(t, f, func() runtime.SchedulerOptions {
		o := schedulerDefaultOptions(f, f.Driver.(*schedulerDriver).Executor)
		o.Budgets = []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerWork, Max: 1}}
		return o
	}())
	s = raised
	if err := turn("pass-3"); err != nil {
		t.Fatalf("a turn within the raised limit: %v", err)
	}
	if err := turn(""); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("a pass left from the release let an over-budget turn through: %v", err)
	}
}

// TestProductionSchedulerPinnedBudgetIsNotReleased: a budget the daemon's
// policy sets holds Work, and an operator's release can't pass it.
func TestProductionSchedulerPinnedBudgetIsNotReleased(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "pinned")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "pinned"}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		cost := 2.0
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Cost: &cost, Currency: "USD"}}}, nil
	}
	o := schedulerDefaultOptions(f, e)
	o.Budgets = []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerWork, Max: 1, WarnAt: 0.5, PinnedMax: 1}}
	s := newTestScheduler(t, f, o)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	requireAccept(t, f, "pinned-2", &key)
	requireRoute(t, f.Driver, domain.ID("pinned-2"))
	if err := s.Observe(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("a start over a pinned budget: %v", err)
	}
	var w domain.Work
	routingRead(t, f, func(tx storage.Tx) error {
		h, held, err := runtime.HoldInTx(tx, work)
		if err != nil {
			return err
		}
		if !held || !strings.Contains(h.Reason, "policy") {
			t.Fatalf("hold: %v %+v", held, h)
		}
		w, err = tx.Work(work)
		return err
	})
	if _, err := control.ReleaseWork(ctx, work, w.Revision, "one more", "pinned-release"); !errors.Is(err, runtime.ErrBudgetPinned) {
		t.Fatalf("a release past a pinned budget: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		if _, held, err := runtime.HoldInTx(tx, work); err != nil || !held {
			t.Fatalf("the refused release dropped the hold: %v %v", held, err)
		}
		return nil
	})
}

// TestProductionSchedulerStricterConfigBudgetIsReleased: a config limit
// below the policy's ceiling stays the operator's to release.
func TestProductionSchedulerStricterConfigBudgetIsReleased(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "stricter")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "stricter"}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		cost := 2.0
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: extension.Usage{Cost: &cost, Currency: "USD"}}}, nil
	}
	o := schedulerDefaultOptions(f, e)
	o.Budgets = []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerWork, Max: 1, WarnAt: 0.5, PinnedMax: 3}}
	s := newTestScheduler(t, f, o)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	turn := func(next string) {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		requireAccept(t, f, next, &key)
		requireRoute(t, f.Driver, domain.ID(next))
		if err := s.Observe(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	revision := func() (rev domain.Revision) {
		t.Helper()
		routingRead(t, f, func(tx storage.Tx) error {
			if _, held, err := runtime.HoldInTx(tx, work); err != nil || !held {
				t.Fatalf("not held: %v", err)
			}
			w, err := tx.Work(work)
			rev = w.Revision
			return err
		})
		return rev
	}
	turn("stricter-2") // 2 used: over the config's 1, under the policy's 3
	if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("over the config's limit: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		if h, _, err := runtime.HoldInTx(tx, work); err != nil || strings.Contains(h.Reason, "policy") {
			t.Fatalf("a hold at the config's own limit blames the policy: %+v %v", h, err)
		}
		return nil
	})
	if _, err := control.ReleaseWork(ctx, work, revision(), "one more", "stricter-release"); err != nil {
		t.Fatalf("a release past the config's own limit: %v", err)
	}
	turn("stricter-3") // the pass carries it; 4 used, over the policy's 3
	if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("over the policy's ceiling: %v", err)
	}
	if _, err := control.ReleaseWork(ctx, work, revision(), "again", "stricter-release-2"); !errors.Is(err, runtime.ErrBudgetPinned) {
		t.Fatalf("a release past the policy's ceiling: %v", err)
	}
}

// budgetsUsed is each budget and its counts, as somebody sees allows is shown
// them.
func budgetsUsed(t *testing.T, s *runtime.Scheduler, sees func(domain.ID) bool) string {
	t.Helper()
	budgets, err := s.Budgets(context.Background(), sees, "")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range budgets {
		var counts []string
		for _, c := range b.Counts {
			name := cmp.Or(c.WorkID, c.ScopeID, "every scope")
			counts = append(counts, fmt.Sprintf("%s %.4g", name, c.Used))
		}
		if b.LeftOut > 0 {
			counts = append(counts, fmt.Sprintf("and %d more", b.LeftOut))
		}
		out = append(out, b.Unit+" per "+b.Per+": "+strings.Join(counts, ", "))
	}
	return strings.Join(out, " | ")
}

// TestProductionSchedulerMonthlyBudget (#1834): a month's budget holds Work
// until the first of the next month in UTC, when its count starts again.
func TestProductionSchedulerMonthlyBudget(t *testing.T) {
	f, s, _, a, b := budgetFixture(t, 2, []runtime.Budget{{Unit: "usd", Per: runtime.BudgetPerAll, Period: "month", Max: 3}})
	ctx := context.Background()
	f.Clock.Advance(time.Date(2027, 1, 31, 23, 0, 0, 0, time.UTC).Sub(f.Clock.Now()))
	turn := func(work domain.ID, next string) error {
		t.Helper()
		x, err := s.Start(ctx, work)
		if err != nil {
			return err
		}
		if next != "" {
			requeue(t, f, "scope-a", next)
		}
		if err = s.Observe(ctx, x); err != nil {
			t.Fatal(err)
		}
		return s.SettleBudgets(ctx)
	}
	for i, next := range []string{"month-2", "month-3"} {
		if err := turn(a, next); err != nil {
			t.Fatalf("turn %d: %v", i+1, err)
		}
	}
	if got := budgetsUsed(t, s, everyScope); got != "usd per all: every scope 4" {
		t.Fatalf("in January: %s", got)
	}
	if err := turn(a, ""); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("a third turn in January: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		h, _, err := runtime.HoldInTx(tx, a)
		if !strings.Contains(h.Reason, "4 usd used of 3 usd across every scope per month") {
			t.Fatalf("held with %q", h.Reason)
		}
		return err
	})
	f.Clock.Advance(time.Hour)
	if got := budgetsUsed(t, s, everyScope); got != "usd per all: every scope 0" {
		t.Fatalf("on the first of February: %s", got)
	}
	if err := turn(b, ""); err != nil {
		t.Fatalf("a turn in February: %v", err)
	}
	if got := budgetsUsed(t, s, everyScope); got != "usd per all: every scope 2" {
		t.Fatalf("in February: %s", got)
	}
}

// A count starts again at midnight UTC, on a Monday or on the first of a month,
// whatever zone the daemon's clock is in, and one with no period never does.
func TestBudgetResets(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	o := schedulerDefaultOptions(f, e)
	for _, period := range []string{"day", "week", "month", ""} {
		o.Budgets = append(o.Budgets, runtime.Budget{Unit: "usd", Per: runtime.BudgetPerAll, Period: period, Max: 1})
	}
	for _, c := range []struct{ now, want string }{
		{"2026-12-27T23:59:59Z", "2026-12-28 2026-12-28 2027-01-01"}, // a Sunday
		{"2026-12-28T00:00:00Z", "2026-12-29 2027-01-04 2027-01-01"},
		{"2026-12-31T23:30:00-05:00", "2027-01-02 2027-01-04 2027-02-01"},
		{"2028-02-28T12:00:00Z", "2028-02-29 2028-03-06 2028-03-01"},
		{"2027-01-31T12:00:00Z", "2027-02-01 2027-02-01 2027-02-01"},
	} {
		now, err := time.Parse(time.RFC3339, c.now)
		if err != nil {
			t.Fatal(err)
		}
		s, err := runtime.NewScheduler(f.Store, func() time.Time { return now }, f.Driver.(*schedulerDriver).Router, o)
		if err != nil {
			t.Fatal(err)
		}
		budgets, err := s.Budgets(context.Background(), everyScope, "")
		if err != nil || len(budgets) != 4 || !budgets[3].ResetsAt.IsZero() {
			t.Fatalf("at %s: %+v, %v", c.now, budgets, err)
		}
		var got []string
		for _, b := range budgets[:3] {
			if b.ResetsAt.Hour() != 0 || b.ResetsAt.Location() != time.UTC {
				t.Errorf("at %s a %s resets at %s", c.now, b.Period, b.ResetsAt)
			}
			got = append(got, b.ResetsAt.Format(time.DateOnly))
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("at %s the budgets reset on %v, want %s", c.now, got, c.want)
		}
	}
}

// TestBudgetsShowWhatTheReaderSees: somebody who may read one scope is told of
// its counts and of no other's, and nothing of a budget on another scope alone.
func TestBudgetsShowWhatTheReaderSees(t *testing.T) {
	f, s, _, a, b := budgetFixture(t, 2, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerScope, Max: 50},
		{Unit: "usd", Per: runtime.BudgetPerWork, Max: 50},
		{Unit: "tokens", Per: runtime.BudgetPerScope, ScopeID: "other-scope", Max: 50},
	})
	ctx := context.Background()
	for i, work := range []domain.ID{a, a, b} {
		x, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		// Each has input left, so its Work stays open.
		requeue(t, f, strings.TrimPrefix(string(work), "work/"), fmt.Sprintf("seen-%d", i))
		if err = s.Observe(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SettleBudgets(ctx); err != nil {
		t.Fatal(err)
	}
	only := func(scope domain.ID) func(domain.ID) bool { return func(id domain.ID) bool { return id == scope } }
	for _, c := range []struct {
		who, want string
		sees      func(domain.ID) bool
	}{
		{"everyone", "usd per scope: routing-scope 4, other-scope 2 | usd per work: work/scope-a 4, work/scope-b 2 | tokens per scope: other-scope 0", everyScope},
		{"routing-scope", "usd per scope: routing-scope 4 | usd per work: work/scope-a 4", only("routing-scope")},
		{"other-scope", "usd per scope: other-scope 2 | usd per work: work/scope-b 2 | tokens per scope: other-scope 0", only("other-scope")},
		{"nobody", "usd per scope:  | usd per work: ", only("")},
	} {
		if got := budgetsUsed(t, s, c.sees); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.who, got, c.want)
		}
	}
	// A scope the configuration no longer has starts nothing, so isn't counted.
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		return runtime.SyncScopeStatesInTx(tx, map[domain.ID]bool{"routing-scope": true})
	}); err != nil {
		t.Fatal(err)
	}
	if got := budgetsUsed(t, s, everyScope); !strings.HasPrefix(got, "usd per scope: routing-scope 4 |") {
		t.Errorf("with a scope removed: %s", got)
	}
}

// With a budget on each Work, the ones that used the most are named and the rest
// are counted.
func TestBudgetsNameTheMostUsed(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	o := schedulerDefaultOptions(f, e)
	o.Budgets = []runtime.Budget{{Unit: "turns", Per: runtime.BudgetPerWork, Max: 5}}
	o.GlobalLimit = 12
	s := newTestScheduler(t, f, o)
	for i := range 12 {
		if _, err := s.Start(context.Background(), seedSchedulerWork(t, f, fmt.Sprintf("many-%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	seedSchedulerWork(t, f, "not-started")
	budgets, err := s.Budgets(context.Background(), everyScope, "")
	if err != nil || len(budgets) != 1 || len(budgets[0].Counts) != 10 || budgets[0].LeftOut != 2 || budgets[0].Counts[9].Used != 1 {
		t.Fatalf("%+v, %v", budgets, err)
	}
}

// A budget on a binding counts and holds only the turns that binding runs, and
// leaves a budget on all of them as it is.
func TestBudgetOnOneBinding(t *testing.T) {
	f, s, control, a, _ := budgetFixture(t, 2, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerAll, Binding: "other", Max: 1},
		{Unit: "turns", Per: runtime.BudgetPerWork, Binding: "fixture", Max: 1, PinnedMax: 1},
		{Unit: "turns", Per: runtime.BudgetPerWork, Max: 50},
	})
	ctx := context.Background()
	x, err := s.Start(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	requeue(t, f, "scope-a", "binding-again")
	if err = s.Observe(ctx, x); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleBudgets(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := budgetsUsed(t, s, everyScope), "usd per all: every scope 0 | turns per work: work/scope-a 1 | turns per work: work/scope-a 1"; got != want {
		t.Fatalf("used %s, want %s", got, want)
	}
	if _, err = s.Start(ctx, a); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("a second turn on a binding at its limit: %v", err)
	}
	var w domain.Work
	routingRead(t, f, func(tx storage.Tx) error {
		h, held, err := runtime.HoldInTx(tx, a)
		if err != nil {
			return err
		}
		if !held || !strings.Contains(h.Reason, "1 turns per Work on the fixture binding") {
			t.Errorf("held %v: %q", held, h.Reason)
		}
		w, err = tx.Work(a)
		return err
	})
	if _, err = control.ReleaseWork(ctx, a, w.Revision, "more", "binding-release"); !errors.Is(err, runtime.ErrBudgetPinned) {
		t.Fatalf("release past the policy's limit on the binding: %v", err)
	}
}

// A budget that includes children is one count of a scope and those below it,
// shown only to a reader of all of them.
func TestBudgetIncludesChildren(t *testing.T) {
	f, s, _, a, b := budgetFixture(t, 2, []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerScope, ScopeID: "routing-scope", IncludeChildren: true, Max: 4},
		{Unit: "usd", Per: runtime.BudgetPerScope, ScopeID: "routing-scope", Max: 50},
	})
	ctx := context.Background()
	routingRead(t, f, func(tx storage.Tx) error {
		sc, err := tx.Scope("other-scope")
		if err != nil {
			return err
		}
		sc.ParentID = "routing-scope"
		return tx.PutScope(sc, sc.Revision)
	})
	for i, work := range []domain.ID{a, b} {
		x, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		requeue(t, f, strings.TrimPrefix(string(work), "work/"), fmt.Sprintf("below-%d", i))
		if err = s.Observe(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SettleBudgets(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := budgetsUsed(t, s, everyScope), "usd per scope: routing-scope 4 | usd per scope: routing-scope 2"; got != want {
		t.Fatalf("used %s, want %s", got, want)
	}
	if _, err := s.Start(ctx, b); !errors.Is(err, runtime.ErrBudgetHeld) {
		t.Fatalf("Work below a scope over its budget: %v", err)
	}
	for _, c := range []struct {
		who    string
		sees   func(domain.ID) bool
		unseen bool
	}{
		{"everyone", everyScope, false},
		{"routing-scope", func(id domain.ID) bool { return id == "routing-scope" }, true},
	} {
		budgets, err := s.Budgets(ctx, c.sees, "")
		if err != nil || len(budgets) != 2 {
			t.Fatalf("%s: %+v, %v", c.who, budgets, err)
		}
		if budgets[0].Unseen != c.unseen || budgets[1].Unseen {
			t.Errorf("%s: unseen %v and %v", c.who, budgets[0].Unseen, budgets[1].Unseen)
		}
	}
}
