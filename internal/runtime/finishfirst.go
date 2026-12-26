package runtime

import (
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Finish first (#1220) makes a scope finish what it has started before it
// starts anything new. In a scope SchedulerOptions.FinishFirst names, and
// its descendants, Work that has never had a turn waits while started Work
// there has unread input that could run now. It is worked out afresh by each
// pass of starts, from what the pass reads anyway, and places no hold: when
// the started Work has caught up, or can't run, new Work starts.
//
// It orders Work for GlobalPool's slots. Work whose input goes to an
// executor with a pool of its own (a job) neither counts nor waits, and a
// job's attempt doesn't make Work started. Standing Work, and children of
// it, neither count nor wait either. Any other child Work is part of its
// parent, which has started: it counts and never waits.

// finishFirstPassNamespace holds, per Work, the operator's release that lets
// its first attempt start past finish first.
const finishFirstPassNamespace = "core.finish_first.pass"

// StartOrder is what one pass of starts should claim (StartOrderInTx). A
// host claims Ready in order, tells Settle how each claim went, and leaves
// Work with Behind above zero until it has tried the rest.
type StartOrder struct {
	// Ready is the Work with unread input, in the order to claim it. Held is
	// such Work that is held, so no claim would start it, in the same order,
	// Inactive such Work, held or not, whose scope isn't active, Failed such
	// Work whose input is all what its last failed attempt left for a retry
	// that isn't due, and Idle the ready Work with no unread input.
	Ready, Held, Inactive, Failed, Idle []domain.ID
	// orders is the Work a finish-first scope applies to, and places where
	// each Work with unread input comes in the order.
	orders map[domain.ID]finishFirstWork
	places map[domain.ID]startPlace
	// unread counts, per finish-first scope, the started Work with unread
	// input, by the scope whose limit refused its claim ("" when none did,
	// or a pool's did).
	unread map[domain.ID]map[domain.ID]int
}

// finishFirstWork is Work a finish-first scope applies to.
type finishFirstWork struct {
	// root is the outermost finish-first scope over the Work, which covers
	// any within it. chain is the Work's scope chain.
	root    domain.ID
	chain   []domain.ID
	started bool
}

// Behind is how many started Work new Work waits for: zero for Work that
// may start. Started Work held back by the limit of a scope the new Work
// isn't in doesn't count, because its slot is no use to it.
func (o *StartOrder) Behind(work domain.ID) int {
	f, ok := o.orders[work]
	if !ok || f.started {
		return 0
	}
	unread := o.unread[f.root]
	n := unread[""]
	for _, scope := range f.chain {
		n += unread[scope]
	}
	return n
}

// Settle records how the claim of work went. Started Work goes on counting
// only while a capacity limit is all that holds it back: claimed, its input
// is read, and refused for anything else (a hold placed since, a retry's
// backoff, a budget, a binding that is gone) it can't run now, so it holds up
// nothing.
func (o *StartOrder) Settle(work domain.ID, err error) {
	f, ok := o.orders[work]
	if !ok || !f.started {
		return
	}
	delete(o.orders, work)
	o.unread[f.root][""]--
	var full *CapacityError
	if errors.As(err, &full) {
		o.unread[f.root][full.Scope]++
	}
}

// finishFirstRoot is the outermost finish-first scope of a scope chain, or "".
func (s *Scheduler) finishFirstRoot(chain []domain.ID) (root domain.ID) {
	for _, scope := range chain {
		if s.options.FinishFirst[scope] {
			root = scope
		}
	}
	return root
}

// takesTurn reports whether input for binding in scope goes to an executor
// that takes GlobalPool's slots. A binding that is gone takes none.
func (s *Scheduler) takesTurn(tx storage.Tx, scope domain.ID, binding string) (bool, error) {
	b, err := effectiveBinding(tx, scope, binding)
	if errors.Is(err, extension.ErrInvalid) {
		return false, nil
	}
	return err == nil && s.pool(b.Executor) == GlobalPool, err
}

// hadTurnInTx reports whether Work has had an attempt other than a job's. It
// reads the attempts only of Work whose latest one was a job, from the first
// until it finds one that wasn't.
func (s *Scheduler) hadTurnInTx(tx storage.Tx, w domain.Work) (bool, error) {
	if w.LatestExecutor == "" || s.pool(w.LatestExecutor) == GlobalPool {
		return w.LatestExecutor != "", nil
	}
	q := storage.ExecutionQuery{WorkID: w.ID, Order: storage.ExecutionAttempt, Limit: 20}
	for {
		xs, err := tx.QueryExecutions(q)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(xs, func(x domain.Execution) bool { return s.pool(x.Executor) == GlobalPool }) {
			return true, nil
		}
		if len(xs) < q.Limit {
			return false, nil
		}
		last := storage.KeyOf(xs[len(xs)-1])
		q.After = &last
	}
}

// finishFirstWaitsInTx reports whether finish first can make Work wait: it is
// new, in a finish-first scope, with input for a turn and no release past it.
func (s *Scheduler) finishFirstWaitsInTx(tx storage.Tx, w domain.Work) (bool, error) {
	if len(s.options.FinishFirst) == 0 || w.State != domain.WorkReady || w.ParentID != "" || s.options.WorkKinds[w.Kind].Standing {
		return false, nil
	}
	chain, err := scopeChain(tx, w.ScopeID)
	if err != nil || s.finishFirstRoot(chain) == "" {
		return false, err
	}
	if had, err := s.hadTurnInTx(tx, w); err != nil || had {
		return false, err
	}
	if _, err = tx.Get(finishFirstPassNamespace, identity(string(w.ID))); !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	inputs, err := PendingInputsInTx(tx, w.ID)
	if err != nil || len(inputs) == 0 {
		return false, err
	}
	return s.takesTurn(tx, w.ScopeID, inputs[0].Binding)
}

// passedByInTx is how much started Work a release past finish first puts w
// ahead of: started Work of w's finish-first scope that comes after w in the
// order of starts, and that a limit w's start would take a place of holds
// back now. Without the release w would wait for all of it.
func (s *Scheduler) passedByInTx(tx storage.Tx, w domain.Work) (n int, err error) {
	works, err := tx.LiveWorks()
	if err != nil {
		return 0, err
	}
	order, err := s.StartOrderInTx(tx, works)
	if err != nil {
		return 0, err
	}
	chain, err := scopeChain(tx, w.ScopeID)
	if err != nil {
		return 0, err
	}
	place, ok := order.places[w.ID]
	root := s.finishFirstRoot(chain)
	if !ok || root == "" {
		return 0, nil
	}
	slots, err := heldSlotsInTx(tx)
	if err != nil {
		return 0, err
	}
	for _, other := range works {
		f, ok := order.orders[other.ID]
		if !ok || !f.started || f.root != root || order.places[other.ID].compare(place) < 0 {
			continue
		}
		finishing, err := s.finishingTurnInTx(tx, other, f.chain)
		if err != nil {
			return 0, err
		}
		// Finish first applies only to Work that takes GlobalPool's slots,
		// which an executor in no pool does.
		_, err = s.capacityFor(slots, other.ID, f.chain, "", "", finishing)
		var full *CapacityError
		if errors.As(err, &full) && (full.Scope == "" || slices.Contains(chain, full.Scope)) {
			n++
		}
	}
	return n, nil
}

// passFinishFirstInTx lets Work's first attempt start past finish first.
func passFinishFirstInTx(tx storage.Tx, work, release domain.ID) error {
	return putJSON(tx, finishFirstPassNamespace, identity(string(work)), release)
}

// finishFirstReader sorts the ready Work of one pass into started and new.
// It lists the holds and the releases once each, and only when a
// finish-first scope has new Work.
type finishFirstReader struct {
	s     *Scheduler
	tx    storage.Tx
	live  map[domain.ID]domain.Work
	turns map[[2]string]bool
	// free is the new Work that doesn't wait: held (its claim says so) or
	// released past finish first.
	free map[string]bool
}

func (s *Scheduler) finishFirstReader(tx storage.Tx, works []domain.Work) *finishFirstReader {
	r := &finishFirstReader{s: s, tx: tx, live: make(map[domain.ID]domain.Work, len(works)), turns: map[[2]string]bool{}}
	for _, w := range works {
		r.live[w.ID] = w
	}
	return r
}

// read is what finish first makes of w, whose oldest unread input goes to
// binding; false when it neither counts nor waits.
func (r *finishFirstReader) read(w domain.Work, chain []domain.ID, binding string) (finishFirstWork, bool, error) {
	f := finishFirstWork{root: r.s.finishFirstRoot(chain), chain: chain}
	if f.root == "" {
		return f, false, nil
	}
	top, seen := w, map[domain.ID]bool{}
	for !seen[top.ID] {
		seen[top.ID] = true
		if r.s.options.WorkKinds[top.Kind].Standing {
			return f, false, nil
		}
		if parent, ok := r.live[top.ParentID]; ok {
			top = parent
		}
	}
	key := [2]string{string(w.ScopeID), binding}
	turn, ok := r.turns[key]
	if !ok {
		var err error
		if turn, err = r.s.takesTurn(r.tx, w.ScopeID, binding); err != nil {
			return f, false, err
		}
		r.turns[key] = turn
	}
	if !turn {
		return f, false, nil
	}
	f.started = w.ParentID != ""
	if !f.started {
		var err error
		if f.started, err = r.s.hadTurnInTx(r.tx, w); err != nil {
			return f, false, err
		}
	}
	if f.started {
		return f, true, nil
	}
	if r.free == nil {
		r.free = map[string]bool{}
		for _, ns := range []string{holdNamespace, finishFirstPassNamespace} {
			rows, err := r.tx.List(ns, "")
			if err != nil {
				return f, false, err
			}
			for _, row := range rows {
				r.free[row.Key] = true
			}
		}
	}
	return f, !r.free[identity(string(w.ID))], nil
}
