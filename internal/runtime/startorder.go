package runtime

import (
	"cmp"
	"context"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// StartFirst names Work an operator wants started before the rest: Work in
// a scope or its descendants, Work whose oldest unread input a binding
// takes, or both. An empty field matches any.
type StartFirst struct {
	Scope   domain.ID
	Binding string
}

// startPlace is where Work comes in the order of starts: by the StartFirst
// entry it matches, then by when its oldest unread input was accepted.
type startPlace struct {
	id    domain.ID
	rank  int
	since uint64
}

func (a startPlace) compare(b startPlace) int {
	return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.since, b.since), cmp.Compare(a.id, b.id))
}

// StartOrderInTx splits the ready Work of works into the Work with unread
// input, in the order a pass of starts should claim it, the held Work, which
// no claim would start, in that same order, the Work whose scope isn't
// active and the Work with nothing but what its last failure put back, which
// start nothing either, and the idle Work with no unread input, and says which
// new Work waits for started Work (Behind). The order is by the first
// StartFirst entry the Work matches, Work that matches none last, and then by
// when its oldest unread input was accepted. New input therefore joins behind
// what already waits, so while slots come free everything with no entry before
// it starts. It reads the queue, the holds and the failures once, and scopes
// only when an entry names one.
func (s *Scheduler) StartOrderInTx(tx storage.Tx, works []domain.Work) (*StartOrder, error) {
	queued, err := QueuedWorkInTx(tx)
	if err != nil {
		return nil, err
	}
	held, err := heldKeysInTx(tx)
	if err != nil {
		return nil, err
	}
	returned, err := returnedKeysInTx(tx)
	if err != nil {
		return nil, err
	}
	out := &StartOrder{orders: map[domain.ID]finishFirstWork{}, unread: map[domain.ID]map[domain.ID]int{}, places: map[domain.ID]startPlace{}}
	var order, waits []startPlace
	chains := map[domain.ID][]domain.ID{}
	chainOf := func(scope domain.ID) ([]domain.ID, error) {
		chain, ok := chains[scope]
		if !ok {
			var err error
			if chain, err = scopeChain(tx, scope); err != nil {
				return nil, err
			}
			chains[scope] = chain
		}
		return chain, nil
	}
	states := map[domain.ID]ScopeState{}
	var finish *finishFirstReader
	if len(s.options.FinishFirst) > 0 {
		finish = s.finishFirstReader(tx, works)
	}
	for _, w := range works {
		if w.State != domain.WorkReady {
			continue
		}
		oldest, ok := queued.Oldest(w.ID)
		if !ok {
			out.Idle = append(out.Idle, w.ID)
			continue
		}
		state, ok := states[w.ScopeID]
		if !ok {
			if state, err = ScopeStateInTx(tx, w.ScopeID); err != nil {
				return nil, err
			}
			states[w.ScopeID] = state
		}
		if state != ScopeActive {
			out.Inactive = append(out.Inactive, w.ID)
			continue
		}
		rank := len(s.options.StartFirst)
		for i, first := range s.options.StartFirst {
			if first.Binding != "" && first.Binding != oldest.Binding {
				continue
			}
			if first.Scope != "" {
				chain, err := chainOf(w.ScopeID)
				if err != nil {
					return nil, err
				}
				if !slices.Contains(chain, first.Scope) {
					continue
				}
			}
			rank = i
			break
		}
		place := startPlace{w.ID, rank, oldest.Sequence}
		out.places[w.ID] = place
		if held[identity(string(w.ID))] {
			waits = append(waits, place)
			continue
		}
		if key := identity(string(w.ID)); returned[key] > 0 && returned[key] == queued[key].count {
			out.Failed = append(out.Failed, w.ID)
			continue
		}
		order = append(order, place)
		if finish == nil {
			continue
		}
		chain, err := chainOf(w.ScopeID)
		if err != nil {
			return nil, err
		}
		f, ok, err := finish.read(w, chain, oldest.Binding)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out.orders[w.ID] = f
		if f.started {
			if out.unread[f.root] == nil {
				out.unread[f.root] = map[domain.ID]int{}
			}
			out.unread[f.root][""]++
		}
	}
	sorted := func(works []startPlace) (ids []domain.ID) {
		slices.SortFunc(works, startPlace.compare)
		for _, w := range works {
			ids = append(ids, w.id)
		}
		return ids
	}
	out.Ready, out.Held = sorted(order), sorted(waits)
	return out, nil
}

// pause gives way between two pieces of housekeeping (SchedulerOptions.Pause).
func (s *Scheduler) pause(ctx context.Context) error {
	if s.options.Pause == nil {
		return ctx.Err()
	}
	return s.options.Pause(ctx)
}
