package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Plan usage (#1405). A turn on a plan is told on the way how much of the plan
// is used (extension.Result.Plan). The latest reading is kept for the account
// the turn signed in with, the one a usage limit is kept for (usagelimit.go),
// so that somebody deciding what to start next can see what is left. It is for
// people and agents to read: nothing here holds, slows or refuses any Work, and
// nothing asks a provider for a figure.
//
// A reading is one account's, and says nothing of its credential, so who may
// see it follows the bindings that sign in with the account. They are asked
// each time (extension.AccountExecutor), as only that shows a credential was
// replaced: a reading whose account no binding is on is shown to nobody, and
// ForgetPlanUsage deletes it.

const (
	// planNamespace holds each account's latest reading (planReading).
	planNamespace = "core.plan.usage"

	// planAsks is how many bindings are asked for their account at once, and
	// planAskTimeout how long all of them have to answer.
	planAsks       = 8
	planAskTimeout = 15 * time.Second

	// UnknownPlanWindow is what a limit its executor has no name for is
	// called: what it counts isn't known, so nothing is guessed.
	UnknownPlanWindow = "another limit on this plan"
)

// planReading is the latest reading of an account's plan.
type planReading struct {
	Executor  string              `json:"executor"`
	AccountID string              `json:"account_id"`
	Usage     extension.PlanUsage `json:"usage"`
}

func planKey(executor, account string) string { return identity(executor, account) }

// live is the reading's windows that haven't ended by now.
func (r planReading) live(now time.Time) []extension.PlanWindow {
	return slices.DeleteFunc(slices.Clone(r.Usage.Windows), func(w extension.PlanWindow) bool { return w.Over(r.Usage.ReadAt, now) })
}

// PlanBinding is a binding that signs in with an account, in a scope that uses
// it. A scope that inherits it isn't listed too, unless it is on another
// account there than in the scope above, or that one isn't shown.
type PlanBinding struct {
	ScopeID domain.ID
	Name    string
}

// PlanAccount is how much of an account's plan was used when a turn on it was
// last told.
type PlanAccount struct {
	// Name is what a person knows the account by, and Agent what a sentence
	// calls the agent that signs in with it.
	Name, Agent, Executor string
	Bindings              []PlanBinding
	ReadAt                time.Time
	// Windows are the plan's limits, but for those that have reset since.
	Windows []extension.PlanWindow
}

// notePlanUsage keeps what the turn of ref's attempt was told of its account's
// plan, unless something later is known. The turn's result doesn't depend on
// it, so it isn't fenced by the lease: a turn that was stopped read it all the
// same.
func (s *Scheduler) notePlanUsage(ctx context.Context, ref domain.LeaseRef, told *extension.PlanUsage) error {
	if told == nil {
		return nil
	}
	usage, ok := told.Clean(s.now())
	if !ok {
		return nil
	}
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		if state.Epoch != ref.Epoch || state.Account == nil {
			return nil
		}
		key := planKey(state.Executor, state.Account.ID)
		var before planReading
		if err = getJSON(tx, planNamespace, key, &before); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err == nil && !usage.ReadAt.After(before.Usage.ReadAt) {
			return nil
		}
		return putJSON(tx, planNamespace, key, planReading{Executor: state.Executor, AccountID: state.Account.ID, Usage: usage})
	})
}

func planReadingsInTx(tx storage.Tx) (map[string]planReading, error) {
	rows, err := tx.List(planNamespace, "")
	if err != nil {
		return nil, err
	}
	out := make(map[string]planReading, len(rows))
	for _, row := range rows {
		var r planReading
		if err = json.Unmarshal(row.Value, &r); err != nil {
			return nil, err
		}
		out[row.Key] = r
	}
	return out, nil
}

// planBinding is a binding to ask for its account.
type planBinding struct {
	PlanBinding
	state AttemptState
	work  domain.Work
	// above is the nearest scope shown above this one, when the binding is
	// the same there, and "" otherwise.
	above domain.ID
}

// planBindingsInTx are the bindings, on one of executors, that each scope sees
// shows can start Work on, its own and those it inherits. Each scope is there
// for itself, as it may resolve an inherited binding's secrets to another
// credential. One that is disabled or removed keeps its row but starts nothing.
func (s *Scheduler) planBindingsInTx(tx storage.Tx, executors map[string]bool, sees func(domain.ID) bool) ([]planBinding, error) {
	scopes, err := tx.ListScopes()
	if err != nil {
		return nil, err
	}
	var out []planBinding
	for _, scope := range scopes {
		if !sees(scope.ID) {
			continue
		}
		if state, err := ScopeStateInTx(tx, scope.ID); err != nil {
			return nil, err
		} else if state != ScopeActive {
			continue
		}
		chain, err := scopeChain(tx, scope.ID)
		if err != nil {
			return nil, err
		}
		above := domain.ID("")
		if i := slices.IndexFunc(chain[1:], sees); i >= 0 {
			above = chain[1+i]
		}
		seen := map[string]bool{}
		for _, id := range chain {
			level, err := tx.Scope(id)
			if err != nil {
				return nil, err
			}
			for _, b := range level.Bindings {
				if seen[b.Name] {
					continue
				}
				seen[b.Name] = true
				if !executors[b.Executor] {
					continue
				}
				work := domain.Work{ScopeID: scope.ID}
				state, ok, err := s.nextStartInTx(tx, work, b.Name)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				p := planBinding{PlanBinding: PlanBinding{scope.ID, b.Name}, state: state, work: work}
				if above != "" {
					up, ok, err := s.nextStartInTx(tx, domain.Work{ScopeID: above}, b.Name)
					if err != nil {
						return nil, err
					}
					if ok && reflect.DeepEqual(up.Binding, state.Binding) {
						p.above = above
					}
				}
				out = append(out, p)
			}
		}
	}
	slices.SortFunc(out, func(a, b planBinding) int {
		return strings.Compare(string(a.ScopeID)+"\x00"+a.Name, string(b.ScopeID)+"\x00"+b.Name)
	})
	return out, nil
}

// planAccounts asks each binding for its account, a few at a time.
func (s *Scheduler) planAccounts(ctx context.Context, bindings []planBinding) []cachedAccount {
	ctx, cancel := context.WithTimeout(ctx, planAskTimeout)
	defer cancel()
	out := make([]cachedAccount, len(bindings))
	slots := make(chan struct{}, planAsks)
	var wg sync.WaitGroup
	for i, b := range bindings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			out[i] = s.cachedAccount(ctx, b.state, b.work)
		}()
	}
	wg.Wait()
	return out
}

// PlanUsage is the latest reading of each account that a binding in the scopes
// sees shows signs in with, for those that have one: an account whose provider
// gives no figures, an API key's say, isn't there. Neither the account's name
// nor its bindings tell of a scope that isn't shown. Which account a binding is
// on may be up to accountKept old.
func (s *Scheduler) PlanUsage(ctx context.Context, sees func(domain.ID) bool) ([]PlanAccount, error) {
	readings := map[string]planReading{}
	var bindings []planBinding
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		clear(readings)
		bindings = nil
		all, err := planReadingsInTx(tx)
		if err != nil {
			return err
		}
		executors := map[string]bool{}
		for key, r := range all {
			if r.Usage.Windows = r.live(s.now()); len(r.Usage.Windows) > 0 {
				readings[key], executors[r.Executor] = r, true
			}
		}
		if len(readings) == 0 {
			return nil
		}
		bindings, err = s.planBindingsInTx(tx, executors, sees)
		return err
	}); err != nil {
		return nil, err
	}
	accounts := s.planAccounts(ctx, bindings)
	on := map[PlanBinding]string{}
	for i, c := range accounts {
		if c.ok {
			on[bindings[i].PlanBinding] = planKey(bindings[i].state.Executor, c.account.ID)
		}
	}
	var out []PlanAccount
	at := map[string]int{}
	for i, c := range accounts {
		b := bindings[i]
		key := on[b.PlanBinding]
		r, ok := readings[key]
		if !c.ok || !ok {
			continue
		}
		if b.above != "" && on[PlanBinding{b.above, b.Name}] == key {
			continue
		}
		n, listed := at[key]
		if !listed {
			n, at[key] = len(out), len(out)
			agent := c.account.Agent
			if agent == "" {
				agent = b.state.Executor
			}
			out = append(out, PlanAccount{Name: c.account.Name, Agent: agent, Executor: b.state.Executor, ReadAt: r.Usage.ReadAt, Windows: r.Usage.Windows})
		}
		out[n].Bindings = append(out[n].Bindings, b.PlanBinding)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b PlanAccount) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// planSweep is whether ForgetPlanUsage has looked for unused accounts since a
// credential or the config last changed.
type planSweep struct{ looked atomic.Bool }

// ForgetPlanUsage deletes the readings nobody is shown any more: those whose
// every window has reset, and those whose account no binding signs in with.
//
// Finding the unused resolves secrets, which may run a command of the
// operator's, so it isn't done each time: once for each scheduler, which a
// config applied makes anew, and again after RecheckLimitsNow. A credential
// replaced where the host can't see it, or a binding that couldn't be asked,
// leaves a reading that is shown to nobody until its windows reset. A host runs
// it off its loop.
func (s *Scheduler) ForgetPlanUsage(ctx context.Context) (forgot int, err error) {
	var readings map[string]planReading
	var bindings []planBinding
	look := s.plans.looked.CompareAndSwap(false, true)
	defer func() {
		if look && err != nil {
			s.plans.looked.Store(false)
		}
	}()
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (err error) {
		bindings = nil
		if readings, err = planReadingsInTx(tx); err != nil || len(readings) == 0 || !look {
			return err
		}
		executors := map[string]bool{}
		for _, r := range readings {
			executors[r.Executor] = true
		}
		bindings, err = s.planBindingsInTx(tx, executors, func(domain.ID) bool { return true })
		return err
	}); err != nil || len(readings) == 0 {
		return 0, err
	}
	used, unsure := map[string]bool{}, map[string]bool{}
	for i, c := range s.planAccounts(ctx, bindings) {
		executor := bindings[i].state.Executor
		if c.ok {
			used[planKey(executor, c.account.ID)] = true
		} else {
			unsure[executor] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var gone []string
	for key, r := range readings {
		if len(r.live(s.now())) == 0 || look && !used[key] && !unsure[r.Executor] {
			gone = append(gone, key)
		}
	}
	if len(gone) == 0 {
		return 0, nil
	}
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		forgot = 0
		for _, key := range gone {
			var now planReading
			err := getJSON(tx, planNamespace, key, &now)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			// A turn may have ended on it meanwhile.
			if now.Usage.ReadAt.After(readings[key].Usage.ReadAt) {
				continue
			}
			if err = tx.Delete(planNamespace, key); err != nil {
				return err
			}
			forgot++
		}
		return nil
	})
	return forgot, err
}
