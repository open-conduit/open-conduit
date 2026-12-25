package schedule

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Armer is the runtime's trusted timer control (runtime.Timers): arming a
// configured independent root with a calendar recurrence, and revisioned
// cancellation.
type Armer interface {
	ArmRecurrence(ctx context.Context, scope domain.ID, timer domain.Timer, expected domain.Revision, kind string, spec []byte) error
	Cancel(ctx context.Context, id domain.ID, expected domain.Revision) error
}

// Entry is one configured schedule entry in the current generation.
type Entry struct {
	Scope domain.ID
	// Enabled is the scope's effective enabled state. A disabled scope's
	// timers stay durable and untouched; their due Events resume on
	// re-enable (B05).
	Enabled  bool
	Settings Settings
	// name is the entry's name in its scope, which names its ingress.
	name string
}

// EnsureResult counts one reconciliation pass.
type EnsureResult struct {
	Armed, Rearmed, Cancelled, Kept int
	// Codes are safe per-timer failure codes; the next pass retries.
	Codes []string
}

// Ensure reconciles every schedule timer with the current generation, the
// reload behavior of 05-01: a new timed job gets its timer, an
// edited timing rearms (Desired), an unchanged one is left alone, a moved
// entry's timers fire in its new scope, and a timer whose job or entry was
// removed is cancelled while a run already going carries on. A moved job
// whose Work is still in another scope (workElsewhere) can't be triggered,
// so it has no timer and its code says why. Ensure is idempotent and
// restart-safe: timers are durable, so a pass after a crash repeats only what
// did not commit.
func Ensure(ctx context.Context, store storage.Store, now time.Time, armer Armer, entries []Entry) (EnsureResult, error) {
	var res EnsureResult
	var current map[domain.ID]domain.Timer
	var elsewhere map[domain.ID]bool // the timers of jobs whose Work is in another scope
	var ran map[domain.ID]bool       // the timers of edited jobs whose latest slot has run
	err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		current, elsewhere, ran = map[domain.ID]domain.Timer{}, map[domain.ID]bool{}, map[domain.ID]bool{}
		all, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, t := range all {
			if strings.HasPrefix(string(t.ID), "schedule/") && t.Event.Type == TypeSlot {
				current[t.ID] = t
			}
		}
		for _, e := range entries {
			for _, j := range e.Settings.Jobs {
				if !e.Enabled || !j.Recurring() {
					continue
				}
				id := domain.ID(TimerID(e.Settings.Namespace, j.Name))
				if t, ok := current[id]; ok {
					if retimed(e.Settings.Namespace, j, t) {
						if ran[id], err = latestRan(tx, e.Settings.Namespace, j, now); err != nil {
							return err
						}
					}
					if p, _ := Payload(t.Event); p.Scope == string(e.Scope) {
						continue // the host armed it there, so no other scope has its Work
					}
				}
				other, err := workElsewhere(tx, e.Scope, e.Settings.Namespace, j.Name)
				if err != nil {
					return err
				}
				elsewhere[id] = other != ""
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	byNamespace := map[string]Entry{}
	handled := map[domain.ID]bool{}
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Settings.Namespace < sorted[j].Settings.Namespace })
	fail := func(code string) { res.Codes = append(res.Codes, code) }
	for _, e := range sorted {
		byNamespace[e.Settings.Namespace] = e
		if !e.Enabled {
			continue
		}
		for _, j := range e.Settings.Jobs {
			if !j.Recurring() {
				continue
			}
			id := domain.ID(TimerID(e.Settings.Namespace, j.Name))
			if elsewhere[id] {
				fail(codeWorkElsewhere)
				continue // its old scope's timer is cancelled below
			}
			handled[id] = true
			var cur *domain.Timer
			if t, ok := current[id]; ok {
				cur = &t
			}
			want, spec, changed := Desired(string(e.Scope), e.Settings.Namespace, j, now, cur, ran[id])
			switch {
			case !changed:
				res.Kept++
			case want == nil:
				if err := armer.Cancel(ctx, id, cur.Revision); err != nil {
					fail(code(err))
					continue
				}
				res.Cancelled++
			default:
				var expected domain.Revision
				if cur != nil {
					expected = cur.Revision
				}
				if err := armer.ArmRecurrence(ctx, e.Scope, *want, expected, RecurrenceKind, spec); err != nil {
					fail(code(err))
					continue
				}
				if cur != nil {
					res.Rearmed++
				} else {
					res.Armed++
				}
			}
		}
	}
	ids := make([]domain.ID, 0, len(current))
	for id := range current {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if handled[id] {
			continue
		}
		t := current[id]
		if e, ok := byNamespace[t.Event.Source]; ok && !e.Enabled {
			res.Kept++
			continue
		}
		if err := armer.Cancel(ctx, id, t.Revision); err != nil {
			fail(code(err))
			continue
		}
		res.Cancelled++
	}
	return res, nil
}

// codeWorkElsewhere is a job whose triggers the host refuses because the
// job's Work is in another scope (workElsewhere).
const codeWorkElsewhere = "job_work_in_other_scope"

// retimed reports whether a job's timing was edited since its timer was armed.
func retimed(namespace string, j Job, current domain.Timer) bool {
	p, _ := Payload(current.Event)
	return p.Spec != TimingHash(namespace, j)
}

// latestRan reports whether a timed job already ran at the instant of its
// latest slot, under this timing or an earlier one. The slot's Event says so:
// its identity is the instant, and it outlives any number of later slots and
// edits. The store takes no timer for an instant whose Event exists, so arming
// that slot again would only be refused.
func latestRan(tx storage.Tx, namespace string, j Job, now time.Time) (bool, error) {
	l, ok := Latest(j, now)
	if !ok {
		return false, nil
	}
	_, err := tx.EventByDelivery(namespace, slotDelivery(j.Name, l.At))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// workElsewhere is the scope that has a job's Work when that isn't scope,
// else "". A job has one standing Work, which holds the job's key and stays
// in the scope it was made in. So once a job has run, moving its entry to
// another scope under the same namespace leaves its Work behind, and the host
// accepts no trigger on the key in the new scope.
func workElsewhere(tx storage.Tx, scope domain.ID, namespace, job string) (domain.ID, error) {
	w, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: namespace, ExternalID: JobKey(job)})
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil || w.ScopeID == scope {
		return "", err
	}
	return w.ScopeID, nil
}

func code(err error) string {
	switch {
	case errors.Is(err, storage.ErrConflict):
		return "conflict"
	case errors.Is(err, storage.ErrInvalid):
		return "invalid_timer"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	}
	return "timer_failed"
}
