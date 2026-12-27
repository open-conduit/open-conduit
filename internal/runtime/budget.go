package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Budgets (#361) cap what Work may consume, in named units, and are
// enforced where the host admits a turn (Scheduler.Start). Core counts three
// units itself: turns (every start, a resume included), attempts (every new
// execution) and active_seconds (the time segments held a lease, charged as
// each segment ends). Every other unit is what executors report on their
// results (extension.Usage.Amounts): core adds the amounts up and never
// decides what counts as a cost. A budget never ends a running turn; a
// turn's length is limited by its timeout.
//
// A turn's usage is staged with its attempt state (putAttemptState) and
// charged to the ledgers of the budgets that apply, in the window of the
// time it is settled, at the next admission or settlement pass. A ledger
// counts from the time its budget is first configured.
//
// Admission refuses a turn when a ledger has reached its budget's max: the
// Work is held with the reason (an operator hold of kind "budget"), so it
// shows in Needs you and doctor. Releasing that hold lets one more turn
// start past the limit; raising the limit lets every turn start again.
// Crossing a budget's warning threshold or its max accepts a
// core.budget.warning or core.budget.exceeded Event in the Work's scope,
// once per ledger window and limit, which routes can act on.

const (
	budgetLedgerNamespace  = "core.budget.ledger"
	budgetPendingNamespace = "core.budget.pending"
	budgetPassNamespace    = "core.budget.pass"
	// HoldKindBudget marks a hold a budget placed.
	HoldKindBudget = "budget"
)

// Budget scopes: per Work, per scope, or across every scope.
const (
	BudgetPerWork  = "work"
	BudgetPerScope = "scope"
	BudgetPerAll   = "all"
)

// ErrBudgetHeld is a start refused because the Work is over a budget; the
// Work has been held with the reason. It matches ErrNotEligible.
var ErrBudgetHeld = fmt.Errorf("%w: over budget", ErrNotEligible)

// Budget is one usage limit: at most Max of Unit per Work, per scope or
// across every scope (Per), over the ledger's life ("" Period) or each UTC
// "day", "week" (from Monday) or calendar "month". ScopeID narrows a per-Work or per-scope
// budget to Work in one scope (config refuses it with Per all, whose one
// ledger every scope shares);
// with Per scope and no ScopeID every scope has its own ledger. WarnAt is
// the fraction of Max that fires a warning (zero: none).
type Budget struct {
	Unit, Per, Period string
	ScopeID           domain.ID
	Max, WarnAt       float64
	// PinnedMax is the ceiling the daemon's policy sets on this ledger; zero
	// is none. Max may be lower, when the config's own limit is stricter: a
	// release passes that limit but never this one.
	PinnedMax float64
}

// overPinned reports whether used has reached the policy's ceiling.
func (b Budget) overPinned(used float64) bool { return b.PinnedMax > 0 && used >= b.PinnedMax }

// ErrBudgetPinned refuses the release of a hold while the Work is over a
// pinned budget.
var ErrBudgetPinned = fmt.Errorf("%w: over a budget the daemon's policy sets", ErrHeld)

// overPinnedInTx reports whether the Work has reached a policy ceiling now.
func overPinnedInTx(tx storage.Tx, now time.Time, budgets []Budget, w domain.Work) (bool, error) {
	if !slices.ContainsFunc(budgets, func(b Budget) bool { return b.PinnedMax > 0 }) {
		return false, nil
	}
	if err := settleUsageInTx(tx, now, budgets); err != nil {
		return false, err
	}
	for _, b := range budgets {
		if b.PinnedMax <= 0 || !b.applies(w.ScopeID) {
			continue
		}
		l, err := ledgerInTx(tx, b.ledgerKey(w.ID, w.ScopeID, now))
		if err != nil {
			return false, err
		}
		if b.overPinned(l[b.Unit]) {
			return true, nil
		}
	}
	return false, nil
}

func (b Budget) applies(scope domain.ID) bool { return b.ScopeID == "" || b.ScopeID == scope }

// span is the ledger window a time falls in: when it began and when the next
// one begins, both zero for a budget whose count never resets.
func (b Budget) span(at time.Time) (from, to time.Time) {
	y, m, d := at.UTC().Date()
	day := func(m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	switch b.Period {
	case "day":
		return day(m, d), day(m, d+1)
	case "week":
		monday := d - (int(at.UTC().Weekday())+6)%7
		return day(m, monday), day(m, monday+7)
	case "month":
		return day(m, 1), day(m+1, 1)
	}
	return time.Time{}, time.Time{}
}

// window names the ledger window a time falls in.
func (b Budget) window(at time.Time) string {
	from, _ := b.span(at)
	if from.IsZero() {
		return "total"
	}
	return b.Period + "-" + from.Format(time.DateOnly)
}

// ledgerKey is the ledger a charge to work in scope at a time lands in.
func (b Budget) ledgerKey(work, scope domain.ID, at time.Time) string {
	switch b.Per {
	case BudgetPerWork:
		return "work/" + identity(string(work)) + "/" + b.window(at)
	case BudgetPerScope:
		return "scope/" + identity(string(scope)) + "/" + b.window(at)
	}
	return "all/" + b.window(at)
}

// Describe is the budget in words: "10 usd per Work per day".
func (b Budget) Describe() string {
	s := formatAmount(b.Max) + " " + b.Unit
	switch b.Per {
	case BudgetPerWork:
		s += " per Work"
	case BudgetPerScope:
		s += " per scope"
		if b.ScopeID != "" {
			s += " (" + string(b.ScopeID) + ")"
		}
	default:
		s += " across every scope"
	}
	if b.Period != "" {
		s += " per " + b.Period
	}
	return s
}

func formatAmount(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ledger is the units charged to one ledger window.
type ledger map[string]float64

func ledgerInTx(tx storage.Tx, key string) (ledger, error) {
	l := ledger{}
	err := getJSON(tx, budgetLedgerNamespace, key, &l)
	if errors.Is(err, storage.ErrNotFound) {
		return ledger{}, nil
	}
	return l, err
}

// pendingUsage is usage an attempt reported that is not yet charged.
type pendingUsage struct {
	WorkID  domain.ID          `json:"work_id"`
	ScopeID domain.ID          `json:"scope_id"`
	Amounts map[string]float64 `json:"amounts"`
}

// stageUsageInTx records, before the attempt state is written, the part of
// its usage not yet staged, so that every path that lands a result (finish,
// park, failure, timeout) charges it exactly once. It compares with the
// stored state, so writing a stale copy never charges twice.
func stageUsageInTx(tx storage.Tx, state *AttemptState) error {
	if state.ExecutionID == "" {
		return nil
	}
	charged := map[string]float64{}
	stored, err := attemptState(tx, state.ExecutionID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	found := err == nil
	maps.Copy(charged, stored.Charged)
	if err = recordUsageInTx(tx, state, stored, found); err != nil {
		return err
	}
	delta := map[string]float64{}
	for unit, v := range state.Usage().Amounts() {
		// A result stored before a unit was reserved is not core's count.
		if !slices.Contains(extension.ReservedUnits, unit) && v > charged[unit] {
			delta[unit] = v - charged[unit]
			charged[unit] = v
		}
	}
	x, err := tx.Execution(state.ExecutionID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err == nil {
		active := state.meteredActive(x)
		if _, counted := stored.Charged[extension.UnitActiveSeconds]; !counted {
			// An attempt from before this unit counts from what it had then.
			charged[extension.UnitActiveSeconds] = 0
			if found {
				charged[extension.UnitActiveSeconds] = active
			}
		}
		if v := charged[extension.UnitActiveSeconds]; active > v {
			delta[extension.UnitActiveSeconds] = active - v
			charged[extension.UnitActiveSeconds] = active
		}
	}
	if len(charged) > 0 {
		state.Charged = charged
	}
	if len(delta) == 0 {
		return nil
	}
	key := identity(string(state.ExecutionID))
	p := pendingUsage{WorkID: state.WorkID, ScopeID: state.ScopeID, Amounts: map[string]float64{}}
	if err := getJSON(tx, budgetPendingNamespace, key, &p); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if p.Amounts == nil {
		p.Amounts = map[string]float64{}
	}
	for unit, v := range delta {
		p.Amounts[unit] += v
	}
	return putJSON(tx, budgetPendingNamespace, key, p)
}

// stageFinishedInTx stages the active time of an execution that has just
// ended on a path that wrote its attempt state first, or not at all: the
// last segment's time is known only once the execution has its finish.
func stageFinishedInTx(tx storage.Tx, id domain.ID) error {
	state, err := attemptState(tx, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return putAttemptState(tx, state)
}

// settleUsageInTx charges every staged usage to the ledgers of the budgets
// that apply, at now.
func settleUsageInTx(tx storage.Tx, now time.Time, budgets []Budget) error {
	rows, err := tx.List(budgetPendingNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var p pendingUsage
		if err = json.Unmarshal(row.Value, &p); err != nil {
			return err
		}
		if err = chargeInTx(tx, now, budgets, p.WorkID, p.ScopeID, p.Amounts); err != nil {
			return err
		}
		if err = tx.Delete(budgetPendingNamespace, row.Key); err != nil {
			return err
		}
	}
	return nil
}

// chargeInTx adds amounts to every ledger an applicable budget keeps and
// accepts the events of the thresholds the charge crosses.
func chargeInTx(tx storage.Tx, now time.Time, budgets []Budget, work, scope domain.ID, amounts map[string]float64) error {
	if len(amounts) == 0 {
		return nil
	}
	before := map[string]ledger{}
	var keys []string
	for _, b := range budgets {
		if !b.applies(scope) {
			continue
		}
		key := b.ledgerKey(work, scope, now)
		if _, ok := before[key]; ok {
			continue
		}
		l, err := ledgerInTx(tx, key)
		if err != nil {
			return err
		}
		before[key] = l
		keys = append(keys, key)
	}
	for _, key := range keys {
		after := maps.Clone(before[key])
		for unit, v := range amounts {
			after[unit] += v
		}
		if err := putJSON(tx, budgetLedgerNamespace, key, after); err != nil {
			return err
		}
	}
	for _, b := range budgets {
		if !b.applies(scope) {
			continue
		}
		v, ok := amounts[b.Unit]
		if !ok || v <= 0 {
			continue
		}
		key := b.ledgerKey(work, scope, now)
		used := before[key][b.Unit]
		next := used + v
		if b.WarnAt > 0 && used < b.Max*b.WarnAt && next >= b.Max*b.WarnAt && next < b.Max {
			if err := budgetEventInTx(tx, now, "warning", b, key, next, work, scope); err != nil {
				return err
			}
		}
		if used < b.Max && next >= b.Max {
			if err := budgetEventInTx(tx, now, "exceeded", b, key, next, work, scope); err != nil {
				return err
			}
		}
	}
	return nil
}

// BudgetNotice is the data of a core.budget.warning or core.budget.exceeded
// Event (schema core.budget.v1).
type BudgetNotice struct {
	Unit    string    `json:"unit"`
	Per     string    `json:"per"`
	Period  string    `json:"period,omitempty"`
	Window  string    `json:"window"`
	Max     float64   `json:"max"`
	WarnAt  float64   `json:"warn_at,omitempty"`
	Used    float64   `json:"used"`
	WorkID  domain.ID `json:"work_id"`
	ScopeID domain.ID `json:"scope_id"`
	Budget  string    `json:"budget"`
}

// budgetEventInTx accepts a routable root Event in the Work's scope that a
// budget's threshold was crossed. It names the Work in its data rather than
// addressing it, so it never becomes the Work's own input. One per ledger
// window, kind, limit and scope: raising the limit can fire it again.
func budgetEventInTx(tx storage.Tx, now time.Time, kind string, b Budget, key string, used float64, work, scope domain.ID) error {
	window := key[strings.LastIndex(key, "/")+1:]
	data, _ := json.Marshal(BudgetNotice{Unit: b.Unit, Per: b.Per, Period: b.Period, Window: window, Max: b.Max, WarnAt: b.WarnAt, Used: used, WorkID: work, ScopeID: scope, Budget: b.Describe()})
	// The scope is part of the identity: a budget across every scope
	// notifies each scope that crosses it, in that scope.
	delivery := kind + "/" + identity(key, b.Unit, formatAmount(b.Max), string(scope))
	e := domain.Event{ID: domain.ID("budget-" + delivery), Type: "core.budget." + kind, Source: "core.budget", DeliveryID: delivery, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.budget.v1", Data: data}}
	_, _, err := AcceptInTx(tx, scope, e)
	return err
}

// overBudget is a budget whose ledger has reached its max.
type overBudget struct {
	Budget
	Used float64
}

// admitBudgetInTx is the budget check before a turn starts. It settles
// staged usage and, when an applicable ledger has reached its max, holds
// the Work with the reason and reports held (the caller commits and refuses
// the start). A pass an operator's release left lets this one turn through.
// An admitted turn is charged one turn, and one attempt when it starts a
// new execution.
func admitBudgetInTx(tx storage.Tx, now time.Time, budgets []Budget, w domain.Work, newAttempt bool) (held bool, err error) {
	// A release's pass covers exactly the first admission after it, over
	// budget or not, so one left by a release whose limit was then raised
	// (or removed) cannot later let an over-budget turn through unheld.
	passKey := identity(string(w.ID))
	var pass domain.ID
	passed := false
	switch err := getJSON(tx, budgetPassNamespace, passKey, &pass); {
	case err == nil:
		if err = tx.Delete(budgetPassNamespace, passKey); err != nil {
			return false, err
		}
		passed = true
	case !errors.Is(err, storage.ErrNotFound):
		return false, err
	}
	if len(budgets) == 0 {
		return false, nil
	}
	if err = settleUsageInTx(tx, now, budgets); err != nil {
		return false, err
	}
	var over []overBudget
	for _, b := range budgets {
		if !b.applies(w.ScopeID) {
			continue
		}
		l, err := ledgerInTx(tx, b.ledgerKey(w.ID, w.ScopeID, now))
		if err != nil {
			return false, err
		}
		if used := l[b.Unit]; used >= b.Max {
			over = append(over, overBudget{b, used})
		}
	}
	// A release's pass never carries a turn past a pinned budget.
	if len(over) > 0 && (!passed || slices.ContainsFunc(over, func(o overBudget) bool { return o.overPinned(o.Used) })) {
		return true, holdOverBudgetInTx(tx, now, w, over)
	}
	counted := map[string]float64{"turns": 1}
	if newAttempt {
		counted["attempts"] = 1
	}
	return false, chargeInTx(tx, now, budgets, w.ID, w.ScopeID, counted)
}

// holdOverBudgetInTx holds Work over its budgets: a core.budget.held control
// Event addressed to the Work records it in its history, the hold carries
// the reason, and each budget's exceeded notice is accepted if it has not
// been (a limit lowered below what was already used crosses nothing).
func holdOverBudgetInTx(tx storage.Tx, now time.Time, w domain.Work, over []overBudget) error {
	sort.Slice(over, func(i, j int) bool { return over[i].Describe() < over[j].Describe() })
	var parts []string
	for _, o := range over {
		parts = append(parts, fmt.Sprintf("%s %s used of %s", formatAmount(o.Used), o.Unit, o.Describe()))
		if err := budgetEventInTx(tx, now, "exceeded", o.Budget, o.ledgerKey(w.ID, w.ScopeID, now), o.Used, w.ID, w.ScopeID); err != nil {
			return err
		}
	}
	reason := "Over budget: " + strings.Join(parts, "; ") + ". Release the hold to let one more turn start, or raise the limit."
	if slices.ContainsFunc(over, func(o overBudget) bool { return o.overPinned(o.Used) }) {
		reason = "Over budget: " + strings.Join(parts, "; ") + ". The daemon's policy sets this limit, so a release doesn't pass it; only the person running the daemon can raise it."
	}
	data, _ := json.Marshal(struct {
		Reason string   `json:"reason"`
		Over   []string `json:"over"`
	}{reason, parts})
	delivery := "held/" + identity(string(w.ID), now.UTC().Format(time.RFC3339Nano))
	e := domain.Event{ID: domain.ID("budget-" + delivery), Type: "core.budget.held", Source: "core.budget", DeliveryID: delivery, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.budget.held.v1", Data: data}}
	accepted, _, err := AcceptInTx(tx, w.ScopeID, e)
	if err != nil {
		return err
	}
	if err = tx.MarkRouted(accepted.Event.ID, "", "control"); err != nil {
		return err
	}
	if err = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: accepted.Event.ID, Reason: reason, At: now.UTC(), Kind: HoldKindBudget}); err != nil {
		return err
	}
	// Advance the revision, as an operator hold does, so views see it.
	return tx.PutWork(w, w.Revision)
}

// passBudgetInTx lets the next turn of Work an operator released from a
// budget hold start past the limits that held it.
func passBudgetInTx(tx storage.Tx, work, release domain.ID) error {
	return putJSON(tx, budgetPassNamespace, identity(string(work)), release)
}

// SettleBudgets charges staged usage to the ledgers, so warnings fire while
// no turn is starting. The daemon runs it with its other passes.
func (s *Scheduler) SettleBudgets(ctx context.Context) error {
	if len(s.options.Budgets) == 0 {
		// Without budgets nothing is charged and staged usage is dropped; the
		// usage records (recordUsageInTx) are written either way.
		return s.transact(ctx, nil, func(tx storage.Tx) error {
			rows, err := tx.List(budgetPendingNamespace, "")
			for _, row := range rows {
				if err == nil {
					err = tx.Delete(budgetPendingNamespace, row.Key)
				}
			}
			return err
		})
	}
	return s.transact(ctx, nil, func(tx storage.Tx) error { return settleUsageInTx(tx, s.now(), s.options.Budgets) })
}

// BudgetUsage is a budget and how much of it is used in its window now.
type BudgetUsage struct {
	Budget
	// ResetsAt is when the next window begins, zero for a count that never
	// resets.
	ResetsAt time.Time
	// Counts are the budget's counts, the most used first: the one of a budget
	// across every scope or of one scope, else each scope's or open Work's that
	// has used something. LeftOut is how many more there are.
	Counts  []BudgetCount
	LeftOut int
}

// BudgetCount is one of the counts a budget keeps: a Work's, a scope's (WorkID
// is empty) or that of every scope (both are).
type BudgetCount struct {
	ScopeID, WorkID domain.ID
	// Display is what the Work is, in its source's words.
	Display *domain.WorkDisplay
	Used    float64
}

// budgetCounts is the most counts BudgetUsage gives of one budget.
const budgetCounts = 10

// Budgets reports how much of each budget is used, of the scopes sees allows:
// a budget of another scope is left out. The count of one across every scope is
// there whoever asks, so it is the caller's to withhold.
func (s *Scheduler) Budgets(ctx context.Context, sees func(domain.ID) bool) (out []BudgetUsage, err error) {
	if len(s.options.Budgets) == 0 {
		return nil, nil
	}
	now := s.now()
	err = storage.View(ctx, s.store, now, func(tx storage.Tx) error {
		out = nil
		scopes, err := tx.ListScopes()
		if err != nil {
			return err
		}
		// Work that has ended starts no more turns, so its count limits nothing.
		var works []domain.Work
		if slices.ContainsFunc(s.options.Budgets, func(b Budget) bool { return b.Per == BudgetPerWork }) {
			if works, err = tx.LiveWorks(); err != nil {
				return err
			}
		}
		for _, b := range s.options.Budgets {
			if b.ScopeID != "" && !sees(b.ScopeID) {
				continue
			}
			var counts []BudgetCount
			switch b.Per {
			case BudgetPerWork:
				for _, w := range works {
					if b.applies(w.ScopeID) && sees(w.ScopeID) {
						counts = append(counts, BudgetCount{ScopeID: w.ScopeID, WorkID: w.ID, Display: w.Display})
					}
				}
			case BudgetPerScope:
				for _, sc := range scopes {
					if !b.applies(sc.ID) || !sees(sc.ID) {
						continue
					}
					// A scope the configuration no longer has starts nothing.
					if state, err := ScopeStateInTx(tx, sc.ID); err != nil {
						return err
					} else if state != ScopeRemoved {
						counts = append(counts, BudgetCount{ScopeID: sc.ID})
					}
				}
			default:
				counts = []BudgetCount{{}}
			}
			for i := range counts {
				l, err := ledgerInTx(tx, b.ledgerKey(counts[i].WorkID, counts[i].ScopeID, now))
				if err != nil {
					return err
				}
				counts[i].Used = l[b.Unit]
			}
			// A budget that keeps many counts names those with something in them.
			if b.Per == BudgetPerWork || b.Per == BudgetPerScope && b.ScopeID == "" {
				counts = slices.DeleteFunc(counts, func(c BudgetCount) bool { return c.Used <= 0 })
			}
			slices.SortStableFunc(counts, func(x, y BudgetCount) int { return cmp.Compare(y.Used, x.Used) })
			u := BudgetUsage{Budget: b, Counts: counts}
			_, u.ResetsAt = b.span(now)
			if n := len(counts) - budgetCounts; n > 0 {
				u.Counts, u.LeftOut = counts[:budgetCounts], n
			}
			out = append(out, u)
		}
		return nil
	})
	return out, err
}
