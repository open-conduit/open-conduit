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
//
// A budget on each person (#1933) counts what the Work each of them asked for
// uses (domain.Work.RequestedBy), whichever scope it is in. Work nobody asked
// for counts against none. A hold for it says so (Hold.Person), so that
// whatever the person asked through can tell them.

const (
	budgetLedgerNamespace  = "core.budget.ledger"
	budgetPendingNamespace = "core.budget.pending"
	budgetPassNamespace    = "core.budget.pass"
	// budgetPeopleNamespace names whom a budget on each person counts now
	// (countedPerson): a ledger's key doesn't say whose it is.
	budgetPeopleNamespace = "core.budget.people"
	// HoldKindBudget marks a hold a budget placed.
	HoldKindBudget = "budget"
)

// Budget scopes: per Work, per scope, per person who asks for Work, or across
// every scope.
const (
	BudgetPerWork   = "work"
	BudgetPerScope  = "scope"
	BudgetPerPerson = "person"
	BudgetPerAll    = "all"
)

// ErrBudgetHeld is a start refused because the Work is over a budget; the
// Work has been held with the reason. It matches ErrNotEligible.
var ErrBudgetHeld = fmt.Errorf("%w: over budget", ErrNotEligible)

// Budget is one usage limit: at most Max of Unit per Work, per scope, per
// person or across every scope (Per), over the ledger's life ("" Period) or
// each UTC "day", "week" (from Monday) or calendar "month". ScopeID narrows any
// but Per all to Work in one scope (config refuses it with that, whose one
// ledger every scope shares);
// with Per scope and no ScopeID every scope has its own ledger, and with Per
// person and no ScopeID a person has one for all they ask for anywhere. WarnAt
// is the fraction of Max that fires a warning (zero: none).
type Budget struct {
	Unit, Per, Period string
	ScopeID           domain.ID
	// IncludeChildren has a budget with a ScopeID count the Work in every scope
	// below it too. With Per scope that is one count for all of them.
	IncludeChildren bool
	// Binding narrows the budget to the turns a binding of this name runs: only
	// they count, and only they are held. "" is every turn.
	Binding string
	// Person makes a budget Per person the one of that person
	// (domain.Work.RequestedBy), in place of the one for each person with its
	// Unit, Period and ScopeID.
	Person      string
	Max, WarnAt float64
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

// overPinnedInTx reports whether the Work's turns on binding have reached a
// policy ceiling now.
func overPinnedInTx(tx storage.Tx, now time.Time, budgets []Budget, w domain.Work, binding string) (bool, error) {
	if !slices.ContainsFunc(budgets, func(b Budget) bool { return b.PinnedMax > 0 }) {
		return false, nil
	}
	if err := settleUsageInTx(tx, now, budgets); err != nil {
		return false, err
	}
	c, err := chargedForInTx(tx, budgets, w, binding)
	if err != nil {
		return false, err
	}
	for _, b := range c.budgets(budgets) {
		if b.PinnedMax <= 0 {
			continue
		}
		l, err := ledgerInTx(tx, b.ledgerKey(c, now))
		if err != nil {
			return false, err
		}
		if b.overPinned(l[b.Unit]) {
			return true, nil
		}
	}
	return false, nil
}

// charged is whom a use counts against: the Work, its scope, the person who
// asked for it, "" when nobody did, and the binding that ran the turn.
type charged struct {
	work, scope domain.ID
	person      string
	binding     string
	// chain is scope and those above it, for the budgets that count the scopes
	// below theirs; nil when there is no such budget.
	chain []domain.ID
}

func chargedForInTx(tx storage.Tx, budgets []Budget, w domain.Work, binding string) (charged, error) {
	c := charged{work: w.ID, scope: w.ScopeID, person: w.RequestedBy, binding: binding}
	var err error
	c.chain, err = budgetChainInTx(tx, budgets, w.ScopeID)
	return c, err
}

// budgetChainInTx is charged.chain for a use in scope.
func budgetChainInTx(tx storage.Tx, budgets []Budget, scope domain.ID) ([]domain.ID, error) {
	if !slices.ContainsFunc(budgets, func(b Budget) bool { return b.IncludeChildren }) {
		return nil, nil
	}
	return scopeChain(tx, scope)
}

// budgets are those of all that c's use counts against.
func (c charged) budgets(all []Budget) []Budget {
	var out []Budget
	for _, b := range all {
		if b.covers(c.scope, c.chain) && (b.Binding == "" || b.Binding == c.binding) && (b.Per != BudgetPerPerson || b.isFor(c.person, all)) {
			out = append(out, b)
		}
	}
	return out
}

// covers reports whether b counts the use in a scope, whose chain is it and the
// scopes above it.
func (b Budget) covers(scope domain.ID, chain []domain.ID) bool {
	return b.ScopeID == "" || b.ScopeID == scope || b.IncludeChildren && slices.Contains(chain, b.ScopeID)
}

// isFor reports whether b, a budget Per person, is the one person has of all:
// theirs by name, else the one for each person that counts the same use.
func (b Budget) isFor(person string, all []Budget) bool {
	if person == "" || b.Person != "" {
		return domain.SamePerson(b.Person, person)
	}
	return !slices.ContainsFunc(all, func(o Budget) bool {
		return o.Per == BudgetPerPerson && o.Unit == b.Unit && o.Period == b.Period && o.ScopeID == b.ScopeID && o.IncludeChildren == b.IncludeChildren && o.Binding == b.Binding && domain.SamePerson(o.Person, person)
	})
}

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

// narrowed is what sets b's counts apart from those of a budget with the same
// Per and ScopeID that counts other use; nothing for a budget of every binding
// and of one scope alone, whose keys are older than either field.
func (b Budget) narrowed() []string {
	if !b.IncludeChildren && b.Binding == "" {
		return nil
	}
	return []string{strconv.FormatBool(b.IncludeChildren), b.Binding}
}

// ledgerKey is the ledger a charge to c at a time lands in.
func (b Budget) ledgerKey(c charged, at time.Time) string {
	key := func(kind string, of ...string) string {
		return kind + "/" + identity(append(of, b.narrowed()...)...) + "/" + b.window(at)
	}
	switch b.Per {
	case BudgetPerWork:
		return key("work", string(c.work))
	case BudgetPerScope:
		if b.IncludeChildren {
			return key("scope", string(b.ScopeID))
		}
		return key("scope", string(c.scope))
	case BudgetPerPerson:
		// A person's use in one scope is a count of its own.
		return key("person", strings.ToLower(c.person), string(b.ScopeID))
	}
	if b.Binding != "" {
		return key("all")
	}
	return "all/" + b.window(at)
}

// countedPerson is somebody a budget on each person has counted: who they are,
// and what their source calls them when it said.
type countedPerson struct {
	Person string `json:"person"`
	Name   string `json:"name,omitempty"`
}

// peoplePrefix is where the people b counts in the window of at are kept.
func (b Budget) peoplePrefix(at time.Time) string {
	return b.window(at) + "/" + identity(append([]string{string(b.ScopeID)}, b.narrowed()...)...) + "/"
}

// countPersonInTx keeps whom a charge to c counts against b, a budget Per
// person. The first of a window drops those of the windows before it: who they
// were is kept only for as long as it is shown, and until Work they asked for is
// erased (forgetCountedInTx).
func (b Budget) countPersonInTx(tx storage.Tx, now time.Time, c charged) error {
	key := b.peoplePrefix(now) + identity(strings.ToLower(c.person))
	var was countedPerson
	err := getJSON(tx, budgetPeopleNamespace, key, &was)
	known := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	next := countedPerson{Person: c.person, Name: was.Name}
	w, err := tx.Work(c.work)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	// A display names its own source's people, and somebody else may have
	// asked, such as an operator who claimed another's issue by hand.
	if kind, _, _ := strings.Cut(c.person, ":"); w.Display != nil && strings.HasPrefix(w.Kind, kind+".") {
		next.Name = cmp.Or(w.Display.Requester, next.Name)
	}
	if known && next == was {
		return nil
	}
	if !known && b.Period != "" {
		rows, err := tx.List(budgetPeopleNamespace, b.Period+"-")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if strings.HasPrefix(row.Key, b.window(now)+"/") {
				continue
			}
			if err = tx.Delete(budgetPeopleNamespace, row.Key); err != nil {
				return err
			}
		}
	}
	return putJSON(tx, budgetPeopleNamespace, key, next)
}

// forgetCountedInTx takes person's name out of what budgets on each person count,
// as erasing Work they asked for does. What they used still counts, and they are
// named again once they use something more.
func forgetCountedInTx(tx storage.Tx, person string) error {
	if person == "" {
		return nil
	}
	rows, err := tx.List(budgetPeopleNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var p countedPerson
		if err = json.Unmarshal(row.Value, &p); err != nil {
			return err
		}
		if !domain.SamePerson(p.Person, person) {
			continue
		}
		if err = tx.Delete(budgetPeopleNamespace, row.Key); err != nil {
			return err
		}
	}
	return nil
}

// Describe is the budget in words: "10 usd per Work per day".
func (b Budget) Describe() string {
	s := formatAmount(b.Max) + " " + b.Unit
	where := ""
	if b.ScopeID != "" {
		where = " (" + string(b.ScopeID) + ")"
		if b.IncludeChildren {
			where = " (" + string(b.ScopeID) + " and the scopes below it)"
		}
	}
	switch {
	case b.Per == BudgetPerWork:
		s += " per Work"
	case b.Per == BudgetPerScope && b.IncludeChildren:
		s += " across " + string(b.ScopeID) + " and the scopes below it"
	case b.Per == BudgetPerScope:
		s += " per scope" + where
	case b.Per == BudgetPerPerson:
		s += " per person" + where
	default:
		s += " across every scope"
	}
	if b.Binding != "" {
		s += " on the " + b.Binding + " binding"
	}
	return s + b.perPeriod()
}

func (b Budget) perPeriod() string {
	if b.Period == "" {
		return ""
	}
	return " per " + b.Period
}

func formatAmount(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ledger is the units charged to one ledger window, and under uncountedKey the
// turns a unit has nothing of.
type ledger map[string]float64

// uncountedKey is where a ledger counts the turns that reported tokens and no
// amount in a unit, as a turn whose price isn't known gives no cost. A budget in
// that unit counts nothing for them, and says how many there were (#1949). It is
// no unit's name (extension.UnitPattern).
func uncountedKey(unit string) string { return "no " + unit }

// uncounted is how many of the turns gave no amount in a unit, each turn the
// units it gave one in. Every turn with tokens has some, and core counts its own
// units itself.
func uncounted(turns [][]string, unit string) int {
	if unit == "tokens" || slices.Contains(extension.ReservedUnits, unit) {
		return 0
	}
	n := 0
	for _, units := range turns {
		if !slices.Contains(units, unit) {
			n++
		}
	}
	return n
}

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
	Binding string             `json:"binding,omitempty"`
	Amounts map[string]float64 `json:"amounts"`
	// Turns are the units each turn that reported tokens gave an amount in.
	Turns [][]string `json:"turns,omitempty"`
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
	var turns [][]string
	if _, landed := delta["tokens"]; landed && state.Result != nil {
		turns = [][]string{slices.Sorted(maps.Keys(state.Result.Usage.Amounts()))}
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
	p := pendingUsage{WorkID: state.WorkID, ScopeID: state.ScopeID, Binding: state.Binding.Name, Amounts: map[string]float64{}}
	if err := getJSON(tx, budgetPendingNamespace, key, &p); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if p.Amounts == nil {
		p.Amounts = map[string]float64{}
	}
	for unit, v := range delta {
		p.Amounts[unit] += v
	}
	p.Turns = append(p.Turns, turns...)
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
		c := charged{work: p.WorkID, scope: p.ScopeID, binding: p.Binding}
		if c.chain, err = budgetChainInTx(tx, budgets, p.ScopeID); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if slices.ContainsFunc(budgets, func(b Budget) bool { return b.Per == BudgetPerPerson }) {
			w, err := tx.Work(p.WorkID)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			c.person = w.RequestedBy
		}
		if err = chargeInTx(tx, now, budgets, c, p.Amounts, p.Turns); err != nil {
			return err
		}
		if err = tx.Delete(budgetPendingNamespace, row.Key); err != nil {
			return err
		}
	}
	return nil
}

// chargeInTx adds amounts to every ledger an applicable budget keeps, with the
// turns that gave none in the budget's unit, and accepts the events of the
// thresholds the charge crosses.
func chargeInTx(tx storage.Tx, now time.Time, budgets []Budget, c charged, amounts map[string]float64, turns [][]string) error {
	if len(amounts) == 0 {
		return nil
	}
	budgets = c.budgets(budgets)
	before := map[string]ledger{}
	without := map[string]map[string]int{}
	var keys []string
	for _, b := range budgets {
		key := b.ledgerKey(c, now)
		if n := uncounted(turns, b.Unit); n > 0 {
			if without[key] == nil {
				without[key] = map[string]int{}
			}
			without[key][b.Unit] = n
		}
		if _, ok := before[key]; ok {
			continue
		}
		if b.Per == BudgetPerPerson {
			if err := b.countPersonInTx(tx, now, c); err != nil {
				return err
			}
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
		for unit, n := range without[key] {
			after[uncountedKey(unit)] += float64(n)
		}
		if err := putJSON(tx, budgetLedgerNamespace, key, after); err != nil {
			return err
		}
	}
	for _, b := range budgets {
		v, ok := amounts[b.Unit]
		if !ok || v <= 0 {
			continue
		}
		key := b.ledgerKey(c, now)
		used := before[key][b.Unit]
		next := used + v
		if b.WarnAt > 0 && used < b.Max*b.WarnAt && next >= b.Max*b.WarnAt && next < b.Max {
			if err := budgetEventInTx(tx, now, "warning", b, key, next, c); err != nil {
				return err
			}
		}
		if used < b.Max && next >= b.Max {
			if err := budgetEventInTx(tx, now, "exceeded", b, key, next, c); err != nil {
				return err
			}
		}
	}
	return nil
}

// BudgetNotice is the data of a core.budget.warning or core.budget.exceeded
// Event (schema core.budget.v1). It doesn't name the person whose budget it
// is: the Event is no Work's, so erasing the Work would leave their name in it.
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
	// Binding is the one binding whose turns the budget counts, if it names one.
	Binding string `json:"binding,omitempty"`
	Budget  string `json:"budget"`
}

// budgetEventInTx accepts a routable root Event in the Work's scope that a
// budget's threshold was crossed. It names the Work in its data rather than
// addressing it, so it never becomes the Work's own input. One per ledger
// window, kind, limit and scope: raising the limit can fire it again.
func budgetEventInTx(tx storage.Tx, now time.Time, kind string, b Budget, key string, used float64, c charged) error {
	window := key[strings.LastIndex(key, "/")+1:]
	data, _ := json.Marshal(BudgetNotice{Unit: b.Unit, Per: b.Per, Period: b.Period, Window: window, Max: b.Max, WarnAt: b.WarnAt, Used: used, WorkID: c.work, ScopeID: c.scope, Binding: b.Binding, Budget: b.Describe()})
	// The scope is part of the identity: a budget across every scope
	// notifies each scope that crosses it, in that scope.
	delivery := kind + "/" + identity(key, b.Unit, formatAmount(b.Max), string(c.scope))
	e := domain.Event{ID: domain.ID("budget-" + delivery), Type: "core.budget." + kind, Source: "core.budget", DeliveryID: delivery, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.budget.v1", Data: data}}
	_, _, err := AcceptInTx(tx, c.scope, e)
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
// new execution. binding is the one the turn runs on.
func admitBudgetInTx(tx storage.Tx, now time.Time, budgets []Budget, w domain.Work, binding string, newAttempt bool) (held bool, err error) {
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
	c, err := chargedForInTx(tx, budgets, w, binding)
	if err != nil {
		return false, err
	}
	var over []overBudget
	for _, b := range c.budgets(budgets) {
		l, err := ledgerInTx(tx, b.ledgerKey(c, now))
		if err != nil {
			return false, err
		}
		if used := l[b.Unit]; used >= b.Max {
			over = append(over, overBudget{b, used})
		}
	}
	// A release's pass never carries a turn past a pinned budget.
	if len(over) > 0 && (!passed || slices.ContainsFunc(over, func(o overBudget) bool { return o.overPinned(o.Used) })) {
		return true, holdOverBudgetInTx(tx, now, w, c, over)
	}
	counted := map[string]float64{"turns": 1}
	if newAttempt {
		counted["attempts"] = 1
	}
	return false, chargeInTx(tx, now, budgets, c, counted, nil)
}

// PersonBudgetHold is what a budget hold says when a budget of the person who
// asked for the Work (domain.Work.RequestedBy) is used up: that limit, as "50
// usd per month", and when its count starts again, nil for one that never does.
// The hold stays past then, as every budget hold does.
type PersonBudgetHold struct {
	Limit    string     `json:"limit"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// holdOverBudgetInTx holds Work over its budgets: a core.budget.held control
// Event addressed to the Work records it in its history, the hold carries
// the reason, and each budget's exceeded notice is accepted if it has not
// been (a limit lowered below what was already used crosses nothing).
func holdOverBudgetInTx(tx storage.Tx, now time.Time, w domain.Work, c charged, over []overBudget) error {
	sort.Slice(over, func(i, j int) bool { return over[i].Describe() < over[j].Describe() })
	var parts []string
	var own *PersonBudgetHold
	for _, o := range over {
		used := formatAmount(o.Used) + " " + o.Unit + " used"
		if o.Per == BudgetPerPerson {
			used += " by " + c.person
			limit := formatAmount(o.Max) + " " + o.Unit + o.perPeriod()
			if own == nil {
				own = &PersonBudgetHold{Limit: limit}
			} else {
				own.Limit += " and " + limit
			}
			// With several, it is over one of them until the last starts again.
			if _, to := o.span(now); !to.IsZero() && (own.ResetsAt == nil || to.After(*own.ResetsAt)) {
				own.ResetsAt = &to
			}
		}
		parts = append(parts, used+" of "+o.Describe())
		if err := budgetEventInTx(tx, now, "exceeded", o.Budget, o.ledgerKey(c, now), o.Used, c); err != nil {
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
	if err = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: accepted.Event.ID, Reason: reason, At: now.UTC(), Kind: HoldKindBudget, Person: own, Binding: c.binding}); err != nil {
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
	// Unseen says that a count takes in the use of a scope below the budget's
	// that the reader doesn't see, so it is the caller's to withhold.
	Unseen bool
}

// BudgetCount is one of the counts a budget keeps: a Work's, a scope's (WorkID
// is empty), a person's (Person alone is set) or that of every scope (none is).
type BudgetCount struct {
	ScopeID, WorkID domain.ID
	// Person is whose the count is (domain.Work.RequestedBy), and Name what
	// their source calls them, when it said.
	Person, Name string
	// Display is what the Work is, in its source's words.
	Display *domain.WorkDisplay
	Used    float64
	// Uncounted is how many turns reported tokens and no amount in the budget's
	// unit, so that Used has nothing of them.
	Uncounted int
}

// budgetCounts is the most counts BudgetUsage gives of one budget.
const budgetCounts = 10

// peopleInTx are those b, a budget Per person, counts now: person alone, whether
// or not they have used anything, or, for "", everybody it has counted and who
// has it rather than a budget of their own.
func (b Budget) peopleInTx(tx storage.Tx, now time.Time, all []Budget, person string) ([]BudgetCount, error) {
	if person != "" {
		var known countedPerson
		err := getJSON(tx, budgetPeopleNamespace, b.peoplePrefix(now)+identity(strings.ToLower(person)), &known)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		return []BudgetCount{{Person: cmp.Or(known.Person, person), Name: known.Name}}, nil
	}
	rows, err := tx.List(budgetPeopleNamespace, b.peoplePrefix(now))
	if err != nil {
		return nil, err
	}
	var out []BudgetCount
	for _, row := range rows {
		var p countedPerson
		if err = json.Unmarshal(row.Value, &p); err != nil {
			return nil, err
		}
		if b.isFor(p.Person, all) {
			out = append(out, BudgetCount{Person: p.Person, Name: p.Name})
		}
	}
	return out, nil
}

// SpansScopes reports whether one of the budget's counts takes in every scope's
// use.
func (b Budget) SpansScopes() bool {
	return b.Per == BudgetPerAll || b.Per == BudgetPerPerson && b.ScopeID == ""
}

// Budgets reports how much of each budget is used, of the scopes sees allows:
// a budget of another scope is left out. A count that takes in every scope
// (SpansScopes) is there whoever asks, so it is the caller's to withhold. With
// person it reports only the budgets that person has as one, each with their
// count.
func (s *Scheduler) Budgets(ctx context.Context, sees func(domain.ID) bool, person string) (out []BudgetUsage, err error) {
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
		chains := map[domain.ID][]domain.ID{}
		for _, sc := range scopes {
			if chains[sc.ID], err = budgetChainInTx(tx, s.options.Budgets, sc.ID); err != nil {
				return err
			}
		}
		for _, b := range s.options.Budgets {
			if b.ScopeID != "" && !sees(b.ScopeID) || person != "" && (b.Per != BudgetPerPerson || !b.isFor(person, s.options.Budgets)) {
				continue
			}
			var counts []BudgetCount
			switch b.Per {
			case BudgetPerWork:
				for _, w := range works {
					if b.covers(w.ScopeID, chains[w.ScopeID]) && sees(w.ScopeID) {
						counts = append(counts, BudgetCount{ScopeID: w.ScopeID, WorkID: w.ID, Display: w.Display})
					}
				}
			case BudgetPerScope:
				if b.IncludeChildren {
					counts = []BudgetCount{{ScopeID: b.ScopeID}}
					break
				}
				for _, sc := range scopes {
					if !b.covers(sc.ID, nil) || !sees(sc.ID) {
						continue
					}
					// A scope the configuration no longer has starts nothing.
					if state, err := ScopeStateInTx(tx, sc.ID); err != nil {
						return err
					} else if state != ScopeRemoved {
						counts = append(counts, BudgetCount{ScopeID: sc.ID})
					}
				}
			case BudgetPerPerson:
				if counts, err = b.peopleInTx(tx, now, s.options.Budgets, cmp.Or(person, b.Person)); err != nil {
					return err
				}
			default:
				counts = []BudgetCount{{}}
			}
			for i := range counts {
				l, err := ledgerInTx(tx, b.ledgerKey(charged{work: counts[i].WorkID, scope: counts[i].ScopeID, person: counts[i].Person}, now))
				if err != nil {
					return err
				}
				counts[i].Used, counts[i].Uncounted = l[b.Unit], int(l[uncountedKey(b.Unit)])
			}
			// A budget that keeps many counts names those with something in them.
			if b.Per == BudgetPerWork || b.Per == BudgetPerScope && b.ScopeID == "" || b.Per == BudgetPerPerson && cmp.Or(person, b.Person) == "" {
				counts = slices.DeleteFunc(counts, func(c BudgetCount) bool { return c.Used <= 0 && c.Uncounted == 0 })
			}
			slices.SortStableFunc(counts, func(x, y BudgetCount) int {
				return cmp.Or(cmp.Compare(y.Used, x.Used), cmp.Compare(y.Uncounted, x.Uncounted))
			})
			u := BudgetUsage{Budget: b, Counts: counts}
			u.Unseen = b.IncludeChildren && b.Per != BudgetPerWork && slices.ContainsFunc(scopes, func(sc domain.Scope) bool {
				return b.covers(sc.ID, chains[sc.ID]) && !sees(sc.ID)
			})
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
